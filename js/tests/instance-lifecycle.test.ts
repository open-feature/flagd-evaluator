/**
 * The evaluator's instance lifecycle: spawn from a snapshot, replace on
 * update, recovery from a trap and recycling of a grown instance.
 */
import { describe, it, expect, beforeEach } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { MemorySnapshot, WasmExports } from "../src/wasm-runtime.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

/** Private internals the tests inspect. */
interface Internals {
  wasm: WasmExports;
  snapshot: MemorySnapshot;
  recycleAbove: number;
  cache: object;
  respawn(): void;
}

function internals(evaluator: FlagEvaluator): Internals {
  return evaluator as unknown as Internals;
}

/** A targeting flag `t` that returns `on` when the context's `x` is truthy, and a static flag. */
function config(on: string, off = "off"): string {
  return JSON.stringify({
    flags: {
      t: {
        state: "ENABLED",
        variants: { on, off },
        defaultVariant: "off",
        targeting: { if: [{ var: "x" }, "on", "off"] },
      },
      s: { state: "ENABLED", variants: { a: on }, defaultVariant: "a" },
    },
  });
}

const INVALID = JSON.stringify({ flags: { t: { state: "ENABLED", variants: {} } } });

let evaluator: FlagEvaluator;

beforeEach(async () => {
  evaluator = await FlagEvaluator.create(WASM_PATH);
});

describe("spawn", () => {
  it("copies the snapshot into a fresh instance", () => {
    expect(evaluator.updateState(config("v1")).success).toBe(true);
    const ev = internals(evaluator);
    const loader = ev.wasm;
    ev.respawn();
    expect(ev.wasm).not.toBe(loader);
    const memory = new Uint8Array(ev.wasm.memory.buffer);
    expect(memory.byteLength).toBe(ev.snapshot.bytes.byteLength);
    expect(Buffer.compare(memory, ev.snapshot.bytes)).toBe(0);
    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v1");
  });
});

describe("update", () => {
  it("loads the configuration in a fresh instance and serves with it", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    const before = { wasm: ev.wasm, snapshot: ev.snapshot };

    const result = evaluator.updateState(config("v2"));
    expect(result.success).toBe(true);
    expect(result.changedFlags?.sort()).toEqual(["s", "t"]);
    expect(ev.wasm).not.toBe(before.wasm);
    expect(ev.snapshot).not.toBe(before.snapshot);
    expect(ev.recycleAbove).toBe(2 * ev.snapshot.bytes.byteLength);
    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v2");
    expect(evaluator.evaluateFlag("s").value).toBe("v2");
  });

  it("keeps the current instance serving when a configuration is rejected", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    const before = { wasm: ev.wasm, snapshot: ev.snapshot, cache: ev.cache };

    const result = evaluator.updateState(INVALID);
    expect(result.success).toBe(false);
    expect(result.error).toBeTruthy();
    expect(ev.wasm).toBe(before.wasm);
    expect(ev.snapshot).toBe(before.snapshot);
    expect(ev.cache).toBe(before.cache);
    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v1");
    expect(evaluator.evaluateFlag("s").value).toBe("v1");

    // The next configuration's changed flags are relative to the one serving.
    const next = evaluator.updateState(config("v1", "other"));
    expect(next.success).toBe(true);
    expect(next.changedFlags).toEqual(["t"]);
  });

  it("switches generations atomically for interleaved evaluations", async () => {
    evaluator.updateState(config("v1"));
    const seen: string[] = [];
    const evaluate = async () => {
      for (let i = 0; i < 50; i++) {
        const t = evaluator.evaluateFlag("t", { x: true }).value as string;
        const s = evaluator.evaluateFlag("s").value as string;
        // Both flags come from the same generation.
        expect(t).toBe(s);
        seen.push(t);
        await Promise.resolve();
      }
    };
    const update = async () => {
      for (const v of ["v2", "v3", "v4"]) {
        await Promise.resolve();
        expect(evaluator.updateState(config(v)).success).toBe(true);
        // Every evaluation after the update returns sees the new generation.
        expect(evaluator.evaluateFlag("t", { x: true }).value).toBe(v);
        expect(evaluator.updateState(INVALID).success).toBe(false);
      }
    };
    await Promise.all([evaluate(), update(), evaluate()]);
    // Results are recorded in call order: generations only move forward.
    for (let i = 1; i < seen.length; i++) {
      expect(seen[i] >= seen[i - 1], `${seen[i - 1]} then ${seen[i]}`).toBe(true);
    }
    expect(new Set(seen)).toEqual(new Set(["v1", "v2", "v3", "v4"]));
  });
});

describe("recovery", () => {
  /**
   * Make the next evaluation trap without changing the core: call the real
   * export with a context pointer beyond the instance's memory, so the guest's
   * read of the context is out of bounds.
   */
  function trapNextEvaluation(ev: Internals): void {
    const real = ev.wasm;
    ev.wasm = {
      ...real,
      evaluate_by_index_bin: (index, _ptr, len, timestamp) =>
        real.evaluate_by_index_bin(index, 0xffff_ff00, Math.max(len, 64), timestamp),
    };
  }

  it("returns an error for the call that trapped, then evaluates on a fresh instance", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    trapNextEvaluation(ev);
    const trapped = ev.wasm;

    const result = evaluator.evaluateFlag("t", { x: true });
    expect(result).toMatchObject({ value: null, reason: "ERROR", errorCode: "GENERAL" });
    expect(result.errorMessage).toContain("memory access out of bounds");
    expect(ev.wasm).not.toBe(trapped);

    expect(evaluator.evaluateFlag("t", { x: true })).toEqual({
      value: "v1",
      variant: "on",
      reason: "TARGETING_MATCH",
    });
    // The fresh instance is a copy of the snapshot: a later update works too.
    expect(evaluator.updateState(config("v2")).success).toBe(true);
    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v2");
  });

  it("retires the trapped instance, whose state is broken", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    const real = ev.wasm;
    trapNextEvaluation(ev);
    evaluator.evaluateFlag("t", { x: true });

    // The trapped instance still holds the evaluator borrowed: every later
    // call on it traps. It no longer serves.
    expect(() => real.evaluate_by_index_bin(0, 0, 0, 0n)).toThrow(WebAssembly.RuntimeError);
    expect(ev.wasm).not.toBe(real);
  });

  it("does not replace the instance for a context that is too large", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    const before = ev.wasm;
    const r = evaluator.evaluateFlag("t", { x: "x".repeat(2 * 1024 * 1024) });
    expect(r.errorCode).toBe("INVALID_CONTEXT");
    expect(r.errorMessage).toContain("Context exceeds maximum size");
    expect(ev.wasm).toBe(before);
  });
});

describe("context buffer", () => {
  // Contexts larger than an instance's initial context buffer (16 KiB) grow
  // it, up to the 1 MiB limit; small contexts after a large one still
  // evaluate correctly (#277).
  it("grows for larger contexts up to the limit", () => {
    evaluator.updateState(
      JSON.stringify({
        flags: {
          eq: {
            state: "ENABLED",
            variants: { on: "ON", off: "OFF" },
            defaultVariant: "off",
            targeting: { if: [{ "==": [{ var: "attr" }, { var: "want" }] }, "on", "off"] },
          },
        },
      }),
    );
    // The serialized context is the value twice plus a few bytes of JSON.
    for (const size of [100, 16 << 10, 40 << 10, 300 << 10, 1024 * 1024 - 64]) {
      const big = "y".repeat(size / 2);
      expect(evaluator.evaluateFlag("eq", { attr: big, want: big }), `context of ${size} bytes`)
        .toMatchObject({ value: "ON", variant: "on" });
      expect(evaluator.evaluateFlag("eq", { attr: "a", want: "b" }), `small context after ${size} bytes`)
        .toMatchObject({ value: "OFF", variant: "off" });
    }
  });

  it("starts at 16 KiB and frees the current buffer with its size on dispose", () => {
    const ev = evaluator as unknown as { contextBuf: { ptr: number; capacity: number } };
    expect(ev.contextBuf.capacity).toBe(16 * 1024);
    evaluator.updateState(config("v1"));
    expect(evaluator.evaluateFlag("t", { x: "x".repeat(40 * 1024) }).value).toBe("v1");
    const grown = ev.contextBuf;
    expect(grown.capacity).toBeGreaterThan(40 * 1024);
    const inner = internals(evaluator);
    const real = inner.wasm;
    const freed: [number, number][] = [];
    inner.wasm = { ...real, dealloc: (ptr: number, len: number) => { freed.push([ptr, len]); real.dealloc(ptr, len); } };
    evaluator.dispose();
    expect(freed).toEqual([[grown.ptr, grown.capacity]]);
  });
});

describe("recycle", () => {
  it("replaces an instance whose memory grew past twice the snapshot", () => {
    evaluator.updateState(config("v1"));
    const ev = internals(evaluator);
    const before = ev.wasm;

    // A small evaluation keeps the instance.
    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v1");
    expect(ev.wasm).toBe(before);

    // A large context makes the guest grow its memory past the limit.
    const big = { x: Array.from({ length: 50_000 }, () => [[]]) };
    expect(evaluator.evaluateFlag("t", big)).toMatchObject({ value: "v1", variant: "on" });
    expect(before.memory.buffer.byteLength).toBeGreaterThan(ev.recycleAbove);
    expect(ev.wasm).not.toBe(before);
    expect(ev.wasm.memory.buffer.byteLength).toBe(ev.snapshot.bytes.byteLength);

    expect(evaluator.evaluateFlag("t", { x: true }).value).toBe("v1");
  });
});

describe("dispose", () => {
  async function disposed(): Promise<FlagEvaluator> {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(config("x"));
    ev.dispose();
    return ev;
  }

  it("makes every method throw", async () => {
    const ev = await disposed();
    expect(() => ev.evaluateFlag("t", { x: true })).toThrow(/evaluator is disposed/);
    expect(() => ev.evaluateFlag("s")).toThrow(/evaluator is disposed/);
    expect(() => ev.updateState(config("y"))).toThrow(/evaluator is disposed/);
    expect(() => ev.getFlagSetMetadata()).toThrow(/evaluator is disposed/);
  });

  it("is idempotent: a second call frees nothing", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(config("x"));
    let deallocs = 0;
    const inner = internals(ev);
    const real = inner.wasm;
    // The exports object is read-only: swap in a copy that counts deallocs.
    inner.wasm = {
      ...real,
      dealloc: (...a: Parameters<typeof real.dealloc>) => {
        deallocs++;
        return real.dealloc(...a);
      },
    };
    ev.dispose();
    expect(deallocs).toBe(1);
    expect(() => ev.dispose()).not.toThrow();
    expect(deallocs).toBe(1);
  });

  it("stays disposed and never frees twice when dealloc throws", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(config("x"));
    let deallocs = 0;
    const inner = internals(ev);
    inner.wasm = {
      ...inner.wasm,
      dealloc: () => {
        deallocs++;
        throw new Error("dealloc failed");
      },
    };
    expect(() => ev.dispose()).toThrow("dealloc failed");
    expect(() => ev.dispose()).not.toThrow();
    expect(deallocs).toBe(1);
    expect(() => ev.evaluateFlag("s")).toThrow(/evaluator is disposed/);
  });
});

/**
 * evaluateAll: every flag of the configuration from one snapshot, with one
 * call into the module, equal to evaluateFlag per flag.
 */
import { describe, it, expect, beforeEach } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const WASM_PATH = resolve(dirname(fileURLToPath(import.meta.url)), "../flagd_evaluator.wasm");

/** `reader-a` reads key a, `reader-b` reads key b; `static` and `off` are answered on the host. */
const CONFIG = JSON.stringify({
  flags: {
    static: { state: "ENABLED", defaultVariant: "on", variants: { on: true, off: false } },
    off: { state: "DISABLED", defaultVariant: "on", variants: { on: true, off: false } },
    "reader-a": {
      state: "ENABLED",
      defaultVariant: "no",
      variants: { yes: "yes", no: "no" },
      targeting: { if: [{ "==": [{ var: "a" }, 1] }, "yes", "no"] },
    },
    "reader-b": {
      state: "ENABLED",
      defaultVariant: "no",
      variants: { yes: "yes", no: "no" },
      targeting: { if: [{ "==": [{ var: "b" }, 2] }, "yes", "no"] },
    },
  },
});

type Internals = { wasm: object };

/** Count calls of the module's exports while `run` runs. */
function countCalls<T>(evaluator: FlagEvaluator, run: () => T): { value: T; calls: Record<string, number> } {
  const internals = evaluator as unknown as Internals;
  const real = internals.wasm;
  const calls: Record<string, number> = {};
  // The exports object is frozen: a Proxy must return its real members, so count through a copy.
  const counting: Record<string, unknown> = {};
  for (const [name, member] of Object.entries(real)) {
    counting[name] =
      typeof member === "function"
        ? (...args: unknown[]) => {
            calls[name] = (calls[name] ?? 0) + 1;
            return (member as (...a: unknown[]) => unknown)(...args);
          }
        : member;
  }
  internals.wasm = counting;
  try {
    return { value: run(), calls };
  } finally {
    internals.wasm = real;
  }
}

function deep(depth: number): unknown {
  let v: unknown = 1;
  for (let i = 0; i < depth; i++) v = { x: v };
  return v;
}

describe("evaluateAll", () => {
  let evaluator: FlagEvaluator;
  beforeEach(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH);
    expect(evaluator.updateState(CONFIG).success).toBe(true);
  });

  it("is empty before the first configuration", async () => {
    const fresh = await FlagEvaluator.create(WASM_PATH);
    expect(fresh.evaluateAll({ a: 1 })).toEqual({});
    fresh.dispose();
  });

  it("returns every flag, disabled included, equal to evaluateFlag", () => {
    const context = { a: 1, b: 2 };
    const all = evaluator.evaluateAll(context);
    expect(Object.keys(all).sort()).toEqual(["off", "reader-a", "reader-b", "static"]);
    for (const key of Object.keys(all)) expect(all[key]).toEqual(evaluator.evaluateFlag(key, context));
    expect(all["off"].reason).toBe("DISABLED");
    expect(all["reader-a"].variant).toBe("yes");
  });

  it("makes one batch call in the steady state and none when everything is host-answered", () => {
    const { value, calls } = countCalls(evaluator, () => [evaluator.evaluateAll({ a: 1 }), evaluator.evaluateAll({ a: 1 })]);
    expect(calls["evaluate_by_index_batch_bin"]).toBe(2);
    expect(calls["evaluate_by_index_bin"]).toBeUndefined();
    // The id buffer is allocated once.
    expect(calls["alloc"]).toBe(1);
    expect(value[0]).toEqual(value[1]);

    const hostOnly = evaluator;
    hostOnly.updateState(
      JSON.stringify({ flags: { s: { state: "ENABLED", defaultVariant: "on", variants: { on: 1 } } } }),
    );
    const none = countCalls(hostOnly, () => hostOnly.evaluateAll({ a: 1 }));
    expect(Object.keys(none.value)).toEqual(["s"]);
    expect(none.calls).toEqual({});
  });

  it("hands out results the caller may modify", () => {
    const first = evaluator.evaluateAll({});
    first["static"].value = "mutated";
    first["reader-a"].variant = "mutated";
    const again = evaluator.evaluateAll({});
    expect(again["static"].value).toBe(true);
    expect(again["reader-a"].variant).toBe("no");
  });

  it("answers from one configuration, the one current when it is called", () => {
    const before = evaluator.evaluateAll({ a: 1 });
    evaluator.updateState(
      JSON.stringify({ flags: { only: { state: "ENABLED", defaultVariant: "on", variants: { on: 1 } } } }),
    );
    expect(Object.keys(evaluator.evaluateAll({})).sort()).toEqual(["only"]);
    expect(Object.keys(before)).toContain("reader-a");
  });

  // Each context cannot be sent in full (or is rejected by the module), but
  // every flag's filtered context is fine for the flags that don't read the bad key.
  const bad: [string, Record<string, unknown>][] = [
    ["a value that cannot be serialized", { a: 1, junk: 10n }],
    ["a value over the size limit", { a: 1, junk: "x".repeat(1024 * 1024 + 1) }],
    ["a value nested past the parser's depth limit", { a: 1, b: 2, junk: deep(5000) }],
    ["a cyclic value", (() => { const c: Record<string, unknown> = { a: 1 }; c.junk = c; return c; })()],
  ];
  it.each(bad)("falls back to per-flag evaluation for %s", (_, context) => {
    const { value: all, calls } = countCalls(evaluator, () => evaluator.evaluateAll(context));
    for (const key of Object.keys(all)) {
      expect(all[key], key).toEqual(evaluator.evaluateFlag(key, context));
    }
    expect(all["reader-a"].variant).toBe("yes");
    expect(all["reader-a"].errorCode).toBeUndefined();
    // Status 1 fell back (the other cases never called the batch export).
    expect(calls["evaluate_by_index_bin"]).toBe(2);
  });

  it("falls back after the module rejects the context (status 1)", () => {
    const context = { a: 1, junk: deep(300) }; // past the core's depth limit (128), within any JS stack
    const { calls } = countCalls(evaluator, () => evaluator.evaluateAll(context));
    expect(calls["evaluate_by_index_batch_bin"]).toBe(1);
    expect(calls["evaluate_by_index_bin"]).toBe(2);
  });

  it("recovers from a trap: a GENERAL error for every flag, then a working instance", () => {
    const internals = evaluator as unknown as Internals;
    const real = internals.wasm;
    internals.wasm = { ...real, evaluate_by_index_batch_bin: () => { throw new Error("unreachable"); } };
    const all = evaluator.evaluateAll({ a: 1 });
    expect(all["reader-a"].errorCode).toBe("GENERAL");
    expect(all["reader-b"].errorCode).toBe("GENERAL");
    expect(all["static"].reason).toBe("STATIC");
    expect(evaluator.evaluateAll({ a: 1 })["reader-a"].variant).toBe("yes");
  });

  it("throws once disposed", () => {
    evaluator.dispose();
    expect(() => evaluator.evaluateAll({})).toThrow();
  });
});

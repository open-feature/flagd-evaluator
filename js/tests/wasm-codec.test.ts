import { describe, it, expect, beforeAll } from "vitest";
import { readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { EvaluationResult } from "../src/evaluator.js";
import { serializeContext, serializeFilteredContext } from "../src/context.js";
import { unpackPtrLen } from "../src/wasm-runtime.js";
import type { WasmExports } from "../src/wasm-runtime.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");
const SHARED_FLAGS = readFileSync(
  resolve(__dirname, "../../benchmarks/shared/flags.json"),
  "utf8",
);

const MAX_CONTEXT_SIZE = 1024 * 1024;

// The unified benchmark contexts (benchmarks/shared/SPEC.md, js/benchmarks/unified.bench.ts).
const SMALL: Record<string, unknown> = {
  environment: "production",
  service: "checkout",
  targetingKey: "user-123",
  tier: "premium",
  role: "admin",
  region: "us-east",
  score: 85,
};
const LARGE: Record<string, unknown> = { ...SMALL };
for (let i = 0; i < 100; i++) {
  LARGE[`attr_${i}`] = [`value-${i}`, i * 7, i % 2 === 0, i * 1.5][i % 4];
}
const SMALL_SEMVER = { ...SMALL, appVersion: "2.4.1" };
const { targetingKey: _tk, ...NO_TARGETING_KEY } = SMALL;

const SCENARIOS: [string, string, Record<string, unknown> | undefined][] = [
  ["U1", "simple-bool", {}],
  ["U2", "targeted-access", SMALL],
  ["U3", "targeted-access", LARGE],
  ["U4", "ab-test", SMALL],
  ["U5", "semver-gate", SMALL_SEMVER],
  ["U2 without targetingKey", "targeted-access", NO_TARGETING_KEY],
  ["U4 without targetingKey", "ab-test", NO_TARGETING_KEY],
  ["U4 empty context", "ab-test", {}],
  ["U4 undefined context", "ab-test", undefined],
  ["unknown flag", "no-such-flag", SMALL],
];

/** Private internals the legacy reference implementation needs. */
interface Internals {
  wasm: WasmExports;
  cache: {
    preEvaluated: Map<string, EvaluationResult>;
    requiredContextKeys: Map<string, Set<string>>;
    flagIndices: Map<string, number>;
  };
  flagKeyBuf: { ptr: number };
  contextBuf: { ptr: number };
}

/**
 * The evaluation path as it was before encoding/decoding moved into WASM
 * memory: TextEncoder.encode + set, slice() + decode, and the
 * Object.keys(context).length filter check.
 */
function legacyEvaluate(
  evaluator: FlagEvaluator,
  flagKey: string,
  context?: Record<string, unknown>,
): EvaluationResult {
  const { wasm, cache, flagKeyBuf, contextBuf } =
    evaluator as unknown as Internals;
  const cached = cache.preEvaluated.get(flagKey);
  if (cached) return cached;

  const requiredKeys = cache.requiredContextKeys.get(flagKey);
  const contextJson =
    requiredKeys && context && Object.keys(context).length > 0
      ? serializeFilteredContext(context, requiredKeys, flagKey)
      : serializeContext(context, flagKey);

  const write = (ptr: number, text: string): number => {
    const bytes = new TextEncoder().encode(text);
    new Uint8Array(wasm.memory.buffer).set(bytes, ptr);
    return bytes.byteLength;
  };
  const contextLen = write(contextBuf.ptr, contextJson);

  const flagIndex = cache.flagIndices.get(flagKey);
  let packed: bigint;
  if (flagIndex !== undefined && requiredKeys !== undefined) {
    packed = wasm.evaluate_by_index!(flagIndex, contextBuf.ptr, contextLen);
  } else {
    const flagKeyLen = write(flagKeyBuf.ptr, flagKey);
    packed = wasm.evaluate_reusable(
      flagKeyBuf.ptr,
      flagKeyLen,
      contextBuf.ptr,
      contextLen,
    );
  }
  const [ptr, len] = unpackPtrLen(packed);
  const json = new TextDecoder().decode(
    new Uint8Array(wasm.memory.buffer, ptr, len).slice(),
  );
  wasm.dealloc(ptr, len);
  return JSON.parse(json);
}

/** A config with `n` targeting flags, large enough to force memory growth. */
function generatedConfig(n: number): string {
  const flags: Record<string, unknown> = {};
  for (let i = 0; i < n; i++) {
    flags[`gen-${i}`] = {
      state: "ENABLED",
      variants: { on: true, off: false },
      defaultVariant: "off",
      targeting: {
        if: [{ "==": [{ var: "tier" }, `tier-${i}`] }, "on", "off"],
      },
      metadata: { description: `generated flag ${i} `.repeat(8) },
    };
  }
  return JSON.stringify({ flags });
}

describe("WASM memory codec", () => {
  let evaluator: FlagEvaluator;

  beforeAll(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH);
    evaluator.updateState(SHARED_FLAGS);
  });

  it.each(SCENARIOS)(
    "matches the previous implementation: %s",
    (_id, flagKey, context) => {
      const want = legacyEvaluate(evaluator, flagKey, context);
      const got = evaluator.evaluateFlag(flagKey, context);
      expect(got).toEqual(want);
      // Repeat calls reuse the cached view and must stay stable.
      expect(evaluator.evaluateFlag(flagKey, context)).toEqual(want);
    },
  );

  it("evaluates the benchmark scenarios to the expected values", () => {
    expect(evaluator.evaluateFlag("simple-bool", {}).value).toBe(true);
    expect(evaluator.evaluateFlag("targeted-access", SMALL).value).toBe(true);
    expect(evaluator.evaluateFlag("targeted-access", LARGE).value).toBe(true);
    expect(evaluator.evaluateFlag("semver-gate", SMALL_SEMVER).value).toBe(true);
    expect(evaluator.evaluateFlag("ab-test", SMALL).reason).toBe(
      "TARGETING_MATCH",
    );
  });

  it("handles an empty or undefined context like before", () => {
    for (const flagKey of ["targeted-access", "ab-test", "semver-gate"]) {
      const empty = evaluator.evaluateFlag(flagKey, {});
      const undef = evaluator.evaluateFlag(flagKey);
      expect(empty).toEqual(legacyEvaluate(evaluator, flagKey, {}));
      expect(undef).toEqual(legacyEvaluate(evaluator, flagKey, undefined));
      expect(undef).toEqual(empty);
    }
    // No targeting key: fractional bucketing hashes the empty targetingKey.
    const noKey = evaluator.evaluateFlag("ab-test", { tier: "premium" });
    expect(noKey).toEqual(legacyEvaluate(evaluator, "ab-test", { tier: "premium" }));
    expect(noKey).toEqual(evaluator.evaluateFlag("ab-test", {}));
  });

  it("filtered and full serialization agree on an empty context", () => {
    const keys = new Set(["tier", "targetingKey", "$flagd.flagKey"]);
    const strip = (s: string) => {
      const o = JSON.parse(s);
      delete o.$flagd.timestamp;
      return o;
    };
    for (const ctx of [{}, undefined]) {
      expect(strip(serializeFilteredContext(ctx, keys, "f"))).toEqual(
        strip(serializeContext(ctx, "f")),
      );
    }
    expect(serializeContext(Object.create({ inherited: 1 }), "f")).toContain(
      '"targetingKey":""',
    );
  });

  it("encodes multi-byte UTF-8 context values", () => {
    const config = JSON.stringify({
      flags: {
        greet: {
          state: "ENABLED",
          variants: { hit: "hit", miss: "miss" },
          defaultVariant: "miss",
          targeting: {
            if: [{ "==": [{ var: "name" }, "Zoë 🚀 ünïcödé"] }, "hit", "miss"],
          },
        },
      },
    });
    const ev = evaluator;
    ev.updateState(config);
    try {
      expect(ev.evaluateFlag("greet", { name: "Zoë 🚀 ünïcödé" }).value).toBe("hit");
      expect(ev.evaluateFlag("greet", { name: "Zoe" }).value).toBe("miss");
    } finally {
      ev.updateState(SHARED_FLAGS);
    }
  });

  it("throws when the context does not fit the context buffer", () => {
    const huge = { targetingKey: "u", tier: "x".repeat(MAX_CONTEXT_SIZE) };
    // Filtered path (targeting flag) and full path (unknown flag).
    for (const flagKey of ["targeted-access", "no-such-flag"]) {
      expect(() => evaluator.evaluateFlag(flagKey, huge)).toThrow(
        `Context exceeds maximum size of ${MAX_CONTEXT_SIZE} bytes`,
      );
    }
    // Multi-byte characters: fewer UTF-16 units than the limit, more bytes.
    const wide = { targetingKey: "u", tier: "é".repeat(MAX_CONTEXT_SIZE / 2) };
    expect(() => evaluator.evaluateFlag("targeted-access", wide)).toThrow(
      "Context exceeds maximum size",
    );
    // The evaluator is still usable afterwards.
    expect(evaluator.evaluateFlag("targeted-access", SMALL).value).toBe(true);
  });

  it("throws when an unindexed flag key does not fit the flag key buffer", () => {
    expect(() => evaluator.evaluateFlag("k".repeat(300), SMALL)).toThrow(
      "Flag key exceeds maximum size of 256 bytes",
    );
    expect(evaluator.evaluateFlag("targeted-access", SMALL).value).toBe(true);
  });

  it("refreshes cached views when WASM memory grows", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const { wasm } = ev as unknown as Internals;
    ev.updateState(SHARED_FLAGS);

    // Populate the cached views.
    const before = ev.evaluateFlag("targeted-access", SMALL);
    expect(before.value).toBe(true);
    const oldBuffer = wasm.memory.buffer;
    const oldSize = oldBuffer.byteLength;

    // A large config grows WASM memory and detaches the old ArrayBuffer.
    const big = JSON.parse(generatedConfig(20_000));
    Object.assign(big.flags, JSON.parse(SHARED_FLAGS).flags);
    ev.updateState(JSON.stringify(big));
    expect(wasm.memory.buffer.byteLength).toBeGreaterThan(oldSize);
    expect(oldBuffer.byteLength).toBe(0); // detached

    for (const [id, flagKey, context] of SCENARIOS) {
      expect(ev.evaluateFlag(flagKey, context), id).toEqual(
        legacyEvaluate(ev, flagKey, context),
      );
    }
    for (const i of [0, 1, 9_999, 19_999]) {
      expect(ev.evaluateFlag(`gen-${i}`, { tier: `tier-${i}` }).value).toBe(true);
      expect(ev.evaluateFlag(`gen-${i}`, { tier: "nope" }).value).toBe(false);
    }

    // Growth during an evaluation (a near-limit context) before the result read.
    const sizeBefore = wasm.memory.buffer.byteLength;
    const nearLimit = { ...SMALL, tier: "premium", pad: "p".repeat(MAX_CONTEXT_SIZE - 4096) };
    for (let i = 0; i < 3; i++) {
      expect(ev.evaluateFlag("no-such-flag", nearLimit)).toEqual(
        legacyEvaluate(ev, "no-such-flag", nearLimit),
      );
    }
    expect(wasm.memory.buffer.byteLength).toBeGreaterThanOrEqual(sizeBefore);
    expect(ev.evaluateFlag("targeted-access", SMALL)).toEqual(before);
  });
});

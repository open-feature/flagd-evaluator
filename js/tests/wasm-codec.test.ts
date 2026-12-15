import { describe, it, expect, beforeAll } from "vitest";
import { readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { EvaluationResult } from "../src/evaluator.js";
import {
  ContextPlan,
  MIN_WALK_PLAN,
  serializeContext,
  serializeContextWalk,
  serializeFilteredContext,
  serializePlanWalk,
} from "../src/context.js";
import { instantiate, unpackPtrLen } from "../src/wasm-runtime.js";
import { compileWasm } from "../src/node-wasm.js";
import { decodeBinaryResult } from "../src/binary-result.js";
import type { BinaryFlag } from "../src/binary-result.js";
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

/** Private internals the reference implementation needs. */
interface Internals {
  wasm: WasmExports;
  cache: {
    preEvaluated: Map<string, EvaluationResult>;
    requiredContextKeys: Map<string, Set<string>>;
    flagIndices: Map<string, number>;
    flagSetMetadata: Record<string, unknown>;
  };
  contextBuf: { ptr: number };
  binaryTable: BinaryFlag[];
}

/**
 * A reference evaluation the plain way: TextEncoder.encode + set, the whole
 * context (never filtered), slice() + decode, and the evaluator's variant table.
 */
function legacyEvaluate(
  evaluator: FlagEvaluator,
  flagKey: string,
  context?: Record<string, unknown>,
): EvaluationResult {
  const { wasm, cache, contextBuf, binaryTable } = evaluator as unknown as Internals;
  const flagIndex = cache.flagIndices.get(flagKey);
  if (flagIndex === undefined) {
    return {
      value: null,
      reason: "ERROR",
      errorCode: "FLAG_NOT_FOUND",
      errorMessage: `Flag '${flagKey}' not found in configuration`,
    };
  }

  const read = (packed: bigint): string => {
    const [ptr, len] = unpackPtrLen(packed);
    return new TextDecoder().decode(new Uint8Array(wasm.memory.buffer, ptr, len).slice());
  };
  const bytes = new TextEncoder().encode(serializeContext(context));
  new Uint8Array(wasm.memory.buffer).set(bytes, contextBuf.ptr);
  const code = wasm.evaluate_by_index_bin(
    flagIndex,
    contextBuf.ptr,
    bytes.byteLength,
    BigInt(Math.floor(Date.now() / 1000)),
  );

  const result = decodeBinaryResult(code, binaryTable[flagIndex], () =>
    read(wasm.binary_result_message()),
  );
  if (!result) throw new Error(`code ${code} does not fit the variant table`);
  return result;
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
    // No targeting key: the fractional shorthand has no input and falls back to the default.
    const noKey = evaluator.evaluateFlag("ab-test", { tier: "premium" });
    expect(noKey).toEqual(legacyEvaluate(evaluator, "ab-test", { tier: "premium" }));
    expect(noKey).toEqual(evaluator.evaluateFlag("ab-test", {}));
  });

  it("serializes no $flagd and no default targetingKey: the core adds $flagd only", () => {
    const keys = new Set(["tier", "targetingKey", "$flagd.flagKey"]);
    expect(serializeFilteredContext(undefined, keys)).toBe("");
    expect(serializeFilteredContext({}, keys)).toBe("{}");
    expect(serializeContext(undefined)).toBe("");
    expect(serializeContext({})).toBe("");
    // Only own keys count: an object with inherited keys only is empty.
    expect(serializeContext(Object.create({ inherited: 1 }))).toBe("");
    expect(serializeFilteredContext({ tier: "a", targetingKey: undefined }, keys)).toBe(
      '{"tier":"a"}',
    );
    // A caller's $flagd is passed through; the core replaces it.
    expect(serializeContext({ $flagd: { flagKey: "x" } })).toBe('{"$flagd":{"flagKey":"x"}}');
  });

  it("walks a context smaller than a large plan, writing the plan walk's bytes (#343)", () => {
    // Sorted, as the module sends them: "0" < "1" < "__proto__" < "k.." < "toString".
    const keys = ["0", "1", "__proto__", ...Array.from({ length: 64 }, (_, i) => `k${String(i).padStart(2, "0")}`), "toString"];
    const plan = new ContextPlan(keys);
    expect(plan.sorted).toBe(true);
    expect(new ContextPlan(keys.slice(0, MIN_WALK_PLAN - 1)).sorted).toBe(false);
    expect(new ContextPlan([...keys].reverse()).sorted).toBe(false);
    const nullProto = Object.assign(Object.create(null) as Record<string, unknown>, { k05: 5, k60: "x" });
    const hidden: Record<string, unknown> = { k03: 3 };
    Object.defineProperty(hidden, "k04", { value: 4, enumerable: false });
    const large = Object.fromEntries(Array.from({ length: 100 }, (_, i) => [`k${String(i).padStart(2, "0")}`, i]));
    const contexts: Record<string, unknown>[] = [
      {},
      { k00: "v", targetingKey: "u" },
      { k01: 1, k50: "x", k07: true, k63: null, z: [1], undef: undefined, k08: undefined },
      { "1": "one", "0": "zero", k09: 9 },
      JSON.parse('{"__proto__": {"a": 1}, "k02": 2}') as Record<string, unknown>,
      nullProto,
      hidden,
      large,
    ];
    for (const ctx of contexts) {
      const want = serializePlanWalk(ctx, plan);
      expect(serializeContextWalk(ctx, Object.getOwnPropertyNames(ctx), plan)).toBe(want);
      expect(serializeFilteredContext(ctx, plan)).toBe(want);
    }
    // Not a plain object: the plan walk, inherited keys included.
    const inherited = Object.assign(Object.create({ k01: "inherited" }) as Record<string, unknown>, { k02: 2 });
    expect(serializeFilteredContext(inherited, plan)).toBe('{"k01":"inherited","k02":2}');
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

  it("returns INVALID_CONTEXT when the context does not fit the context buffer", () => {
    const huge = { targetingKey: "u", tier: "x".repeat(MAX_CONTEXT_SIZE) };
    const tooBig = evaluator.evaluateFlag("targeted-access", huge);
    expect(tooBig.errorCode).toBe("INVALID_CONTEXT");
    expect(tooBig.errorMessage).toBe(`Context exceeds maximum size of ${MAX_CONTEXT_SIZE} bytes`);
    // An unknown flag is answered on the host: its context is never written.
    expect(evaluator.evaluateFlag("no-such-flag", huge).errorCode).toBe("FLAG_NOT_FOUND");
    // Multi-byte characters: fewer UTF-16 units than the limit, more bytes.
    const wide = { targetingKey: "u", tier: "é".repeat(MAX_CONTEXT_SIZE / 2) };
    expect(evaluator.evaluateFlag("targeted-access", wide).errorCode).toBe("INVALID_CONTEXT");
    // A context that cannot be serialized.
    const cyclic: Record<string, unknown> = { targetingKey: "u" };
    cyclic.tier = cyclic;
    const cycle = evaluator.evaluateFlag("targeted-access", cyclic);
    expect(cycle.reason).toBe("ERROR");
    expect(cycle.errorCode).toBe("INVALID_CONTEXT");
    // The evaluator is still usable afterwards.
    expect(evaluator.evaluateFlag("targeted-access", SMALL).value).toBe(true);
  });

  it("answers an unknown flag key of any length on the host", () => {
    const key = "k".repeat(300);
    expect(evaluator.evaluateFlag(key, SMALL)).toEqual(legacyEvaluate(evaluator, key, SMALL));
    expect(evaluator.evaluateFlag("targeted-access", SMALL).value).toBe(true);
  });

  it("refreshes cached views when WASM memory grows", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(SHARED_FLAGS);

    // Populate the cached views.
    const before = ev.evaluateFlag("targeted-access", SMALL);
    expect(before.value).toBe(true);
    const oldSize = (ev as unknown as Internals).wasm.memory.buffer.byteLength;

    // A large config grows WASM memory (in the instance that loads it, which
    // then serves).
    const big = JSON.parse(generatedConfig(20_000));
    Object.assign(big.flags, JSON.parse(SHARED_FLAGS).flags);
    ev.updateState(JSON.stringify(big));
    const { wasm } = ev as unknown as Internals;
    expect(wasm.memory.buffer.byteLength).toBeGreaterThan(oldSize);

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

describe("module exports (#348)", () => {
  const exportsOf = async (file: string) =>
    WebAssembly.Module.exports(await compileWasm(resolve(__dirname, file))).map((e) => e.name);

  it("the evaluator module no longer validates", async () => {
    const names = await exportsOf("../flagd_evaluator.wasm");
    expect(names).not.toContain("validate_flags");
    expect(names).not.toContain("validate_flags_since");
    expect(names).not.toContain("set_validation_mode");
    expect(names).toContain("load_flags_since");
  });

  it("the evaluator module exports take_load_reduced (#362)", async () => {
    expect(await exportsOf("../flagd_evaluator.wasm")).toContain("take_load_reduced");
  });

  it("the validator module exports memory, alloc, dealloc and validate_flags, and imports nothing", async () => {
    const module = await compileWasm(resolve(__dirname, "../flagd_validator.wasm"));
    const names = WebAssembly.Module.exports(module).map((e) => e.name);
    for (const name of ["memory", "alloc", "dealloc", "validate_flags"]) {
      expect(names).toContain(name);
    }
    expect(names).not.toContain("validate_flags_since");
    expect(names).not.toContain("load_flags_since");
    expect(WebAssembly.Module.imports(module)).toEqual([]);
  });
});

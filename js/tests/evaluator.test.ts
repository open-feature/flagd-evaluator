import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { EvaluationResult } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

const simpleFlagConfig = JSON.stringify({
  flags: {
    "simple-flag": {
      state: "ENABLED",
      variants: { on: true, off: false },
      defaultVariant: "on",
    },
  },
});

const targetingFlagConfig = JSON.stringify({
  flags: {
    "targeting-flag": {
      state: "ENABLED",
      variants: { premium: "premium-experience", basic: "basic-experience" },
      defaultVariant: "basic",
      targeting: {
        if: [{ "==": [{ var: "tier" }, "premium"] }, "premium", "basic"],
      },
    },
  },
});

const mixedConfig = JSON.stringify({
  flags: {
    "static-flag": {
      state: "ENABLED",
      variants: { on: true, off: false },
      defaultVariant: "on",
    },
    "disabled-flag": {
      state: "DISABLED",
      variants: { on: true, off: false },
      defaultVariant: "on",
    },
    "targeting-flag": {
      state: "ENABLED",
      variants: { premium: "premium-experience", basic: "basic-experience" },
      defaultVariant: "basic",
      targeting: {
        if: [{ "==": [{ var: "tier" }, "premium"] }, "premium", "basic"],
      },
    },
    "string-flag": {
      state: "ENABLED",
      variants: { hello: "Hello, World!", goodbye: "Goodbye!" },
      defaultVariant: "hello",
    },
    "object-flag": {
      state: "ENABLED",
      variants: {
        config1: { key: "value1", nested: { a: 1 } },
        config2: { key: "value2" },
      },
      defaultVariant: "config1",
    },
  },
});

describe("FlagEvaluator", () => {
  let evaluator: FlagEvaluator;

  beforeAll(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH);
  });

  afterAll(() => {
    evaluator.dispose();
  });

  it("should load WASM and update state", () => {
    const result = evaluator.updateState(simpleFlagConfig);
    expect(result.success).toBe(true);
    expect(result.changedFlags).toContain("simple-flag");
  });

  it("should evaluate a simple static flag", () => {
    evaluator.updateState(simpleFlagConfig);
    const result = evaluator.evaluateFlag("simple-flag");
    expect(result.value).toBe(true);
    expect(result.variant).toBe("on");
    expect(result.reason).toBe("STATIC");
  });

  it("should return pre-evaluated cache for static flags", () => {
    evaluator.updateState(simpleFlagConfig);
    const pre = cacheOf(evaluator).preEvaluated;
    expect(pre.get("simple-flag")).toBeDefined();
    expect(pre.get("simple-flag")!.value).toBe(true);
  });

  it("should evaluate targeting rule — match", () => {
    evaluator.updateState(targetingFlagConfig);
    const result = evaluator.evaluateFlag("targeting-flag", {
      tier: "premium",
      targetingKey: "user-123",
    });
    expect(result.value).toBe("premium-experience");
    expect(result.variant).toBe("premium");
    expect(result.reason).toBe("TARGETING_MATCH");
  });

  it("should evaluate targeting rule — no match (default)", () => {
    evaluator.updateState(targetingFlagConfig);
    const result = evaluator.evaluateFlag("targeting-flag", {
      tier: "free",
      targetingKey: "user-456",
    });
    expect(result.value).toBe("basic-experience");
    expect(result.variant).toBe("basic");
    expect(result.reason).toBe("TARGETING_MATCH");
  });

  it("should return error for flag not found", () => {
    evaluator.updateState(simpleFlagConfig);
    const result = evaluator.evaluateFlag("nonexistent-flag");
    expect(result.reason).toBe("ERROR");
    expect(result.errorCode).toBe("FLAG_NOT_FOUND");
  });

  it("should handle disabled flags", () => {
    evaluator.updateState(mixedConfig);
    const result = evaluator.evaluateFlag("disabled-flag");
    expect(result.reason).toBe("DISABLED");
    expect(result.errorCode).toBeUndefined();
    expect(result.errorMessage).toBeUndefined();
    expect(result.variant).toBeUndefined();
  });

  it("should handle disabled flags via pre-eval cache", () => {
    evaluator.updateState(mixedConfig);
    const pre = cacheOf(evaluator).preEvaluated;
    expect(pre.get("disabled-flag")).toBeDefined();
    expect(pre.get("disabled-flag")!.reason).toBe("DISABLED");
  });

  it("reports a flag without a variant as DEFAULT everywhere", () => {
    const config = JSON.stringify({
      flags: {
        "static-nodef": { state: "ENABLED", variants: { on: true, off: false } },
        "targeted-nodef": {
          state: "ENABLED",
          variants: { on: true, off: false },
          targeting: { if: [{ "==": [{ var: "x" }, 1] }, "on", null] },
        },
      },
    });
    evaluator.updateState(config);
    expect(cacheOf(evaluator).preEvaluated.get("static-nodef")!.reason).toBe("DEFAULT");
    for (const [key, ctx] of [["static-nodef", {}], ["targeted-nodef", { x: 2 }]] as const) {
      const result = evaluator.evaluateFlag(key, ctx);
      expect(result.reason, key).toBe("DEFAULT");
      expect(result.value, key).toBeNull();
      expect(result.variant, key).toBeUndefined();
      expect(result.errorCode, key).toBeUndefined();
    }
  });

  it("should evaluate string flags", () => {
    evaluator.updateState(mixedConfig);
    const result = evaluator.evaluateFlag("string-flag");
    expect(result.value).toBe("Hello, World!");
    expect(result.variant).toBe("hello");
  });

  it("should evaluate object flags", () => {
    evaluator.updateState(mixedConfig);
    const result = evaluator.evaluateFlag("object-flag");
    expect(result.value).toEqual({ key: "value1", nested: { a: 1 } });
    expect(result.variant).toBe("config1");
  });

  it("should produce same result with large vs small context", () => {
    evaluator.updateState(targetingFlagConfig);

    const smallCtx = { tier: "premium", targetingKey: "user-123" };
    const largeCtx: Record<string, unknown> = {
      ...smallCtx,
    };
    for (let i = 0; i < 200; i++) {
      largeCtx[`attr_${i}`] = `value_${i}`;
    }

    const smallResult = evaluator.evaluateFlag("targeting-flag", smallCtx);
    const largeResult = evaluator.evaluateFlag("targeting-flag", largeCtx);

    expect(smallResult.value).toBe(largeResult.value);
    expect(smallResult.variant).toBe(largeResult.variant);
    expect(smallResult.reason).toBe(largeResult.reason);
  });

  it("should report requiredContextKeys for targeting flags", () => {
    evaluator.updateState(targetingFlagConfig);
    const keys = cacheOf(evaluator).requiredContextKeys.get("targeting-flag");
    expect(keys).toBeDefined();
    expect([...keys!]).toContain("tier");
  });

  it("shares one context plan between flags that read the same keys (#365)", () => {
    const rule = (want: string) => ({
      state: "ENABLED",
      defaultVariant: "off",
      variants: { on: "on", off: "off" },
      targeting: { if: [{ "==": [{ var: "tier" }, want] }, "on", "off"] },
    });
    const config = (changed?: string) => {
      const flags: Record<string, unknown> = {
        email: { ...rule("x"), targeting: { if: [{ "==": [{ var: "email" }, "a@b.c"] }, "on", "off"] } },
      };
      for (let i = 0; i < 8; i++) flags[`f${i}`] = rule("gold");
      if (changed) {
        flags.f0 = rule(changed);
        flags.f1 = rule(changed);
      }
      return JSON.stringify({ flags });
    };
    evaluator.updateState(config());
    let keys = cacheOf(evaluator).requiredContextKeys;
    for (let i = 1; i < 8; i++) expect(keys.get(`f${i}`)).toBe(keys.get("f0"));
    expect(keys.get("email")).not.toBe(keys.get("f0"));
    expect([...keys.get("f7")!].sort()).toEqual(["targetingKey", "tier"]);
    // f0 and f1 change: the incremental response lists their keys once.
    evaluator.updateState(config("silver"));
    keys = cacheOf(evaluator).requiredContextKeys;
    expect(keys.get("f1")).toBe(keys.get("f0"));
    expect([...keys.get("f1")!].sort()).toEqual(["targetingKey", "tier"]);
    expect(evaluator.evaluateFlag("f1", { targetingKey: "u", tier: "silver" }).value).toBe("on");
    expect(evaluator.evaluateFlag("f7", { targetingKey: "u", tier: "silver" }).value).toBe("off");
  });

  it("should report flagIndices for targeting flags", () => {
    evaluator.updateState(targetingFlagConfig);
    expect(typeof cacheOf(evaluator).flagIndices.get("targeting-flag")).toBe("number");
  });

  it("should work with permissive validation mode", async () => {
    const permissive = await FlagEvaluator.create(WASM_PATH, {
      permissiveValidation: true,
    });

    // fractional operator not valid under strict schema
    const config = JSON.stringify({
      flags: {
        abTest: {
          state: "ENABLED",
          variants: {
            control: "control-exp",
            treatment: "treatment-exp",
          },
          defaultVariant: "control",
          targeting: {
            fractional: [
              ["control", 50],
              ["treatment", 50],
            ],
          },
        },
      },
    });

    const result = permissive.updateState(config);
    expect(result.success).toBe(true);

    const evalResult = permissive.evaluateFlag("abTest", {
      targetingKey: "user-abc",
    });
    expect(evalResult.reason).toBe("TARGETING_MATCH");
    expect(["control-exp", "treatment-exp"]).toContain(evalResult.value);

    permissive.dispose();
  });
});

describe("FlagEvaluator - flag-set metadata", () => {
  let evaluator: FlagEvaluator;

  beforeAll(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH);
  });

  afterAll(() => {
    evaluator.dispose();
  });

  it("returns flagSetMetadata from updateState when present", () => {
    const config = JSON.stringify({
      metadata: {
        flagSet: "my-flag-set",
        version: "1.0.0",
        environment: "production",
      },
      flags: {
        someFlag: {
          state: "ENABLED",
          variants: { on: true, off: false },
          defaultVariant: "on",
        },
      },
    });

    const result = evaluator.updateState(config);
    expect(result.success).toBe(true);
    const md = evaluator.getFlagSetMetadata();
    expect(md["flagSet"]).toBe("my-flag-set");
    expect(md["version"]).toBe("1.0.0");
    expect(md["environment"]).toBe("production");
  });

  it("returns empty flag-set metadata when not present", () => {
    const config = JSON.stringify({
      flags: {
        someFlag: {
          state: "ENABLED",
          variants: { on: true },
          defaultVariant: "on",
        },
      },
    });

    const result = evaluator.updateState(config);
    expect(result.success).toBe(true);
    expect(evaluator.getFlagSetMetadata()).toEqual({});
  });

  it("exposes flagSetMetadata via getFlagSetMetadata()", () => {
    const config = JSON.stringify({
      metadata: { owner: "team-a", priority: 42 },
      flags: {
        f: { state: "ENABLED", variants: { on: true }, defaultVariant: "on" },
      },
    });

    evaluator.updateState(config);
    const meta = evaluator.getFlagSetMetadata();
    expect(meta["owner"]).toBe("team-a");
    expect(meta["priority"]).toBe(42);
  });

  it("getFlagSetMetadata() returns empty object when no metadata", () => {
    const config = JSON.stringify({
      flags: {
        f: { state: "ENABLED", variants: { on: true }, defaultVariant: "on" },
      },
    });

    evaluator.updateState(config);
    const meta = evaluator.getFlagSetMetadata();
    expect(meta).toEqual({});
  });
});

/** The evaluator's host-side caches (internal; built from the module's update output). */
function cacheOf(evaluator: FlagEvaluator) {
  return (evaluator as unknown as { cache: { preEvaluated: Map<string, EvaluationResult>; requiredContextKeys: Map<string, Set<string>>; flagIndices: Map<string, number> } }).cache;
}

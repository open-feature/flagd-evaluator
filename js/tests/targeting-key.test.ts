import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

// The same check twice: `indexed` reads targetingKey through a literal var, so
// it has required context keys and goes through the index path (host-enriched
// context); `fullContext` reads it through a computed var, so it has none and
// gets the whole context (also enriched on the host).
const isEmptyKey = (path: unknown) => ({
  if: [{ "===": [{ var: path }, ""] }, "empty", "other"],
});
const config = JSON.stringify({
  flags: {
    indexed: {
      state: "ENABLED",
      variants: { empty: "empty", other: "other" },
      defaultVariant: "other",
      targeting: isEmptyKey("targetingKey"),
    },
    fullContext: {
      state: "ENABLED",
      variants: { empty: "empty", other: "other" },
      defaultVariant: "other",
      targeting: isEmptyKey({ cat: ["targeting", "Key"] }),
    },
  },
});

describe("targetingKey enrichment", () => {
  let evaluator: FlagEvaluator;

  beforeAll(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH);
    evaluator.updateState(config);
    const keys = (evaluator as unknown as { cache: { requiredContextKeys: Map<string, Set<string>> } })
      .cache.requiredContextKeys;
    expect(keys.get("indexed")).toBeDefined();
    expect(keys.get("fullContext")).toBeUndefined();
  });

  afterAll(() => evaluator.dispose());

  // An undefined targetingKey is an unset one (EvaluationContext.targetingKey
  // is optional): rules see "", as for a context without the key.
  it.each<[string, Record<string, unknown> | undefined]>([
    ["no context", undefined],
    ["empty context", {}],
    ["context without targetingKey", { a: 1 }],
    ["targetingKey: undefined", { targetingKey: undefined }],
    ["targetingKey: undefined with other keys", { targetingKey: undefined, a: 1 }],
  ])("sees an empty targetingKey on both paths for %s", (_, ctx) => {
    expect(evaluator.evaluateFlag("indexed", ctx).value).toBe("empty");
    expect(evaluator.evaluateFlag("fullContext", ctx).value).toBe("empty");
  });

  it("passes a set targetingKey through on both paths", () => {
    for (const targetingKey of ["user-1", null]) {
      expect(evaluator.evaluateFlag("indexed", { targetingKey }).value).toBe("other");
      expect(evaluator.evaluateFlag("fullContext", { targetingKey }).value).toBe("other");
    }
  });
});

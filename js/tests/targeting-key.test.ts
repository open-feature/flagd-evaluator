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
const keyKind = (path: unknown) => ({
  if: [
    { "===": [{ var: path }, null] },
    "absent",
    { "===": [{ var: path }, ""] },
    "empty",
    "other",
  ],
});
const config = JSON.stringify({
  flags: {
    indexed: {
      state: "ENABLED",
      variants: { absent: "absent", empty: "empty", other: "other" },
      defaultVariant: "other",
      targeting: keyKind("targetingKey"),
    },
    fullContext: {
      state: "ENABLED",
      variants: { absent: "absent", empty: "empty", other: "other" },
      defaultVariant: "other",
      targeting: keyKind({ cat: ["targeting", "Key"] }),
    },
  },
});

describe("targetingKey is not defaulted", () => {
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
  // is optional). The core adds no default (#280): rules see null, as for a
  // context without the key, like flagd and the other providers.
  it.each<[string, Record<string, unknown> | undefined]>([
    ["no context", undefined],
    ["empty context", {}],
    ["context without targetingKey", { a: 1 }],
    ["targetingKey: undefined", { targetingKey: undefined }],
    ["targetingKey: undefined with other keys", { targetingKey: undefined, a: 1 }],
  ])("sees no targetingKey on both paths for %s", (_, ctx) => {
    expect(evaluator.evaluateFlag("indexed", ctx).value).toBe("absent");
    expect(evaluator.evaluateFlag("fullContext", ctx).value).toBe("absent");
  });

  it.each<[unknown, string]>([
    ["user-1", "other"],
    ["", "empty"],
    [null, "absent"],
  ])("passes a set targetingKey %j through on both paths", (targetingKey, kind) => {
    expect(evaluator.evaluateFlag("indexed", { targetingKey }).value).toBe(kind);
    expect(evaluator.evaluateFlag("fullContext", { targetingKey }).value).toBe(kind);
  });
});

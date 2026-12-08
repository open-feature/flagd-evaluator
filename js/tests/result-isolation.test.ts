import { describe, it, expect, beforeAll, afterAll } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { EvaluationResult } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

const variants = { obj: { nested: { a: 1 }, list: [1, 2] }, other: { nested: { a: 2 } } };
const metadata = { owner: "team-a", version: 1 };
const config = JSON.stringify({
  metadata: { flagSet: "set-a" },
  flags: {
    static: { state: "ENABLED", variants, defaultVariant: "obj", metadata },
    disabled: { state: "DISABLED", variants, defaultVariant: "obj", metadata },
    // Literal var: required context keys, so the index path.
    indexed: {
      state: "ENABLED", variants, defaultVariant: "other", metadata,
      targeting: { if: [{ "==": [{ var: "tier" }, "gold"] }, "obj", "other"] },
    },
    // Computed var: no required context keys, so evaluate_reusable.
    fullContext: {
      state: "ENABLED", variants, defaultVariant: "other", metadata,
      targeting: { if: [{ "==": [{ var: { cat: ["ti", "er"] } }, "gold"] }, "obj", "other"] },
    },
  },
});
const ctx = { tier: "gold" };

/** Mutates everything a caller could reach in a result. */
function scribble(result: EvaluationResult): void {
  if (result.value !== null) {
    const value = result.value as { nested: { a: number }; list: number[] };
    value.nested.a = 99;
    value.list.push(3);
    (result.value as Record<string, unknown>).added = true;
  }
  result.flagMetadata!.owner = "mallory";
  delete result.flagMetadata!.version;
  result.variant = "scribbled";
  result.reason = "SCRIBBLED";
}

describe.each([true, false])("result isolation (binaryResult: %s)", (binaryResult) => {
  let evaluator: FlagEvaluator;

  beforeAll(async () => {
    evaluator = await FlagEvaluator.create(WASM_PATH, { binaryResult });
  });

  afterAll(() => evaluator.dispose());

  it.each(["static", "disabled", "indexed", "fullContext"])(
    "a caller mutating a %s result does not change later results",
    (flag) => {
      evaluator.updateState(config);
      const first = evaluator.evaluateFlag(flag, ctx);
      const expected = structuredClone(first);
      // A disabled flag has no value, only metadata.
      expect(first.value).toEqual(flag === "disabled" ? null : variants.obj);
      expect(first.flagMetadata).toMatchObject(metadata);

      scribble(first);

      const second = evaluator.evaluateFlag(flag, ctx);
      expect(second).toEqual(expected);
      expect(second).not.toBe(first);
    },
  );

  it("a caller mutating the updateState result does not change later results", () => {
    const state = evaluator.updateState(config);
    const expected = structuredClone(evaluator.evaluateFlag("static"));
    scribble(state.preEvaluated!.static);
    state.flagSetMetadata!.flagSet = "mallory";

    expect(evaluator.evaluateFlag("static")).toEqual(expected);
    expect(evaluator.getFlagSetMetadata()).toEqual({ flagSet: "set-a" });
  });

  it("a caller mutating getFlagSetMetadata() does not change later calls", () => {
    evaluator.updateState(config);
    evaluator.getFlagSetMetadata().flagSet = "mallory";
    expect(evaluator.getFlagSetMetadata()).toEqual({ flagSet: "set-a" });
  });
});

it("a caller mutating nested metadata (permissive validation) does not change later results", async () => {
  const evaluator = await FlagEvaluator.create(WASM_PATH, { permissiveValidation: true });
  evaluator.updateState(JSON.stringify({
    flags: {
      static: { state: "ENABLED", variants: { on: true }, defaultVariant: "on", metadata: { nested: { a: 1 } } },
    },
  }));
  const first = evaluator.evaluateFlag("static");
  (first.flagMetadata!.nested as { a: number }).a = 99;
  expect(evaluator.evaluateFlag("static").flagMetadata).toEqual({ nested: { a: 1 } });
  evaluator.dispose();
});

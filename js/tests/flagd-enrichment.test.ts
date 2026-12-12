/**
 * The core enriches every context: `$flagd.flagKey` and `$flagd.timestamp`
 * (passed as an export argument) replace a caller's `$flagd`, and an unset
 * targetingKey reads as "".
 */
import { describe, it, expect } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

const rule = (cond: unknown) => ({
  state: "ENABLED",
  defaultVariant: "off",
  variants: { on: "on", off: "off" },
  targeting: { if: [cond, "on", "off"] },
});

const CONFIG = JSON.stringify({
  flags: {
    // Required keys known: the filtered path.
    filtered: rule({
      and: [
        { "==": [{ var: "$flagd.flagKey" }, "filtered"] },
        { "===": [{ var: "targetingKey" }, null] },
        { ">": [{ var: "$flagd.timestamp" }, 1_700_000_000] },
      ],
    }),
    // A computed var path: required keys unknown, the full-context path.
    full: rule({
      and: [
        { "==": [{ var: { cat: ["$flagd.", "flagKey"] } }, "full"] },
        { "===": [{ var: "targetingKey" }, null] },
      ],
    }),
  },
});

describe("$flagd enrichment in the core", () => {
  it("takes the filtered and the full-context path", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(CONFIG);
    const keys = (ev as unknown as { cache: { requiredContextKeys: Map<string, Set<string>> } }).cache
      .requiredContextKeys;
    expect(keys.get("filtered")).toBeDefined();
    expect(keys.get("full")).toBeUndefined();
    ev.dispose();
  });

  it("replaces a caller's $flagd and leaves an unset targetingKey absent", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    expect(ev.updateState(CONFIG).success).toBe(true);
    for (const key of ["filtered", "full"]) {
      const spoofed = { $flagd: { flagKey: "other", timestamp: 1 } };
      expect(ev.evaluateFlag(key, spoofed).value, key).toBe("on");
      expect(ev.evaluateFlag(key, { ...spoofed, targetingKey: undefined }).value, key).toBe("on");
      expect(ev.evaluateFlag(key, undefined).value, key).toBe("on");
      expect(ev.evaluateFlag(key, { targetingKey: "u" }).value, key).toBe("off");
    }
    ev.dispose();
  });
});

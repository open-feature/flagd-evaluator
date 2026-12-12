// The update result contract (ARCHITECTURE.md, Update result and Flag-set
// metadata getter): the public result is success, error and changedFlags; the
// module's plumbing feeds the host caches only.
import { describe, it, expect } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

const CONFIG = JSON.stringify({
  metadata: { flagSet: "set-a", $internal: "x" },
  flags: {
    static: { state: "ENABLED", variants: { on: true }, defaultVariant: "on" },
    targeted: {
      state: "ENABLED",
      variants: { on: true, off: false },
      defaultVariant: "off",
      targeting: { if: [{ "==": [{ var: "tier" }, "gold"] }, "on", "off"] },
    },
  },
});

interface Internals {
  cache: {
    preEvaluated: Map<string, unknown>;
    requiredContextKeys: Map<string, Set<string>>;
    flagIndices: Map<string, number>;
  };
}

describe("update result contract", () => {
  it("has only success, error and changedFlags", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const result = ev.updateState(CONFIG);
    expect(Object.keys(result).sort()).toEqual(["changedFlags", "error", "success"]);
    expect(result.success).toBe(true);
    expect(result.error).toBeNull();
    expect([...result.changedFlags].sort()).toEqual(["static", "targeted"]);
    expect(ev.updateState(CONFIG).changedFlags).toEqual([]);

    // The host caches are still built from the module's output.
    const { cache } = ev as unknown as Internals;
    expect(cache.preEvaluated.has("static")).toBe(true);
    expect([...cache.requiredContextKeys.get("targeted")!]).toContain("tier");
    expect(cache.flagIndices.has("targeted")).toBe(true);
    expect(ev.evaluateFlag("targeted", { tier: "gold" }).variant).toBe("on");
    expect(ev.evaluateFlag("static").reason).toBe("STATIC");
    ev.dispose();
  });

  it("reports a rejected configuration with an error and no changed flags", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(CONFIG);
    const result = ev.updateState(JSON.stringify({ flags: { bad: { state: "NOPE" } } }));
    expect(result.success).toBe(false);
    expect(result.error).toBeTruthy();
    expect(result.changedFlags).toEqual([]);
    expect(ev.getFlagSetMetadata()).toEqual({ flagSet: "set-a" });
    ev.dispose();
  });

  it("getFlagSetMetadata() is {} first, a copy, and has no $ keys", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    expect(ev.getFlagSetMetadata()).toEqual({});
    expect(ev.updateState("not json").success).toBe(false);
    expect(ev.getFlagSetMetadata()).toEqual({});

    ev.updateState(CONFIG);
    const md = ev.getFlagSetMetadata();
    expect(md).toEqual({ flagSet: "set-a" });
    md.flagSet = "mallory";
    expect(ev.getFlagSetMetadata()).toEqual({ flagSet: "set-a" });
    ev.dispose();
  });
});

describe("oversized configuration", () => {
  it("is a rejected update, not an exception", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    ev.updateState(CONFIG);
    const result = ev.updateState(" ".repeat(100 * 1024 * 1024 + 1));
    expect(result.success).toBe(false);
    expect(result.error).toContain("exceeds maximum size");
    expect(ev.evaluateFlag("static", {}).value).toBe(true);
    ev.dispose();
  });
});

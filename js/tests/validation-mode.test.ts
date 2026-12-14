import { describe, it, expect, vi, afterEach } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { FlagEvaluatorOptions, ValidationWarnings } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

/** Invalid by the schema only: an unknown state, which the core treats as enabled. */
const BROKEN = JSON.stringify({
  flags: { broken: { state: "BROKEN", variants: { a: true }, defaultVariant: "a" } },
});
const VALID = JSON.stringify({
  flags: { ok: { state: "ENABLED", variants: { a: true }, defaultVariant: "a" } },
});

/** An evaluator whose warnings land in the returned array. */
async function withHandler(options: FlagEvaluatorOptions) {
  const warnings: ValidationWarnings[] = [];
  const ev = await FlagEvaluator.create(WASM_PATH, {
    ...options,
    onValidationWarnings: (w) => warnings.push(w),
  });
  return { ev, warnings };
}

afterEach(() => {
  vi.restoreAllMocks();
});

describe("validation mode", () => {
  it("permissive loads an invalid configuration at once and reports it in the background", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    // Deferred: nothing is reported during updateState.
    expect(warnings).toHaveLength(0);
    expect(ev.evaluateFlag("broken").value).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(1);
    expect(warnings[0].errors.length).toBeGreaterThan(0);
    expect(warnings[0].errors.some((e) => e.path.startsWith("/flags"))).toBe(true);
    ev.dispose();
  });

  it("a newer update supersedes a pending validation", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    expect(ev.updateState(VALID).success).toBe(true);
    await ev.waitForValidation();
    // A valid configuration after an invalid one: only the latest is validated.
    expect(ev.updateState(VALID.replace('"ok"', '"ok2"')).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(0);
    ev.dispose();
  });

  it("validates incremental updates too", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    const flags: Record<string, unknown> = {};
    for (let i = 0; i < 20; i++) flags[`f${i}`] = { state: "ENABLED", variants: { a: true }, defaultVariant: "a" };
    expect(ev.updateState(JSON.stringify({ flags })).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(0);
    flags.f0 = { state: "BROKEN", variants: { a: true }, defaultVariant: "a" };
    expect(ev.updateState(JSON.stringify({ flags })).success).toBe(true);
    expect(ev.incrementalStats().loads).toBe(1);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(1);
    expect(warnings[0].errors.some((e) => e.path.startsWith("/flags"))).toBe(true);
    ev.dispose();
  });

  it("dispose drops a pending validation: no handler call afterwards", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    ev.dispose();
    await ev.waitForValidation();
    await new Promise((r) => setTimeout(r, 10));
    expect(warnings).toHaveLength(0);
  });

  it("off loads an invalid configuration and never reports; strict rejects it", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "off" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    await new Promise((r) => setTimeout(r, 10));
    expect(warnings).toHaveLength(0);
    const r = ev.evaluateFlag("broken");
    expect(r.value).toBe(true);
    expect(r.variant).toBe("a");
    expect(r.reason).toBe("STATIC");
    ev.dispose();

    const strict = await withHandler({});
    const rejected = strict.ev.updateState(BROKEN);
    expect(rejected.success).toBe(false);
    await strict.ev.waitForValidation();
    expect(strict.warnings).toHaveLength(0);
    strict.ev.dispose();
  });

  it("permissiveValidation selects permissive; an explicit validationMode wins", async () => {
    const alias = await withHandler({ permissiveValidation: true });
    expect(alias.ev.updateState(BROKEN).success).toBe(true);
    await alias.ev.waitForValidation();
    expect(alias.warnings).toHaveLength(1);
    alias.ev.dispose();

    const explicit = await withHandler({ permissiveValidation: true, validationMode: "strict" });
    expect(explicit.ev.updateState(BROKEN).success).toBe(false);
    explicit.ev.dispose();
  });

  it("rejects an unknown validationMode", async () => {
    await expect(
      FlagEvaluator.create(WASM_PATH, { validationMode: "lenient" as never }),
    ).rejects.toThrow(/unknown validationMode/);
  });

  it("logs with console.warn by default, and when the handler throws", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const ev = await FlagEvaluator.create(WASM_PATH, { validationMode: "permissive" });
    ev.updateState(BROKEN);
    await ev.waitForValidation();
    expect(warn).toHaveBeenCalledTimes(1);
    expect(String(warn.mock.calls[0][0])).toMatch(/fails schema validation: .*\/flags: /);
    ev.dispose();

    const throwing = await FlagEvaluator.create(WASM_PATH, {
      validationMode: "permissive",
      onValidationWarnings: () => {
        throw new Error("boom");
      },
    });
    throwing.updateState(BROKEN);
    await throwing.waitForValidation();
    expect(warn).toHaveBeenCalledTimes(2);
    expect(String(warn.mock.calls[1][0])).toMatch(/handler threw: boom/);
    // The evaluator keeps working.
    expect(throwing.evaluateFlag("broken").value).toBe(true);
    throwing.dispose();
  });
});

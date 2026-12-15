import { describe, it, expect, vi, afterEach } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { FlagEvaluatorOptions, ValidationWarnings } from "../src/evaluator.js";
import { fnv1a64, missingExports, missingValidatorExports } from "../src/flag-evaluator.js";
import { compileWasm } from "../src/node-wasm.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");
const VALIDATOR_PATH = resolve(__dirname, "../flagd_validator.wasm");

/** The evaluator's private state the tests look at. */
function internals(ev: FlagEvaluator) {
  return ev as unknown as {
    validatorModule: WebAssembly.Module | undefined;
    validatorBytes: Uint8Array | undefined;
    validatorBase: unknown;
    strictValidated: ((configBytes: Uint8Array) => void) | undefined;
    tokens: Uint8Array;
  };
}

/** Twenty valid flags, `f0` replaced by `f0` when given. */
function twenty(f0?: unknown): string {
  const flags: Record<string, unknown> = {};
  for (let i = 0; i < 20; i++) flags[`f${i}`] = { state: "ENABLED", variants: { a: true, b: false }, defaultVariant: "a" };
  if (f0 !== undefined) flags.f0 = f0;
  return JSON.stringify({ flags });
}

/** Invalid by the schema only: an unknown state, which the core treats as enabled. */
const BROKEN = JSON.stringify({
  flags: { broken: { state: "BROKEN", variants: { a: true }, defaultVariant: "a" } },
});
const VALID = JSON.stringify({
  flags: { ok: { state: "ENABLED", variants: { a: true }, defaultVariant: "a" } },
});

/** An evaluator whose warnings land in the returned array. */
async function withHandler(options: FlagEvaluatorOptions & { validatorPath?: string }) {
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

  it("the same configuration again is not validated or reported again", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(1);
    ev.dispose();
  });

  it("the same configuration while its validation is pending does not supersede it", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(1);
    ev.dispose();
  });

  it("a configuration that comes back after a change is validated and reported again", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(ev.updateState(VALID).success).toBe(true);
    await ev.waitForValidation();
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(2);
    ev.dispose();
  });

  it("fnv1a64 matches the reference vectors", () => {
    const enc = (s: string) => new TextEncoder().encode(s);
    expect(fnv1a64(enc(""))).toBe("cbf29ce484222325");
    expect(fnv1a64(enc("a"))).toBe("af63dc4c8601ec8c");
    expect(fnv1a64(enc("foobar"))).toBe("85944171f73967e8");
  });

  it("the evaluator needs neither validate_flags nor set_validation_mode", () => {
    const fn = () => 0;
    const exports: Record<string, unknown> = {
      alloc: fn,
      dealloc: fn,
      load_flags_since: fn,
      take_load_tokens: fn,
      take_load_reduced: fn,
      load_flags_since_possible: fn,
      evaluate_by_index_bin: fn,
      evaluate_by_index_batch_bin: fn,
      binary_result_message: fn,
    };
    expect(missingExports(exports)).toEqual([]);
    const { alloc: _alloc, ...withoutAlloc } = exports;
    expect(missingExports(withoutAlloc)).toEqual(["alloc"]);
    const { take_load_reduced: _reduced, ...withoutReduced } = exports;
    expect(missingExports(withoutReduced)).toEqual(["take_load_reduced"]);
  });

  it("the validator module must export memory, alloc, dealloc and validate_flags", async () => {
    expect(missingValidatorExports(await compileWasm(VALIDATOR_PATH))).toEqual([]);
    expect(missingValidatorExports(await compileWasm(WASM_PATH))).toEqual(["validate_flags"]);
  });

  it("strict rejects via the validator with its JSON as the error, and keeps serving", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    expect(internals(ev).validatorBase).toBeDefined();
    expect(ev.updateState(VALID).success).toBe(true);
    const r = ev.updateState(BROKEN);
    expect(r.success).toBe(false);
    expect(r.changedFlags).toEqual([]);
    const parsed = JSON.parse(r.error!) as { valid: boolean; errors: { path: string; message: string }[] };
    expect(parsed.valid).toBe(false);
    expect(parsed.errors.some((e) => e.path.startsWith("/flags"))).toBe(true);
    expect(ev.evaluateFlag("ok").value).toBe(true);
    expect(ev.evaluateFlag("broken").errorCode).toBe("FLAG_NOT_FOUND");
    ev.dispose();
  });

  it("strict incremental: validates only what the update loaded, rejects an invalid change without a whole load and loads a valid one", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const validated: string[] = [];
    internals(ev).strictValidated = (bytes) => validated.push(new TextDecoder().decode(bytes));
    const first = twenty();
    expect(ev.updateState(first).success).toBe(true);
    // The first load is whole: the whole configuration was validated.
    expect(validated).toEqual([first]);
    const held = internals(ev).tokens.slice();
    expect(held.byteLength).toBe(20 * 24);

    validated.length = 0;
    const bad = ev.updateState(twenty({ state: "BROKEN", variants: { a: true }, defaultVariant: "a" }));
    expect(bad.success).toBe(false);
    expect(bad.changedFlags).toEqual([]);
    const verdict = JSON.parse(bad.error!) as { valid: boolean; errors: { path: string }[] };
    expect(verdict.valid).toBe(false);
    expect(verdict.errors.some((e) => e.path.startsWith("/flags"))).toBe(true);
    // One validation, of the changed flag only: no whole load after the rejection.
    expect(validated).toHaveLength(1);
    expect(Object.keys((JSON.parse(validated[0]) as { flags: object }).flags)).toEqual(["f0"]);
    // The old generation keeps serving, with its tokens.
    expect(internals(ev).tokens).toEqual(held);
    expect(ev.incrementalStats()).toEqual({ loads: 0, errors: 0, lastError: undefined });
    expect(ev.evaluateFlag("f0").value).toBe(true);

    validated.length = 0;
    const good = ev.updateState(twenty({ state: "ENABLED", variants: { a: true, b: false }, defaultVariant: "b" }));
    expect(good).toEqual({ success: true, error: null, changedFlags: ["f0"] });
    expect(validated).toHaveLength(1);
    expect(Object.keys((JSON.parse(validated[0]) as { flags: object }).flags)).toEqual(["f0"]);
    expect(ev.incrementalStats().loads).toBe(1);
    expect(ev.evaluateFlag("f0").value).toBe(false);
    ev.dispose();
  });

  it("strict reports a load error before validating", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const validated: Uint8Array[] = [];
    internals(ev).strictValidated = (bytes) => validated.push(bytes);
    const r = ev.updateState("{not json");
    expect(r.success).toBe(false);
    expect(validated).toHaveLength(0);
    ev.dispose();
  });

  it("off never reads, compiles or instantiates the validator", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH, {
      validationMode: "off",
      validatorPath: resolve(__dirname, "no-such-validator.wasm"),
    });
    expect(ev.updateState(BROKEN).success).toBe(true);
    expect(internals(ev).validatorModule).toBeUndefined();
    expect(internals(ev).validatorBytes).toBeUndefined();
    expect(internals(ev).validatorBase).toBeUndefined();
    ev.dispose();
  });

  it("permissive compiles the validator on the first background validation", async () => {
    const { ev, warnings } = await withHandler({ validationMode: "permissive" });
    expect(internals(ev).validatorModule).toBeUndefined();
    expect(internals(ev).validatorBytes).toBeDefined();
    expect(ev.updateState(BROKEN).success).toBe(true);
    expect(internals(ev).validatorModule).toBeUndefined();
    await ev.waitForValidation();
    expect(internals(ev).validatorModule).toBeDefined();
    expect(warnings).toHaveLength(1);
    ev.dispose();
  });

  it("strict and permissive need the validator module; a missing or wrong one names flagd_validator.wasm", async () => {
    const missing = resolve(__dirname, "no-such-validator.wasm");
    await expect(FlagEvaluator.create(WASM_PATH, { validatorPath: missing })).rejects.toThrow(/flagd_validator\.wasm/);
    await expect(
      FlagEvaluator.create(WASM_PATH, { validationMode: "permissive", validatorPath: missing }),
    ).rejects.toThrow(/flagd_validator\.wasm/);
    // The evaluator module as the validator: compiled, but lacking the exports.
    await expect(FlagEvaluator.create(WASM_PATH, { validatorPath: WASM_PATH })).rejects.toThrow(
      /flagd_validator\.wasm: the validator module lacks validate_flags:/,
    );
  });

  it("permissive with a wrong validator logs instead of failing the update", async () => {
    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const { ev, warnings } = await withHandler({ validationMode: "permissive", validatorPath: WASM_PATH });
    expect(ev.updateState(BROKEN).success).toBe(true);
    await ev.waitForValidation();
    expect(warnings).toHaveLength(0);
    expect(String(warn.mock.calls[0][0])).toMatch(/background schema validation failed: flagd_validator\.wasm/);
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

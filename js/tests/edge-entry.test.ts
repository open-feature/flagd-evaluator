import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { build } from "esbuild";
import * as edgeEntry from "../src/edge.js";
import * as nodeEntry from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const srcDir = resolve(__dirname, "../src");
const wasmBytes = readFileSync(resolve(__dirname, "../flagd_evaluator.wasm"));
const validatorBytes = readFileSync(resolve(__dirname, "../flagd_validator.wasm"));

const config = JSON.stringify({
  flags: {
    static: { state: "ENABLED", defaultVariant: "on", variants: { on: true, off: false } },
    targeted: {
      state: "ENABLED",
      defaultVariant: "off",
      variants: { on: true, off: false },
      targeting: { if: [{ "==": [{ var: "email" }, "a@b.c"] }, "on", "off"] },
    },
  },
});

describe("edge entry", () => {
  // Bundling for a neutral platform fails on any Node built-in (`node:*`, `fs`, ...): nothing is
  // marked external, so every import must resolve to a file in src/.
  it("bundles for a neutral platform without Node built-ins or Node globals", async () => {
    const result = await build({
      entryPoints: [resolve(srcDir, "edge.ts")],
      bundle: true,
      write: false,
      metafile: true,
      platform: "neutral",
      format: "esm",
      logLevel: "silent",
    });
    expect(result.errors).toEqual([]);

    const inputs = Object.keys(result.metafile.inputs);
    expect(inputs.length).toBeGreaterThan(1);
    expect(inputs.filter((i) => /^(node:|[a-z_]+$)/.test(i) || i.includes("node_modules"))).toEqual([]);
    expect(inputs.some((i) => i.endsWith("node-wasm.ts"))).toBe(false);
    for (const input of inputs) {
      for (const imp of result.metafile.inputs[input].imports) {
        expect(imp.external, `${input} -> ${imp.path}`).not.toBe(true);
      }
    }

    // Node globals would break on Workers without nodejs_compat.
    const code = result.outputFiles[0].text.replace(/\/\/.*$/gm, "").replace(/\/\*[\s\S]*?\*\//g, "");
    expect(code).not.toMatch(/\b(Buffer|process|require|__dirname|__filename)\b/);
  });

  it("creates an evaluator from a precompiled module", async () => {
    const module = await WebAssembly.compile(wasmBytes);
    const validator = await WebAssembly.compile(validatorBytes);
    const evaluator = await edgeEntry.FlagEvaluator.fromModule(module, { validator });
    expect(evaluator.updateState(config).success).toBe(true);

    expect(evaluator.evaluateFlag("static", {})).toMatchObject({ value: true, reason: "STATIC" });
    expect(evaluator.evaluateFlag("targeted", { email: "a@b.c" })).toMatchObject({
      value: true,
      reason: "TARGETING_MATCH",
    });
    expect(evaluator.evaluateFlag("missing", {})).toMatchObject({
      reason: "ERROR",
      errorCode: "FLAG_NOT_FOUND",
    });
    evaluator.dispose();
  });

  it("creates an evaluator from bytes", async () => {
    const evaluator = await edgeEntry.FlagEvaluator.fromModule(wasmBytes, { validator: validatorBytes });
    expect(evaluator.updateState(config).success).toBe(true);
    expect(evaluator.evaluateBoolean("static", {}, false).value).toBe(true);
    // Strict validates with the validator module (a flag the core loads, the schema rejects).
    const broken = '{"flags":{"x":{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}}}';
    expect(JSON.parse(evaluator.updateState(broken).error!).valid).toBe(false);
    evaluator.dispose();
  });

  it("strict needs the validator module; off does not", async () => {
    await expect(edgeEntry.FlagEvaluator.fromModule(wasmBytes)).rejects.toThrow(/flagd_validator\.wasm/);
    const off = await edgeEntry.FlagEvaluator.fromModule(wasmBytes, { validationMode: "off" });
    expect(off.updateState(config).success).toBe(true);
    off.dispose();
  });

  it("permissive takes the validator as bytes and compiles it on the first validation", async () => {
    const warnings: unknown[] = [];
    const evaluator = await edgeEntry.FlagEvaluator.fromModule(wasmBytes, {
      validationMode: "permissive",
      validator: validatorBytes,
      onValidationWarnings: (w) => warnings.push(w),
    });
    expect(evaluator.updateState('{"flags":{"x":{"state":"BROKEN","variants":{"a":1},"defaultVariant":"a"}}}').success).toBe(true);
    await evaluator.waitForValidation();
    expect(warnings).toHaveLength(1);
    evaluator.dispose();
  });

  it("accepts a module made in another realm", async () => {
    const { runInNewContext } = await import("node:vm");
    const compileForeign = (bytes: Uint8Array) =>
      runInNewContext("WebAssembly.compile(bytes)", { bytes }) as Promise<WebAssembly.Module>;
    const module = await compileForeign(wasmBytes);
    const validator = await compileForeign(validatorBytes);
    expect(module instanceof WebAssembly.Module).toBe(false);
    const evaluator = await edgeEntry.FlagEvaluator.fromModule(module, { validator });
    expect(evaluator.updateState(config).success).toBe(true);
    evaluator.dispose();
  });

  it("rejects a module of another version", async () => {
    // (module (func (export "alloc")))
    const other = new Uint8Array([
      0, 97, 115, 109, 1, 0, 0, 0, 1, 4, 1, 96, 0, 0, 3, 2, 1, 0, 7, 9, 1, 5, 97, 108, 108, 111,
      99, 0, 0, 10, 4, 1, 2, 0, 11,
    ]);
    await expect(edgeEntry.FlagEvaluator.fromModule(other, { validator: validatorBytes })).rejects.toThrow(/lacks the exports/);
  });

  it("gives the same results as the Node entry, which builds Node instances", async () => {
    const a = await edgeEntry.FlagEvaluator.fromModule(wasmBytes, { validator: validatorBytes });
    const b = await nodeEntry.FlagEvaluator.fromModule(wasmBytes, { validator: validatorBytes });
    expect(b).toBeInstanceOf(nodeEntry.FlagEvaluator);
    a.updateState(config);
    b.updateState(config);
    for (const email of ["a@b.c", "x"]) {
      expect(b.evaluateFlag("targeted", { email })).toEqual(a.evaluateFlag("targeted", { email }));
    }
    a.dispose();
    b.dispose();
  });
});

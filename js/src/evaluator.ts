import { dirname, join } from "node:path";
import { FlagEvaluator as BaseFlagEvaluator } from "./flag-evaluator.js";
import type { FlagEvaluatorOptions, ValidationMode } from "./flag-evaluator.js";
import { compileWasm, readWasm } from "./node-wasm.js";

export type * from "./public-types.js";

/** The options of `create`: the evaluator's, plus where the validator module is. */
export interface CreateOptions extends FlagEvaluatorOptions {
  /**
   * Path of the validator module (default: `flagd_validator.wasm` in the
   * directory of `wasmPath`). Read in `strict` and `permissive` mode, never in
   * `off`; the `validator` option, when given, wins.
   */
  validatorPath?: string;
}

/** Node entry: the evaluator, plus `create` to load the modules from files. */
export class FlagEvaluator extends BaseFlagEvaluator {
  /**
   * Create a new FlagEvaluator by compiling and instantiating the WASM module
   * at `wasmPath`. In `strict` mode the validator module (flagd_validator.wasm,
   * beside `wasmPath` unless `validatorPath` says otherwise) is compiled at the
   * same time; in `permissive` mode it is read now and compiled on the first
   * background validation; in `off` mode it is not touched.
   */
  static async create(wasmPath: string, options?: CreateOptions): Promise<FlagEvaluator> {
    const mode: ValidationMode | undefined =
      options?.validationMode ?? (options?.permissiveValidation ? "permissive" : "strict");
    // `off` needs no validator; an unknown mode is rejected by fromModule.
    if ((mode !== "strict" && mode !== "permissive") || options?.validator !== undefined) {
      return FlagEvaluator.fromModule(await compileWasm(wasmPath), options);
    }
    const validatorPath = options?.validatorPath ?? join(dirname(wasmPath), "flagd_validator.wasm");
    const named = (e: unknown): Error =>
      new Error(`flagd_validator.wasm (${validatorPath}): ${e instanceof Error ? e.message : String(e)}`);
    if (mode === "strict") {
      const [module, validator] = await Promise.all([
        compileWasm(wasmPath),
        compileWasm(validatorPath).catch((e: unknown) => {
          throw named(e);
        }),
      ]);
      return FlagEvaluator.fromModule(module, { ...options, validator });
    }
    // Permissive: read now (a missing file fails here), compiled on the first validation.
    let validator: Uint8Array;
    try {
      validator = readWasm(validatorPath);
    } catch (e) {
      throw named(e);
    }
    return FlagEvaluator.fromModule(await compileWasm(wasmPath), { ...options, validator });
  }

  /** Same as the base `fromModule`, typed as this class (the instance is one: `new this`). */
  static override async fromModule(
    source: WebAssembly.Module | BufferSource,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    return (await super.fromModule(source, options)) as FlagEvaluator;
  }
}

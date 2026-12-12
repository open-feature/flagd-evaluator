import { FlagEvaluator as BaseFlagEvaluator } from "./flag-evaluator.js";
import type { FlagEvaluatorOptions } from "./flag-evaluator.js";
import { compileWasm } from "./node-wasm.js";

export type * from "./public-types.js";

/** Node entry: the evaluator, plus `create` to load the module from a file. */
export class FlagEvaluator extends BaseFlagEvaluator {
  /** Create a new FlagEvaluator by compiling and instantiating the WASM module at `wasmPath`. */
  static async create(
    wasmPath: string,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    return FlagEvaluator.fromModule(await compileWasm(wasmPath), options);
  }

  /** Same as the base `fromModule`, typed as this class (the instance is one: `new this`). */
  static override async fromModule(
    source: WebAssembly.Module | BufferSource,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    return (await super.fromModule(source, options)) as FlagEvaluator;
  }
}

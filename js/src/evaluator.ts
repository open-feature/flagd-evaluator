import { FlagEvaluator as BaseFlagEvaluator } from "./flag-evaluator.js";
import type { FlagEvaluatorOptions } from "./flag-evaluator.js";
import { compileWasm } from "./node-wasm.js";

export type { FlagEvaluatorOptions, EvaluationResult, UpdateStateResult } from "./flag-evaluator.js";

/** Node entry: the evaluator, plus `create` to load the module from a file. */
export class FlagEvaluator extends BaseFlagEvaluator {
  /** Create a new FlagEvaluator by compiling and instantiating the WASM module at `wasmPath`. */
  static async create(
    wasmPath: string,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    return (await FlagEvaluator.fromModule(await compileWasm(wasmPath), options)) as FlagEvaluator;
  }
}

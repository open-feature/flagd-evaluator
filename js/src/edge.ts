/**
 * Edge entry point (Cloudflare Workers, Deno, browsers): no Node built-ins.
 *
 * Create evaluators with `FlagEvaluator.fromModule(module)`, where `module` is the precompiled
 * `WebAssembly.Module` the runtime gives for an imported `.wasm` file.
 */
export { FlagEvaluator } from "./flag-evaluator.js";
export type {
  FlagEvaluatorOptions,
  EvaluationResult,
  UpdateStateResult,
} from "./flag-evaluator.js";

import { loadWasm, unpackPtrLen, readString, WasmBuffer } from "./wasm-runtime.js";
import type { WasmExports } from "./wasm-runtime.js";
import { serializeContext, serializeFilteredContext } from "./context.js";
import type {
  EvaluationResult,
  UpdateStateResult,
  CacheSnapshot,
} from "./types.js";

export type { EvaluationResult, UpdateStateResult };

const MAX_FLAG_KEY_SIZE = 256;
const MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
const MAX_CONFIG_SIZE  = 100 * 1024 * 1024;  // 100MB

export interface FlagEvaluatorOptions {
  permissiveValidation?: boolean;
}

export class FlagEvaluator {
  private wasm: WasmExports;
  private cache: CacheSnapshot;
  private flagKeyBuf: WasmBuffer;
  private contextBuf: WasmBuffer;
  private hasEvalByIndex: boolean;

  private constructor(wasm: WasmExports) {
    this.wasm = wasm;
    this.cache = {
      preEvaluated: new Map(),
      requiredContextKeys: new Map(),
      flagIndices: new Map(),
      flagSetMetadata: {},
    };
    // Pre-allocate reusable buffers
    this.flagKeyBuf = new WasmBuffer(
      wasm.memory,
      wasm.alloc(MAX_FLAG_KEY_SIZE),
      MAX_FLAG_KEY_SIZE,
      "Flag key",
    );
    this.contextBuf = new WasmBuffer(
      wasm.memory,
      wasm.alloc(MAX_CONTEXT_SIZE),
      MAX_CONTEXT_SIZE,
      "Context",
    );
    this.hasEvalByIndex = typeof wasm.evaluate_by_index === "function";
  }

  /** Create a new FlagEvaluator by loading and instantiating the WASM module. */
  static async create(
    wasmPath: string,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    const wasm = await loadWasm(wasmPath);
    const evaluator = new FlagEvaluator(wasm);

    if (options?.permissiveValidation) {
      const packed = wasm.set_validation_mode(1);
      const [ptr, len] = unpackPtrLen(packed);
      // Must read before dealloc
      readString(wasm.memory, ptr, len);
      wasm.dealloc(ptr, len);
    }

    return evaluator;
  }

  /** Update flag state. Returns the parsed result with changed flags. */
  updateState(configJson: string): UpdateStateResult {
    const { wasm } = this;
    const configBytes = new TextEncoder().encode(configJson);
    if (configBytes.byteLength > MAX_CONFIG_SIZE) {
      throw new Error(`Config exceeds maximum size of ${MAX_CONFIG_SIZE} bytes`);
    }

    // Allocate and write config
    const configPtr = wasm.alloc(configBytes.byteLength);
    if (configPtr === 0) {
      throw new Error('Failed to allocate WASM memory for config');
    }
    new Uint8Array(wasm.memory.buffer).set(configBytes, configPtr);

    const packed = wasm.update_state(configPtr, configBytes.byteLength);
    const [resultPtr, resultLen] = unpackPtrLen(packed);

    // Read result before dealloc
    const resultJson = readString(wasm.memory, resultPtr, resultLen);
    wasm.dealloc(resultPtr, resultLen);
    wasm.dealloc(configPtr, configBytes.byteLength);

    const result: UpdateStateResult = JSON.parse(resultJson);

    // Build host-side cache
    this.cache = buildCacheSnapshot(result);

    return result;
  }

  /** Returns the flag-set level metadata from the most recent updateState() call. */
  getFlagSetMetadata(): Record<string, unknown> {
    return this.cache.flagSetMetadata;
  }

  /** Evaluate a flag against the provided context. */
  evaluateFlag(
    flagKey: string,
    context?: Record<string, unknown>,
  ): EvaluationResult {
    // Fast path: pre-evaluated cache hit (static/disabled flags)
    const cached = this.cache.preEvaluated.get(flagKey);
    if (cached) return cached;

    // Determine context serialization strategy. The filtered serializer
    // handles an empty or undefined context itself (it yields the same JSON as
    // serializeContext), so no emptiness check is needed here.
    const requiredKeys = this.cache.requiredContextKeys.get(flagKey);
    const contextJson = requiredKeys
      ? serializeFilteredContext(context, requiredKeys, flagKey)
      : serializeContext(context, flagKey);

    // Pick eval path: evaluate_by_index or evaluate_reusable
    const flagIndex = this.cache.flagIndices.get(flagKey);
    if (
      this.hasEvalByIndex &&
      flagIndex !== undefined &&
      requiredKeys !== undefined
    ) {
      return this.evaluateByIndex(flagIndex, contextJson);
    }
    return this.evaluateReusable(flagKey, contextJson);
  }

  /** Evaluate using the flag's numeric index (avoids flag key serialization). */
  private evaluateByIndex(
    flagIndex: number,
    contextJson: string,
  ): EvaluationResult {
    const { wasm } = this;

    let contextPtr = 0;
    let contextLen = 0;
    if (contextJson) {
      contextLen = this.contextBuf.write(contextJson);
      contextPtr = this.contextBuf.ptr;
    }

    const packed = wasm.evaluate_by_index!(flagIndex, contextPtr, contextLen);
    const [resultPtr, resultLen] = unpackPtrLen(packed);

    // Decode straight from WASM memory; must happen before dealloc
    const resultJson = readString(wasm.memory, resultPtr, resultLen);
    wasm.dealloc(resultPtr, resultLen);

    return JSON.parse(resultJson);
  }

  /** Evaluate using flag key string (fallback path). */
  private evaluateReusable(
    flagKey: string,
    contextJson: string,
  ): EvaluationResult {
    const { wasm } = this;

    const flagKeyLen = this.flagKeyBuf.write(flagKey);

    let contextPtr = 0;
    let contextLen = 0;
    if (contextJson) {
      contextLen = this.contextBuf.write(contextJson);
      contextPtr = this.contextBuf.ptr;
    }

    const packed = wasm.evaluate_reusable(
      this.flagKeyBuf.ptr,
      flagKeyLen,
      contextPtr,
      contextLen,
    );
    const [resultPtr, resultLen] = unpackPtrLen(packed);

    // Decode straight from WASM memory; must happen before dealloc
    const resultJson = readString(wasm.memory, resultPtr, resultLen);
    wasm.dealloc(resultPtr, resultLen);

    return JSON.parse(resultJson);
  }

  /** Release pre-allocated WASM buffers. */
  dispose(): void {
    this.wasm.dealloc(this.flagKeyBuf.ptr, MAX_FLAG_KEY_SIZE);
    this.wasm.dealloc(this.contextBuf.ptr, MAX_CONTEXT_SIZE);
  }
}

/** Build a CacheSnapshot from the WASM update_state response. */
function buildCacheSnapshot(result: UpdateStateResult): CacheSnapshot {
  const preEvaluated = new Map<string, EvaluationResult>();
  if (result.preEvaluated) {
    for (const [key, val] of Object.entries(result.preEvaluated)) {
      preEvaluated.set(key, val);
    }
  }

  const requiredContextKeys = new Map<string, Set<string>>();
  if (result.requiredContextKeys) {
    for (const [key, keys] of Object.entries(result.requiredContextKeys)) {
      requiredContextKeys.set(key, new Set(keys));
    }
  }

  const flagIndices = new Map<string, number>();
  if (result.flagIndices) {
    for (const [key, idx] of Object.entries(result.flagIndices)) {
      flagIndices.set(key, idx);
    }
  }

  return { preEvaluated, requiredContextKeys, flagIndices, flagSetMetadata: result.flagSetMetadata ?? {} };
}

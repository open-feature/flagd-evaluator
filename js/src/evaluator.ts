import { loadWasm, unpackPtrLen, readString, WasmBuffer } from "./wasm-runtime.js";
import type { WasmExports } from "./wasm-runtime.js";
import { serializeContext, serializeFilteredContext } from "./context.js";
import { buildBinaryTable, cloneJson, decodeBinaryResult } from "./binary-result.js";
import type { BinaryFlag, VariantTableEntry } from "./binary-result.js";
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
  /**
   * Use the binary evaluation result when the WASM module has it (default
   * true). `false` forces the JSON result path, e.g. to compare the two.
   */
  binaryResult?: boolean;
}

export class FlagEvaluator {
  private wasm: WasmExports;
  private cache: CacheSnapshot;
  private flagKeyBuf: WasmBuffer;
  private contextBuf: WasmBuffer;
  private hasEvalByIndex: boolean;
  private hasBinaryResult: boolean;
  /** Variant table per flag index, for binary results. */
  private binaryTable: BinaryFlag[] = [];
  private readonly readBinaryMessage = (): string => {
    const [ptr, len] = unpackPtrLen(this.wasm.binary_result_message!());
    // Module-owned buffer: not freed.
    return readString(this.wasm.memory, ptr, len);
  };

  private constructor(wasm: WasmExports, options?: FlagEvaluatorOptions) {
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
    this.hasBinaryResult =
      options?.binaryResult !== false &&
      typeof wasm.evaluate_by_index_bin === "function" &&
      typeof wasm.variant_table === "function" &&
      typeof wasm.binary_result_message === "function";
  }

  /** Create a new FlagEvaluator by loading and instantiating the WASM module. */
  static async create(
    wasmPath: string,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    const wasm = await loadWasm(wasmPath);
    const evaluator = new FlagEvaluator(wasm, options);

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
    if (this.hasBinaryResult && result.success) {
      this.binaryTable = this.fetchBinaryTable();
    }

    return result;
  }

  /**
   * Returns the flag-set level metadata from the most recent updateState()
   * call, as a copy the caller may modify.
   */
  getFlagSetMetadata(): Record<string, unknown> {
    return cloneJson(this.cache.flagSetMetadata) as Record<string, unknown>;
  }

  /** Evaluate a flag against the provided context. */
  evaluateFlag(
    flagKey: string,
    context?: Record<string, unknown>,
  ): EvaluationResult {
    // Fast path: pre-evaluated cache hit (static/disabled flags). The cached
    // result is shared: hand out a copy, like the other paths' fresh results.
    const cached = this.cache.preEvaluated.get(flagKey);
    if (cached) return copyResult(cached);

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
      return this.hasBinaryResult
        ? this.evaluateBinary(flagIndex, contextJson)
        : this.evaluateByIndex(flagIndex, contextJson);
    }
    return this.evaluateReusable(flagKey, contextJson);
  }

  /** The variant table of the current state, from the `variant_table` export. */
  private fetchBinaryTable(): BinaryFlag[] {
    const { wasm } = this;
    const [ptr, len] = unpackPtrLen(wasm.variant_table!());
    const json = readString(wasm.memory, ptr, len);
    wasm.dealloc(ptr, len);
    return buildBinaryTable(JSON.parse(json) as VariantTableEntry[]);
  }

  /**
   * Evaluate by index with the binary result: one WASM call, no result
   * memory. Falls back to the JSON result for a code that doesn't fit the
   * table (not expected).
   */
  private evaluateBinary(
    flagIndex: number,
    contextJson: string,
  ): EvaluationResult {
    const contextLen = contextJson ? this.contextBuf.write(contextJson) : 0;
    const contextPtr = contextLen ? this.contextBuf.ptr : 0;
    const code = this.wasm.evaluate_by_index_bin!(flagIndex, contextPtr, contextLen);
    const flag = this.binaryTable[flagIndex];
    const result =
      flag && decodeBinaryResult(code, flag, this.readBinaryMessage);
    return result ?? this.evaluateByIndex(flagIndex, contextJson);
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

/**
 * A copy of a cached result the caller may modify: a new result object (with
 * the JSON result's property order), an object or array value deep-copied,
 * and a copy of the metadata. Primitive values (the common case) need no copy.
 */
function copyResult(cached: EvaluationResult): EvaluationResult {
  let value = cached.value;
  if (value !== null && typeof value === "object") value = cloneJson(value);
  const result: EvaluationResult =
    cached.variant === undefined
      ? { value, reason: cached.reason }
      : { value, variant: cached.variant, reason: cached.reason };
  if (cached.errorCode !== undefined) result.errorCode = cached.errorCode;
  if (cached.errorMessage !== undefined) result.errorMessage = cached.errorMessage;
  if (cached.flagMetadata !== undefined) result.flagMetadata = copyMetadata(cached.flagMetadata);
  return result;
}

/**
 * A copy of flag metadata. Its values are primitives in a valid config; a
 * nested value (permissive validation) is deep-copied.
 */
function copyMetadata(md: Record<string, unknown>): Record<string, unknown> {
  const out = { ...md };
  for (const key in out) {
    const v = out[key];
    if (v !== null && typeof v === "object") out[key] = cloneJson(v);
  }
  return out;
}

/**
 * Build a CacheSnapshot from the WASM update_state response. Cached results
 * and metadata are copies: the response is returned to the caller, who may
 * modify it.
 */
function buildCacheSnapshot(result: UpdateStateResult): CacheSnapshot {
  const preEvaluated = new Map<string, EvaluationResult>();
  if (result.preEvaluated) {
    for (const [key, val] of Object.entries(result.preEvaluated)) {
      preEvaluated.set(key, cloneJson(val) as EvaluationResult);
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

  const flagSetMetadata = cloneJson(result.flagSetMetadata ?? {}) as Record<string, unknown>;
  return { preEvaluated, requiredContextKeys, flagIndices, flagSetMetadata };
}

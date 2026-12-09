import { loadWasm, unpackPtrLen, readString, WasmBuffer } from "./wasm-runtime.js";
import type { WasmExports } from "./wasm-runtime.js";
import { serializeContext, serializeFilteredContext } from "./context.js";
import { BinaryContextWriter } from "./binary-context.js";
import { buildBinaryTable, cloneJson, decodeBinaryResult } from "./binary-result.js";
import type { BinaryFlag, VariantTableEntry } from "./binary-result.js";
import type {
  EvaluationResult,
  UpdateStateResult,
  CacheSnapshot,
} from "./types.js";

export type { EvaluationResult, UpdateStateResult };

const MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
const MAX_CONFIG_SIZE  = 100 * 1024 * 1024;  // 100MB

export interface FlagEvaluatorOptions {
  permissiveValidation?: boolean;
  /** Prototype: send binary contexts for flags with required keys (#135). */
  binaryContext?: boolean;
}

/** The exports the evaluator calls; a module without one of them is rejected. */
const REQUIRED_EXPORTS = [
  "alloc",
  "dealloc",
  "update_state",
  "set_validation_mode",
  "evaluate_by_index_bin",
  "variant_table",
  "binary_result_message",
] as const;

export class FlagEvaluator {
  private wasm: WasmExports;
  private cache: CacheSnapshot;
  /** Whether a configuration was loaded: before, no flag has an index. */
  private loaded = false;
  private contextBuf: WasmBuffer;
  /** Binary context writer over the same region, when enabled. */
  private binaryContext: BinaryContextWriter | undefined;
  /** Sorted required keys per flag, for binary contexts. */
  private requiredKeyLists = new Map<string, readonly string[]>();
  /** Variant table per flag index, for binary results. */
  private binaryTable: BinaryFlag[] = [];
  private readonly readBinaryMessage = (): string => {
    const [ptr, len] = unpackPtrLen(this.wasm.binary_result_message());
    // Module-owned buffer: not freed.
    return readString(this.wasm.memory, ptr, len);
  };

  private constructor(wasm: WasmExports) {
    this.wasm = wasm;
    this.cache = {
      preEvaluated: new Map(),
      requiredContextKeys: new Map(),
      flagIndices: new Map(),
      flagSetMetadata: {},
      notFoundMetadata: undefined,
    };
    // Pre-allocate the reusable context buffer
    this.contextBuf = new WasmBuffer(
      wasm.memory,
      wasm.alloc(MAX_CONTEXT_SIZE),
      MAX_CONTEXT_SIZE,
      "Context",
    );
  }

  /** Create a new FlagEvaluator by loading and instantiating the WASM module. */
  static async create(
    wasmPath: string,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    const wasm = await loadWasm(wasmPath);
    const missing = REQUIRED_EXPORTS.filter(
      (name) => typeof wasm[name] !== "function",
    );
    if (missing.length > 0) {
      throw new Error(
        `WASM module ${wasmPath} lacks the exports ${missing.join(", ")}: ` +
          "use the flagd_evaluator.wasm of this package version",
      );
    }
    const evaluator = new FlagEvaluator(wasm);
    if (options?.binaryContext && typeof wasm.evaluate_by_index_bin_ctx === "function") {
      evaluator.binaryContext = new BinaryContextWriter(
        wasm.memory,
        evaluator.contextBuf.ptr,
        MAX_CONTEXT_SIZE,
      );
    }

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

    // Build host-side cache. A rejected configuration leaves the module's
    // flags in place, so the cache stays too.
    if (result.success) {
      this.cache = buildCacheSnapshot(result);
      this.requiredKeyLists = new Map(
        Object.entries(result.requiredContextKeys ?? {}).map(([k, v]) => [k, [...v].sort(byUtf8)]),
      );
      this.binaryTable = this.fetchBinaryTable();
      this.loaded = true;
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

    // Every flag of the configuration has an index; unknown flags are
    // answered here, without WASM.
    const flagIndex = this.cache.flagIndices.get(flagKey);
    if (flagIndex === undefined) return this.flagNotFound(flagKey);

    // The context, enriched with targetingKey and $flagd on the host: filtered
    // to the flag's required keys when they are known, else in full. Both
    // serializers handle an empty or undefined context.
    const writer = this.binaryContext;
    if (writer) {
      const keys = this.requiredKeyLists.get(flagKey);
      if (keys) {
        const len = writer.write(context, keys, Math.floor(Date.now() / 1000));
        const code = this.wasm.evaluate_by_index_bin_ctx!(flagIndex, writer.ptr, len);
        return this.decode(flagIndex, code);
      }
    }
    const requiredKeys = this.cache.requiredContextKeys.get(flagKey);
    const contextJson = requiredKeys
      ? serializeFilteredContext(context, requiredKeys, flagKey)
      : serializeContext(context, flagKey);
    return this.evaluateBinary(flagIndex, contextJson);
  }

  /**
   * The core's result for a flag the configuration doesn't have: FLAG_NOT_FOUND
   * with the flag-set metadata (without `$` keys), or, before the first
   * configuration, its error for an evaluation without state.
   */
  private flagNotFound(flagKey: string): EvaluationResult {
    if (!this.loaded) {
      return {
        value: null,
        reason: "ERROR",
        errorCode: "FLAG_NOT_FOUND",
        errorMessage: "Flag state not initialized. Call update_state first.",
      };
    }
    const result: EvaluationResult = {
      value: null,
      reason: "FLAG_NOT_FOUND",
      errorCode: "FLAG_NOT_FOUND",
      errorMessage: `Flag '${flagKey}' not found in configuration`,
    };
    const md = this.cache.notFoundMetadata;
    if (md !== undefined) result.flagMetadata = copyMetadata(md);
    return result;
  }

  /** The variant table of the current state, from the `variant_table` export. */
  private fetchBinaryTable(): BinaryFlag[] {
    const { wasm } = this;
    const [ptr, len] = unpackPtrLen(wasm.variant_table());
    const json = readString(wasm.memory, ptr, len);
    wasm.dealloc(ptr, len);
    return buildBinaryTable(JSON.parse(json) as VariantTableEntry[]);
  }

  /**
   * Evaluate by index with the binary result: one WASM call, no result
   * memory. A code that doesn't fit the table (fetched with the same state,
   * so not expected) is a GENERAL error.
   */
  private evaluateBinary(
    flagIndex: number,
    contextJson: string,
  ): EvaluationResult {
    const contextLen = contextJson ? this.contextBuf.write(contextJson) : 0;
    const contextPtr = contextLen ? this.contextBuf.ptr : 0;
    const code = this.wasm.evaluate_by_index_bin(flagIndex, contextPtr, contextLen);
    return this.decode(flagIndex, code);
  }

  /** The result of a binary code for the flag at `flagIndex`. */
  private decode(flagIndex: number, code: number): EvaluationResult {
    const flag = this.binaryTable[flagIndex];
    const result =
      flag && decodeBinaryResult(code, flag, this.readBinaryMessage);
    return (
      result ?? {
        value: null,
        reason: "ERROR",
        errorCode: "GENERAL",
        errorMessage: `Binary result 0x${(code >>> 0).toString(16)} does not fit the variant table`,
      }
    );
  }

  /** Release pre-allocated WASM buffers. */
  dispose(): void {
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
  // FLAG_NOT_FOUND carries the flag-set metadata without `$` keys (absent when empty).
  const visible = Object.entries(flagSetMetadata).filter(([key]) => !key.startsWith("$"));
  const notFoundMetadata = visible.length > 0 ? Object.fromEntries(visible) : undefined;
  return { preEvaluated, requiredContextKeys, flagIndices, flagSetMetadata, notFoundMetadata };
}

/** Byte-wise UTF-8 order, as the core sorts the required keys. */
function byUtf8(a: string, b: string): number {
  const x = Buffer.from(a);
  const y = Buffer.from(b);
  return Buffer.compare(x, y);
}

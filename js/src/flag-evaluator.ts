import {
  instantiate,
  readString,
  spawn,
  takeSnapshot,
  unpackPtrLen,
  WasmBuffer,
} from "./wasm-runtime.js";
import type { MemorySnapshot, ValidatorExports, WasmExports } from "./wasm-runtime.js";
import { ContextPlan, serializeContext, serializeFilteredContext } from "./context.js";
import { buildBinaryTable, cloneJson, decodeBinaryResult, publicReason } from "./binary-result.js";
import type { BinaryFlag } from "./binary-result.js";
import type {
  EvaluationResult,
  LoadFlagsResponse,
  UpdateStateResult,
  ValidationError,
  ValidationMode,
  ValidationWarnings,
} from "./types.js";

export type { EvaluationResult, UpdateStateResult, ValidationError, ValidationMode, ValidationWarnings };

/** Host-side cache built from the module's load_flags output. */
interface CacheSnapshot {
  preEvaluated: Map<string, EvaluationResult>;
  requiredContextKeys: Map<string, Set<string>>;
  flagIndices: Map<string, number>;
  /** Each flag's definition hash: the next update's changedFlags are computed against it. */
  hashes: Map<string, string>;
  /** The flag-set metadata without `$` keys: what getFlagSetMetadata() returns. */
  flagSetMetadata: Record<string, unknown>;
  /** The metadata of an unknown flag's result (FLAG_NOT_FOUND): flagSetMetadata, absent when empty. */
  notFoundMetadata: Record<string, unknown> | undefined;
  /** The flags laid out for evaluateAll, built on first use. */
  batch?: SnapshotBatch;
}

/** A snapshot's flags laid out for evaluateAll. */
interface SnapshotBatch {
  /** Answered on the host (pre-evaluated), sorted. */
  static: string[];
  /** Evaluated in WASM, in flag index order. */
  keys: string[];
  /** The index of each of `keys`. */
  indices: number[];
  /** The indices as little-endian u32, the batch export's input. */
  ids: Uint8Array;
}

const MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
const MAX_CONFIG_SIZE  = 100 * 1024 * 1024;  // 100MB
/**
 * The context buffer an instance starts with. It grows on demand up to
 * MAX_CONTEXT_SIZE, and only on the instance that needs it: a buffer of
 * MAX_CONTEXT_SIZE took 16 of an idle instance's ~44 memory pages (#277).
 */
const CONTEXT_BUF_SIZE = 16 * 1024;

export interface FlagEvaluatorOptions {
  /** Same as `validationMode: "permissive"`; `validationMode`, when given, wins. */
  permissiveValidation?: boolean;
  /** How updateState() validates against the flagd schema (default `strict`, see ValidationMode). */
  validationMode?: ValidationMode;
  /**
   * Called in `permissive` mode when the background validation of the
   * latest loaded configuration found schema errors (default: `console.warn`).
   * An exception it throws is caught and logged.
   */
  onValidationWarnings?: (warnings: ValidationWarnings) => void;
  /**
   * The schema validator module (flagd_validator.wasm, #348), compiled or as
   * bytes: required in `strict` and `permissive` mode, never used in `off`.
   * `strict` compiles bytes at creation, `permissive` on its first background
   * validation (synchronously: on runtimes that forbid compiling at runtime,
   * pass a `WebAssembly.Module`).
   */
  validator?: WebAssembly.Module | BufferSource;
}

const MODES: readonly ValidationMode[] = ["strict", "permissive", "off"];

/** The mode `options` select: `validationMode`, else `permissive` for `permissiveValidation`, else `strict`. */
function validationModeOf(options: FlagEvaluatorOptions | undefined): ValidationMode {
  const mode = options?.validationMode ?? (options?.permissiveValidation ? "permissive" : "strict");
  if (!MODES.includes(mode)) {
    throw new Error(`FlagEvaluator: unknown validationMode ${JSON.stringify(mode)} (strict, permissive or off)`);
  }
  return mode;
}

/** The default warnings handler: one console.warn. */
function warnValidation(warnings: ValidationWarnings): void {
  const errors = warnings.errors.map((e) => `${e.path || "(root)"}: ${e.message}`).join("; ");
  console.warn(`flagd-evaluator: the loaded configuration fails schema validation: ${errors}`);
}

/** A configuration waiting for background validation, with the sequence number of its update. */
interface PendingValidation {
  seq: number;
  configBytes: Uint8Array;
}

/** The exports the evaluator calls; a module without one of them is rejected. */
const REQUIRED_EXPORTS = [
  "alloc",
  "dealloc",
  "load_flags_since",
  "take_load_tokens",
  "take_load_reduced",
  "load_flags_since_possible",
  "evaluate_by_index_bin",
  "evaluate_by_index_batch_bin",
  "binary_result_message",
] as const;

/** The functions the validator module (flagd_validator.wasm) must export, besides `memory`. */
const VALIDATOR_EXPORTS = ["alloc", "dealloc", "validate_flags"] as const;

/**
 * The evaluator exports `wasm` lacks.
 * @internal Exported for tests.
 */
export function missingExports(wasm: object): string[] {
  return REQUIRED_EXPORTS.filter((name) => typeof (wasm as Record<string, unknown>)[name] !== "function");
}

/**
 * The validator exports `module` (flagd_validator.wasm) lacks, and
 * `imports` when it imports anything.
 * @internal Exported for tests.
 */
export function missingValidatorExports(module: WebAssembly.Module): string[] {
  const exports = new Map(WebAssembly.Module.exports(module).map((e) => [e.name, e.kind]));
  const missing: string[] = [];
  if (exports.get("memory") !== "memory") missing.push("memory");
  for (const name of VALIDATOR_EXPORTS) if (exports.get(name) !== "function") missing.push(name);
  if (WebAssembly.Module.imports(module).length > 0) missing.push("(no imports)");
  return missing;
}

/** Throws unless `module` is a usable flagd_validator.wasm. */
function checkValidatorModule(module: WebAssembly.Module): void {
  const missing = missingValidatorExports(module);
  if (missing.length > 0) {
    throw new Error(
      `the validator module lacks ${missing.join(", ")}: ` +
        "use a flagd_validator.wasm built from the same revision as this wrapper (cd js && make wasm)",
    );
  }
}

/** Whether `source` is a `WebAssembly.Module`: a tag check, so a module of another realm (vm context, iframe) is one too. */
function isWasmModule(source: unknown): source is WebAssembly.Module {
  return Object.prototype.toString.call(source) === "[object WebAssembly.Module]";
}

/** A copy of `source`'s bytes: the caller may reuse its buffer. */
function copyBytes(source: BufferSource): Uint8Array<ArrayBuffer> {
  if (ArrayBuffer.isView(source)) {
    return new Uint8Array(source.buffer, source.byteOffset, source.byteLength).slice();
  }
  return new Uint8Array(source).slice();
}

/**
 * A 64-bit FNV-1a hash of `bytes`, as 16 hex digits: computed in four 16-bit
 * limbs, synchronously and without `node:crypto`, so edge runtimes have it.
 * @internal Exported for tests.
 */
export function fnv1a64(bytes: Uint8Array): string {
  // Offset basis 0xcbf29ce484222325, low limb first.
  let h0 = 0x2325, h1 = 0x8422, h2 = 0x9ce4, h3 = 0xcbf2;
  for (let i = 0; i < bytes.length; i++) {
    h0 ^= bytes[i];
    // Multiply by the prime 0x100000001b3 = 2^40 + 0x1b3, modulo 2^64.
    const t0 = h0 * 0x1b3;
    let t1 = h1 * 0x1b3;
    let t2 = h2 * 0x1b3 + (h0 << 8);
    const t3 = h3 * 0x1b3 + (h1 << 8);
    t1 += t0 >>> 16;
    h0 = t0 & 0xffff;
    t2 += t1 >>> 16;
    h1 = t1 & 0xffff;
    h3 = (t3 + (t2 >>> 16)) & 0xffff;
    h2 = t2 & 0xffff;
  }
  const hex = (n: number) => n.toString(16).padStart(4, "0");
  return hex(h3) + hex(h2) + hex(h1) + hex(h0);
}

/**
 * Evaluates flags in one WASM instance.
 *
 * The instance serves a **generation**: one loaded and validated configuration
 * (or none yet) and a snapshot of the instance's memory, taken while it is
 * idle. A replacement instance is spawned from the snapshot (see `spawn`):
 *
 * - **update:** `updateState` loads the configuration in a fresh instance
 *   spawned from the loader snapshot (set up, with an empty configuration
 *   loaded, and no flags), so a generation's memory holds its own load only. On success, that instance and its snapshot become the current
 *   generation; on failure, it is dropped and the current instance keeps
 *   serving, untouched.
 * - **recovery:** an evaluation whose WASM call traps returns a GENERAL error;
 *   the instance, whose memory may be mid-operation, is replaced by one spawned
 *   from the snapshot, so the next evaluation succeeds.
 * - **recycle:** WASM memory never shrinks. When an evaluation leaves the
 *   instance's memory above twice the snapshot's size, the instance is replaced
 *   by one spawned from the snapshot after that evaluation.
 *
 * Schema validation runs in a second module, flagd_validator.wasm (#348), in
 * a throwaway instance spawned from the validator snapshot (an instance of
 * that module that has validated an empty configuration, so the schema is
 * compiled in it):
 *
 * - `strict` validates what each update loaded before publishing it (#362):
 *   the whole configuration after a whole load; after an incremental load
 *   only what it loaded (`take_load_reduced`: the changed and new flags and
 *   every non-flag member), since every kept flag passed validation when it
 *   was loaded. An invalid configuration is rejected with the validator's JSON
 *   as the error; the loading instance is dropped and the current generation
 *   keeps serving. The validator module is compiled at creation.
 * - `permissive` loads without validation: each successful update schedules
 *   one deferred validation (`setTimeout(0)`, at most one at a time, latest
 *   wins) of the whole configuration. The validator module is compiled on the
 *   first one.
 * - `off` never compiles or instantiates the validator module.
 */
export class FlagEvaluator {
  private readonly module: WebAssembly.Module;
  private wasm: WasmExports;
  /** The current generation's memory snapshot. */
  private snapshot: MemorySnapshot;
  /** The snapshot whole loads start from (see `loaderSnapshot`); made on the first update. */
  private loader: MemorySnapshot | undefined;
  /** The validator module (flagd_validator.wasm): set at creation in `strict` mode, on the first validation in `permissive`, never in `off`. */
  private validatorModule: WebAssembly.Module | undefined;
  /** The validator module's bytes, compiled on the first background validation (`permissive`). */
  private validatorBytes: Uint8Array<ArrayBuffer> | undefined;
  /** A validator-module instance's memory after a warm-up validation: every validation spawns from it. */
  private validatorBase: MemorySnapshot | undefined;
  /** Receives the bytes each strict validation validates. @internal Test hook. */
  private strictValidated: ((configBytes: Uint8Array) => void) | undefined;
  /** Memory size in bytes above which the instance is recycled: twice the snapshot. */
  private recycleAbove: number;
  private cache: CacheSnapshot;
  /** Whether a configuration was loaded: before, no flag has an index. */
  private loaded = false;
  private disposed = false;
  /** The instance's context buffer: its snapshot's, or a larger one it grew to. */
  private contextBuf: WasmBuffer;
  /** The current second for `$flagd.timestamp`, and as a BigInt for the i64 export argument (converted once per second). */
  private second = -1;
  private secondBig = 0n;
  /** The instance's batch id buffer (allocated on first use, grown geometrically); 0 when none. */
  private batchPtr = 0;
  private batchCap = 0;
  /** Variant table per flag index, for binary results. */
  private binaryTable: BinaryFlag[] = [];
  /**
   * The reuse token record of each flag by index (#330): what the next update
   * sends to load only the changed flags. Empty: it loads the whole configuration.
   */
  private tokens: Uint8Array = new Uint8Array(0);
  /** The memory size and flag count of the last whole load's snapshot: bound an incremental load's (`incrementalLimit`). */
  private wholeBytes = 0;
  private wholeFlags = 0;
  /** Updates that loaded only the changed flags. */
  private incrementalLoads = 0;
  /** Incremental attempts that failed with an error (not a refusal), and the last error: each fell back to a whole load. */
  private incrementalErrors = 0;
  private lastIncrementalError: string | undefined;
  private readonly validationMode: ValidationMode;
  private readonly onValidationWarnings: (warnings: ValidationWarnings) => void;
  /** Successful updates with a new configuration: a validation reports only for the latest one. */
  private updateSeq = 0;
  /** The hash (`fnv1a64`) of the latest configuration posted for validation; an identical one is not validated again. */
  private postedHash: string | undefined;
  /** The latest update's configuration, waiting for the scheduled validation (latest wins). */
  private pendingValidation: PendingValidation | undefined;
  /** The scheduled validation; at most one. */
  private validationTimer: ReturnType<typeof setTimeout> | undefined;
  private readonly readBinaryMessage = (): string => {
    const [ptr, len] = unpackPtrLen(this.wasm.binary_result_message());
    // Module-owned buffer: not freed.
    return readString(this.wasm.memory, ptr, len);
  };

  protected constructor(
    module: WebAssembly.Module,
    wasm: WasmExports,
    options?: FlagEvaluatorOptions,
    validator?: { module?: WebAssembly.Module; bytes?: Uint8Array<ArrayBuffer> },
  ) {
    this.module = module;
    this.validationMode = validationModeOf(options);
    if (this.validationMode !== "off") {
      this.validatorModule = validator?.module;
      this.validatorBytes = validator?.bytes;
      if (!this.validatorModule && !this.validatorBytes) {
        throw new Error(
          `FlagEvaluator: validationMode "${this.validationMode}" needs the validator module ` +
            "(flagd_validator.wasm): pass it as the `validator` option, or use validationMode \"off\"",
        );
      }
      // Strict compiles (and checks) the validator now; permissive on its first validation.
      if (this.validationMode === "strict") this.validatorSnapshot();
    }
    this.onValidationWarnings = options?.onValidationWarnings ?? warnValidation;
    this.cache = {
      preEvaluated: new Map(),
      requiredContextKeys: new Map(),
      flagIndices: new Map(),
      hashes: new Map(),
      flagSetMetadata: {},
      notFoundMetadata: undefined,
    };
    // Pre-allocate the reusable context buffer
    const contextPtr = wasm.alloc(CONTEXT_BUF_SIZE);
    // The setup is done: the first generation, without a configuration.
    this.wasm = wasm;
    this.snapshot = takeSnapshot(wasm.memory, contextPtr, CONTEXT_BUF_SIZE);
    this.recycleAbove = 2 * this.snapshot.bytes.byteLength;
    this.contextBuf = FlagEvaluator.contextBufferOf(wasm, this.snapshot);
  }

  /** The context buffer of `wasm`, an instance spawned from `snapshot`. */
  private static contextBufferOf(wasm: WasmExports, snapshot: MemorySnapshot): WasmBuffer {
    return new WasmBuffer(wasm.memory, snapshot.contextPtr, snapshot.contextSize);
  }

  /** Serve with `wasm`, an instance at `snapshot`; the previous instance is dropped. */
  private attach(wasm: WasmExports, snapshot: MemorySnapshot): void {
    this.wasm = wasm;
    this.contextBuf = FlagEvaluator.contextBufferOf(wasm, snapshot);
    this.snapshot = snapshot;
    this.recycleAbove = 2 * snapshot.bytes.byteLength;
    // A snapshot never holds a batch buffer: the new instance has none.
    this.batchPtr = 0;
    this.batchCap = 0;
  }

  /** Replace the instance with one spawned from the current generation's snapshot. */
  private respawn(): void {
    this.attach(spawn(this.module, this.snapshot), this.snapshot);
  }

  /**
   * Create a FlagEvaluator from a compiled `WebAssembly.Module` (as Workers and other edge
   * runtimes import `.wasm` files) or from the module's bytes (compiled here; runtimes that
   * forbid compiling at runtime reject that, so pass a `Module` there).
   */
  static async fromModule(
    source: WebAssembly.Module | BufferSource,
    options?: FlagEvaluatorOptions,
  ): Promise<FlagEvaluator> {
    const mode = validationModeOf(options);
    const validatorSource = mode === "off" ? undefined : options?.validator;
    // Strict compiles the validator's bytes now, alongside the evaluator's.
    const compileValidator =
      mode === "strict" && validatorSource !== undefined && !isWasmModule(validatorSource)
        ? WebAssembly.compile(validatorSource).catch((e: unknown) => {
            throw new Error(`flagd_validator.wasm: ${errorMessage(e)}`);
          })
        : undefined;
    const [module, compiledValidator] = await Promise.all([
      isWasmModule(source) ? source : WebAssembly.compile(source),
      compileValidator,
    ]);
    const wasm = instantiate(module);
    const missing = missingExports(wasm);
    if (missing.length > 0) {
      throw new Error(
        `WASM module lacks the exports ${missing.join(", ")}: ` +
          "use a flagd_evaluator.wasm built from the same revision as this wrapper (cd js && make wasm)",
      );
    }

    let validator: { module?: WebAssembly.Module; bytes?: Uint8Array<ArrayBuffer> } | undefined;
    if (compiledValidator) validator = { module: compiledValidator };
    else if (isWasmModule(validatorSource)) validator = { module: validatorSource };
    else if (validatorSource !== undefined) validator = { bytes: copyBytes(validatorSource) };
    return new this(module, wasm, options, validator);
  }

  /**
   * Update flag state. Returns the parsed result with changed flags.
   *
   * When a configuration is loaded, only the flags that changed are loaded, in
   * an instance spawned from the current snapshot, which holds the others
   * (#330). Otherwise, or when that is not possible (most flags or a top-level
   * member changed, a rejection, the instance's memory grew past the last
   * whole load's), the whole configuration is loaded in a fresh
   * instance spawned from the loader snapshot. In `strict` mode what was
   * loaded is validated before it is published (see the class comment); an
   * invalid incremental update is rejected, not loaded whole. On success, that instance
   * and its snapshot replace the current ones; on failure (a rejected
   * configuration, or a trap while loading), the current instance keeps
   * serving and the result reports the error. The changed flags are those
   * added, removed, or with a different definition hash than in the
   * configuration that was serving.
   */
  updateState(configJson: string): UpdateStateResult {
    this.assertNotDisposed();
    const configBytes = new TextEncoder().encode(configJson);
    if (configBytes.byteLength > MAX_CONFIG_SIZE) {
      return {
        success: false,
        error: `Config exceeds maximum size of ${MAX_CONFIG_SIZE} bytes`,
        changedFlags: [],
      };
    }

    let wasm: WasmExports;
    let loader: MemorySnapshot;
    let loaded: { cache: CacheSnapshot; binaryTable: BinaryFlag[] };
    let tokens: Uint8Array;
    try {
      loader = this.loaderSnapshot();
      wasm = spawn(this.module, loader);
      // Only the changed flags, in an instance spawned from the current
      // snapshot (#330), when the module would load them, so an update that
      // loads whole (most flags or a top-level member changed) copies no
      // snapshot for nothing. Asked in the serving instance (no evaluation
      // runs meanwhile): a successful update replaces it anyway, so the
      // question leaves no instance for V8 to free (a throwaway instance per
      // update raised the sync peak by up to a fifth at 20,000 flags), and
      // not in `wasm`, whose memory would keep the question's garbage.
      if (this.loaded && this.tokens.byteLength > 0 && loadPossible(this.wasm, configBytes, this.tokens)) {
        const incremental = this.updateIncremental(configBytes);
        // Done, or rejected by strict validation: no whole load either way.
        if (incremental) {
          if (incremental.success) this.scheduleValidation(configBytes);
          return incremental;
        }
      }
      const result = loadFlags(wasm, configBytes);
      // A rejected configuration drops the loading instance: the current
      // instance and host-side cache keep serving.
      if (!result.success) {
        return { success: false, error: result.error ?? "load_flags returned success=false", changedFlags: [] };
      }
      loaded = buildCacheSnapshot(result);
      tokens = recordsOf(result, loaded.binaryTable.length);
    } catch (e) {
      // The loading instance is dropped; the current one keeps serving.
      return { success: false, error: `load_flags failed: ${errorMessage(e)}`, changedFlags: [] };
    }
    // Strict: validate the whole configuration before publishing; a rejection
    // drops the loading instance.
    const rejected = this.validateStrict(configBytes);
    if (rejected) return rejected;

    const changedFlags = diffHashes(this.loaded ? this.cache.hashes : undefined, loaded.cache.hashes);
    // The loader never evaluated: its context buffer is the one of the
    // snapshot it was spawned from.
    const snapshot = takeSnapshot(wasm.memory, loader.contextPtr, loader.contextSize);
    // Swap the generation: instance, snapshot and cache together.
    this.attach(wasm, snapshot);
    this.cache = loaded.cache;
    this.binaryTable = loaded.binaryTable;
    this.tokens = tokens;
    this.wholeBytes = snapshot.bytes.byteLength;
    this.wholeFlags = loaded.binaryTable.length;
    this.loaded = true;
    this.scheduleValidation(configBytes);
    return { success: true, error: null, changedFlags };
  }

  /**
   * In `strict` mode, validate what a load loaded before it is published, in
   * a validator instance: the whole configuration, or what an incremental
   * load loaded. The rejection to return, or `undefined` when it is valid or
   * the mode is not strict. Never throws.
   */
  private validateStrict(configBytes: Uint8Array): UpdateStateResult | undefined {
    if (this.validationMode !== "strict") return undefined;
    let verdict: { json: string; valid: boolean };
    try {
      this.strictValidated?.(configBytes);
      verdict = validateConfig(this.spawnValidator(), configBytes);
    } catch (e) {
      return { success: false, error: `schema validation failed: ${errorMessage(e)}`, changedFlags: [] };
    }
    // The validator's JSON, as the core put it in `error` before #348.
    if (!verdict.valid) return { success: false, error: verdict.json, changedFlags: [] };
    return undefined;
  }

  /** A fresh validator-module instance with the schema compiled; compiles the module first if needed. */
  private spawnValidator(): ValidatorExports {
    const base = this.validatorSnapshot();
    return spawn<ValidatorExports>(this.validatorModule!, base);
  }

  /**
   * The validator snapshot: an instance of flagd_validator.wasm that has
   * validated an empty configuration, so the schema is compiled in it. Made
   * on first use (at creation in `strict` mode), compiling the module from
   * its bytes when needed. Errors name flagd_validator.wasm.
   */
  private validatorSnapshot(): MemorySnapshot {
    if (this.validatorBase) return this.validatorBase;
    try {
      let module = this.validatorModule;
      if (!module) {
        if (!this.validatorBytes) throw new Error("no validator module");
        module = new WebAssembly.Module(this.validatorBytes);
      }
      checkValidatorModule(module);
      const wasm = instantiate<ValidatorExports>(module);
      const warmUp = validateConfig(wasm, EMPTY_CONFIG);
      if (!warmUp.valid) throw new Error(`validating an empty configuration failed: ${warmUp.json}`);
      this.validatorModule = module;
      this.validatorBytes = undefined;
      this.validatorBase = takeSnapshot(wasm.memory, 0, 0);
    } catch (e) {
      throw new Error(`flagd_validator.wasm: ${errorMessage(e)}`);
    }
    return this.validatorBase;
  }

  /**
   * After a successful update in `permissive` mode: make `configBytes` the
   * pending validation (replacing any older one) and schedule the validation
   * unless one is scheduled already. The same configuration as the latest
   * posted one (by hash) is skipped and does not supersede it, so a poller
   * re-sending an invalid configuration has it validated and reported once,
   * and a pending validation of those bytes still reports.
   */
  private scheduleValidation(configBytes: Uint8Array): void {
    if (this.validationMode !== "permissive") return;
    const hash = fnv1a64(configBytes);
    if (hash === this.postedHash) return;
    this.postedHash = hash;
    this.updateSeq++;
    this.pendingValidation = { seq: this.updateSeq, configBytes };
    this.validationTimer ??= setTimeout(() => this.runValidation(), 0);
  }

  /**
   * Validate the pending configuration in a throwaway validator-module
   * instance (the module is compiled on the first run) and report its errors, unless a newer update
   * succeeded meanwhile or the evaluator is disposed.
   */
  private runValidation(): void {
    this.validationTimer = undefined;
    const pending = this.pendingValidation;
    this.pendingValidation = undefined;
    if (this.disposed || !pending) return;
    let warnings: ValidationWarnings | undefined;
    try {
      const result = validateConfig(this.spawnValidator(), pending.configBytes);
      if (!result.valid) warnings = { errors: result.errors };
    } catch (e) {
      console.warn(`flagd-evaluator: background schema validation failed: ${errorMessage(e)}`);
      return;
    }
    if (!warnings || this.disposed || pending.seq !== this.updateSeq) return;
    try {
      this.onValidationWarnings(warnings);
    } catch (e) {
      console.warn(`flagd-evaluator: the validation warnings handler threw: ${errorMessage(e)}`);
    }
  }

  /**
   * Resolves once no background validation is scheduled.
   * @internal Test hook.
   */
  async waitForValidation(): Promise<void> {
    while (this.validationTimer !== undefined) {
      await new Promise((resolve) => setTimeout(resolve, 0));
    }
  }

  /**
   * Load only the flags that changed since the current generation, in an
   * instance spawned from its snapshot (#330), and swap the generation; or
   * `undefined`, with nothing changed, when that is not possible: no tokens,
   * the module refuses (it then loads nothing), the instance's memory is over
   * `incrementalLimit`, or anything failed (counted in `incrementalErrors`).
   * The caller then loads the whole configuration. In `strict` mode what it
   * loaded is validated before the swap (#362): an invalid one is returned as
   * the rejection (success false), with nothing changed, and the caller must
   * not load the whole configuration.
   */
  private updateIncremental(configBytes: Uint8Array): UpdateStateResult | undefined {
    if (!this.loaded || this.tokens.byteLength === 0) return undefined;
    let wasm: WasmExports;
    let reduced: Uint8Array | undefined;
    let merged: ReturnType<typeof mergeCacheSnapshot>;
    let changedFlags: string[];
    let snapshot: MemorySnapshot;
    try {
      wasm = spawn(this.module, this.snapshot);
      const result = loadFlags(wasm, configBytes, this.tokens);
      if (!result.success || !result.incremental) return undefined;
      if (wasm.memory.buffer.byteLength > this.incrementalLimit(result.count ?? 0)) return undefined;
      reduced = result.reduced;
      merged = mergeCacheSnapshot(this.cache, this.binaryTable, this.tokens, result);
      changedFlags = diffHashes(this.cache.hashes, merged.cache.hashes);
      snapshot = takeSnapshot(wasm.memory, this.snapshot.contextPtr, this.snapshot.contextSize);
    } catch (e) {
      // Not a refusal: a failure the whole load recovers from, but which
      // would otherwise only show as slower updates.
      this.incrementalErrors++;
      this.lastIncrementalError = errorMessage(e);
      return undefined;
    }
    // Strict, outside the try: a rejection is the update's answer, not a
    // failure to fall back from. The spawned instance is dropped.
    // An incremental load always reports what it loaded; without it, the
    // whole configuration, rather than publish unvalidated flags.
    const rejected = this.validateStrict(reduced ?? configBytes);
    if (rejected) return rejected;
    this.attach(wasm, snapshot);
    this.cache = merged.cache;
    this.binaryTable = merged.binaryTable;
    this.tokens = merged.tokens;
    this.incrementalLoads++;
    return { success: true, error: null, changedFlags };
  }

  /**
   * The most memory an incremental load to `count` flags may leave (0: load
   * whole). WASM memory never shrinks, so a load that removes flags keeps the
   * spawned snapshot's size: below 3/4 of the last whole load's flag count the
   * update loads whole, and otherwise the limit is that load's memory, scaled
   * up above the loader snapshot for flags added since. A generation so
   * holds at most the memory of a whole load of 4/3 of its flags.
   */
  private incrementalLimit(count: number): number {
    if (4 * count < 3 * this.wholeFlags) return 0;
    const base = this.loader?.bytes.byteLength ?? 0;
    if (count <= this.wholeFlags || this.wholeFlags <= 0 || this.wholeBytes <= base) return this.wholeBytes;
    return base + Math.ceil(((this.wholeBytes - base) / this.wholeFlags) * count);
  }

  /**
   * Incremental update counts: updates that loaded only the changed flags, and
   * attempts that failed with an error (each then loaded the whole
   * configuration), with the last error. Refusals (most flags changed, a
   * top-level member changed, …) are not errors.
   */
  incrementalStats(): { loads: number; errors: number; lastError?: string } {
    return { loads: this.incrementalLoads, errors: this.incrementalErrors, lastError: this.lastIncrementalError };
  }

  /**
   * The snapshot every whole load starts from: an instance at setup that has
   * loaded an empty configuration, so the loader's one-time setup is done in
   * it, while no flag is in it. Made on the first update, from the current
   * snapshot, which is the setup one until then.
   */
  private loaderSnapshot(): MemorySnapshot {
    if (this.loader) return this.loader;
    const wasm = spawn(this.module, this.snapshot);
    const warmUp = loadFlags(wasm, EMPTY_CONFIG);
    if (!warmUp.success) throw new Error(`loading an empty configuration failed: ${warmUp.error}`);
    this.loader = takeSnapshot(wasm.memory, this.snapshot.contextPtr, this.snapshot.contextSize);
    return this.loader;
  }

  /**
   * Returns the flag-set metadata of the current configuration without
   * `$`-prefixed keys, as a copy the caller may modify: empty before the first
   * successful updateState(), and replaced only by a successful one.
   */
  getFlagSetMetadata(): Record<string, unknown> {
    this.assertNotDisposed();
    return cloneJson(this.cache.flagSetMetadata) as Record<string, unknown>;
  }

  /** Evaluate a flag against the provided context. */
  evaluateFlag(
    flagKey: string,
    context?: Record<string, unknown>,
  ): EvaluationResult {
    this.assertNotDisposed();
    if (typeof flagKey !== "string") throw new TypeError("FlagEvaluator: flagKey must be a string");
    // Fast path: pre-evaluated cache hit (static/disabled flags). The cached
    // result is shared: hand out a copy, like the other paths' fresh results.
    const cached = this.cache.preEvaluated.get(flagKey);
    if (cached) return copyResult(cached);

    // Every flag of the configuration has an index; unknown flags are
    // answered here, without WASM.
    const flagIndex = this.cache.flagIndices.get(flagKey);
    if (flagIndex === undefined) return this.flagNotFound(flagKey);

    // The context, filtered to the flag's required keys when they are known,
    // else in full; the core adds `$flagd`. Both
    // serializers handle an empty or undefined context.
    // A context that cannot be serialized (a cycle, a BigInt) or is over the
    // size limit is an INVALID_CONTEXT result, not an exception.
    const requiredKeys = this.cache.requiredContextKeys.get(flagKey);
    let contextJson: string;
    try {
      contextJson = requiredKeys
        ? serializeFilteredContext(context, requiredKeys)
        : serializeContext(context);
    } catch (e) {
      return invalidContext(`Context cannot be serialized: ${errorMessage(e)}`);
    }
    // JSON.stringify returns undefined for a context whose toJSON() does.
    if (typeof contextJson !== "string") return invalidContext("Context cannot be serialized");
    return this.evaluateBinary(flagIndex, contextJson);
  }

  /**
   * Evaluate every flag of the current configuration against one context and
   * return the results by flag key. Each result is the one `evaluateFlag`
   * gives for that flag and context: disabled flags included (reason
   * DISABLED), errors as ERROR results. The object is empty before the first
   * configuration. All results come from the same configuration.
   *
   * Static and disabled flags are answered on the host. The others are
   * evaluated in one call into the module: the context is serialized, written
   * and parsed once, in full rather than filtered per flag. When the full
   * context cannot be serialized, is over the size limit, or the module
   * rejects it (for example a value nested too deep under a key no rule
   * reads), each flag is evaluated on its own with its filtered context, so
   * the results always equal `evaluateFlag`'s. The results are the caller's
   * to modify.
   */
  evaluateAll(context?: Record<string, unknown>): Record<string, EvaluationResult> {
    this.assertNotDisposed();
    const results: Record<string, EvaluationResult> = {};
    if (!this.loaded) return results;
    const cache = this.cache;
    const list = (cache.batch ??= buildSnapshotBatch(cache));
    for (const key of list.static) setResult(results, key, copyResult(cache.preEvaluated.get(key)!));
    if (list.keys.length === 0) return results;
    const evaluated = this.evaluateBatch(list, context);
    for (let i = 0; i < list.keys.length; i++) setResult(results, list.keys[i], evaluated[i]);
    return results;
  }

  /** Evaluate a boolean flag: the flag's value, or `defaultValue` with the reason and error code. */
  evaluateBoolean(flagKey: string, context: Record<string, unknown> | undefined, defaultValue: boolean): EvaluationResult<boolean> {
    return this.typed(flagKey, context, defaultValue, "boolean", (v): v is boolean => typeof v === "boolean");
  }

  /** Evaluate a string flag. */
  evaluateString(flagKey: string, context: Record<string, unknown> | undefined, defaultValue: string): EvaluationResult<string> {
    return this.typed(flagKey, context, defaultValue, "string", (v): v is string => typeof v === "string");
  }

  /** Evaluate a number flag (integer or float: JavaScript has one number type). */
  evaluateNumber(flagKey: string, context: Record<string, unknown> | undefined, defaultValue: number): EvaluationResult<number> {
    return this.typed(flagKey, context, defaultValue, "number", (v): v is number => typeof v === "number" && Number.isFinite(v));
  }

  /** Evaluate an object flag: a JSON object (not an array), as a copy. */
  evaluateObject<T extends Record<string, unknown> = Record<string, unknown>>(flagKey: string, context: Record<string, unknown> | undefined, defaultValue: T): EvaluationResult<T> {
    return this.typed(flagKey, context, defaultValue, "object", (v): v is T => v !== null && typeof v === "object" && !Array.isArray(v));
  }

  /**
   * The typed details of a flag: a result that carries an error code, or has no
   * value, returns the caller's default; a value of another type is a
   * TYPE_MISMATCH with the flag's metadata.
   */
  private typed<T>(
    flagKey: string,
    context: Record<string, unknown> | undefined,
    defaultValue: T,
    type: string,
    accepts: (value: unknown) => value is T,
  ): EvaluationResult<T> {
    const r = this.evaluateFlag(flagKey, context);
    if (r.errorCode !== undefined) return { ...r, value: defaultValue };
    if (r.value === null || r.value === undefined) {
      const { variant: _v, ...rest } = r;
      return { ...rest, value: defaultValue, reason: r.reason === "DISABLED" ? "DISABLED" : "DEFAULT" };
    }
    if (accepts(r.value)) return { ...r, value: r.value };
    const { variant: _variant, ...rest } = r;
    return {
      ...rest,
      value: defaultValue,
      reason: "ERROR",
      errorCode: "TYPE_MISMATCH",
      errorMessage: `Flag value has incorrect type. Expected ${type}, got ${jsonType(r.value)}`,
    };
  }

  /**
   * The core's result for a flag the configuration doesn't have: ERROR with
   * error code FLAG_NOT_FOUND and the flag-set metadata (without `$` keys), or, before the first
   * configuration, its error for an evaluation without state.
   */
  private flagNotFound(flagKey: string): EvaluationResult {
    if (!this.loaded) {
      return {
        value: null,
        reason: "ERROR",
        errorCode: "FLAG_NOT_FOUND",
        errorMessage: "Flag state not initialized. Load a flag configuration first.",
      };
    }
    const result: EvaluationResult = {
      value: null,
      reason: "ERROR",
      errorCode: "FLAG_NOT_FOUND",
      errorMessage: `Flag '${flagKey}' not found in configuration`,
    };
    const md = this.cache.notFoundMetadata;
    if (md !== undefined) result.flagMetadata = copyMetadata(md);
    return result;
  }

  /** The batch's flags one by one, each with its filtered context, as evaluateFlag does. */
  private evaluateEach(list: SnapshotBatch, context: Record<string, unknown> | undefined): EvaluationResult[] {
    return list.keys.map((key) => this.evaluateFlag(key, context));
  }

  /**
   * Evaluate the batch's flags with one call into the module, the context
   * sent once in full. Falls back to evaluateEach when the full context can't
   * be sent or the module rejects it. A trap fails every flag with a GENERAL
   * error and replaces the instance, as for a single evaluation.
   */
  private evaluateBatch(list: SnapshotBatch, context: Record<string, unknown> | undefined): EvaluationResult[] {
    const n = list.keys.length;
    let contextJson: string;
    try {
      contextJson = serializeContext(context);
    } catch {
      return this.evaluateEach(list, context);
    }
    // JSON.stringify returns undefined for a context whose toJSON() does.
    if (typeof contextJson !== "string") return this.evaluateEach(list, context);

    const wasm = this.wasm;
    let results: EvaluationResult[];
    try {
      const contextLen = contextJson ? this.writeContext(contextJson) : 0;
      if (contextLen < 0) return this.evaluateEach(list, context);
      const contextPtr = contextLen ? this.contextBuf.ptr : 0;
      const idsPtr = this.writeBatchIds(list.ids);
      const [ptr, len] = unpackPtrLen(
        wasm.evaluate_by_index_batch_bin(idsPtr, list.ids.byteLength, contextPtr, contextLen, this.timestamp()),
      );
      // A view of the module's buffer: decode it before the next call.
      if (len < 4 + 4 * n) throw new Error(`batch output of ${len} bytes is unreadable`);
      const view = new DataView(wasm.memory.buffer, ptr, len);
      if (view.getUint32(0, true) !== 0) {
        // The module could not parse the full context; the flags' filtered
        // contexts may be fine.
        return this.evaluateEach(list, context);
      }
      let pos = 4 + 4 * n;
      const bytes = new Uint8Array(wasm.memory.buffer, ptr, len);
      const readMessage = (): string => {
        if (len - pos < 4) throw new Error("batch output is truncated");
        const size = view.getUint32(pos, true);
        if (len - pos - 4 < size) throw new Error("batch output is truncated");
        const text = readUtf8(bytes.subarray(pos + 4, pos + 4 + size));
        pos += 4 + size;
        return text;
      };
      results = new Array<EvaluationResult>(n);
      for (let i = 0; i < n; i++) {
        results[i] = this.decodeWith(list.indices[i], view.getInt32(4 + 4 * i, true), readMessage);
      }
    } catch (e) {
      this.respawn();
      const message = `Evaluation trapped: ${errorMessage(e)}`;
      return list.keys.map(() => ({ value: null, reason: "ERROR", errorCode: "GENERAL", errorMessage: message }));
    }
    if (wasm.memory.buffer.byteLength > this.recycleAbove) this.respawn();
    return results;
  }

  /**
   * Write a batch's ids into the instance's batch buffer, allocating or
   * growing it first when too small (geometric growth), and return its pointer.
   */
  private writeBatchIds(ids: Uint8Array): number {
    if (ids.byteLength > this.batchCap) {
      const size = Math.max(ids.byteLength, 2 * this.batchCap, 1024);
      if (this.batchCap > 0) {
        this.wasm.dealloc(this.batchPtr, this.batchCap);
        this.batchPtr = 0;
        this.batchCap = 0;
      }
      const ptr = this.wasm.alloc(size);
      if (ptr === 0) throw new Error(`failed to allocate ${size} bytes for the batch`);
      this.batchPtr = ptr;
      this.batchCap = size;
    }
    new Uint8Array(this.wasm.memory.buffer, this.batchPtr, ids.byteLength).set(ids);
    return this.batchPtr;
  }

  /**
   * Evaluate by index with the binary result: one WASM call, no result
   * memory. A code that doesn't fit the table (fetched with the same state,
   * so not expected) is a GENERAL error.
   *
   * A trap returns a GENERAL error and replaces the instance; an instance
   * whose memory grew past the recycle limit is replaced after the call.
   */
  private evaluateBinary(
    flagIndex: number,
    contextJson: string,
  ): EvaluationResult {
    const wasm = this.wasm;
    let result: EvaluationResult;
    try {
      // A context that doesn't fit is an INVALID_CONTEXT result, before the evaluation.
      const contextLen = contextJson ? this.writeContext(contextJson) : 0;
      if (contextLen < 0) {
        return invalidContext(`Context exceeds maximum size of ${MAX_CONTEXT_SIZE} bytes`);
      }
      const contextPtr = contextLen ? this.contextBuf.ptr : 0;
      const code = wasm.evaluate_by_index_bin(
        flagIndex,
        contextPtr,
        contextLen,
        this.timestamp(),
      );
      result = this.decode(flagIndex, code);
    } catch (e) {
      this.respawn();
      return {
        value: null,
        reason: "ERROR",
        errorCode: "GENERAL",
        errorMessage: `Evaluation trapped: ${errorMessage(e)}`,
      };
    }
    if (wasm.memory.buffer.byteLength > this.recycleAbove) this.respawn();
    return result;
  }

  /**
   * Encode `json` into the context buffer and return its byte length, or -1
   * if it exceeds MAX_CONTEXT_SIZE. A context larger than the buffer grows it
   * (doubling, at most MAX_CONTEXT_SIZE); the instance keeps the larger
   * buffer, as its memory would not shrink after a temporary one either.
   */
  private writeContext(json: string): number {
    // UTF-8 takes at least one byte per UTF-16 unit: a longer string never fits.
    if (json.length > MAX_CONTEXT_SIZE) return -1;
    let written = this.contextBuf.tryWrite(json);
    while (written < 0 && this.contextBuf.capacity < MAX_CONTEXT_SIZE) {
      const old = this.contextBuf;
      const size = Math.min(Math.max(json.length, 2 * old.capacity), MAX_CONTEXT_SIZE);
      // alloc may grow the memory: the new WasmBuffer views it afresh.
      const ptr = this.wasm.alloc(size);
      if (ptr === 0) throw new Error(`failed to grow the context buffer to ${size} bytes`);
      this.wasm.dealloc(old.ptr, old.capacity);
      this.contextBuf = new WasmBuffer(this.wasm.memory, ptr, size);
      written = this.contextBuf.tryWrite(json);
    }
    return written;
  }

  /** The current Unix time in seconds, as the export's i64 argument. */
  private timestamp(): bigint {
    const second = Math.floor(Date.now() / 1000);
    if (second !== this.second) {
      this.second = second;
      this.secondBig = BigInt(second);
    }
    return this.secondBig;
  }

  /** The result of a binary code for the flag at `flagIndex`. */
  private decode(flagIndex: number, code: number): EvaluationResult {
    return this.decodeWith(flagIndex, code, this.readBinaryMessage);
  }

  /** The result of a binary code, its message (if any) read by `readMessage`. */
  private decodeWith(flagIndex: number, code: number, readMessage: () => string): EvaluationResult {
    const flag = this.binaryTable[flagIndex];
    const result =
      flag && decodeBinaryResult(code, flag, readMessage);
    return (
      result ?? {
        value: null,
        reason: "ERROR",
        errorCode: "GENERAL",
        errorMessage: `Binary result 0x${(code >>> 0).toString(16)} does not fit the variant table`,
      }
    );
  }

  private assertNotDisposed(): void {
    if (this.disposed) throw new Error("FlagEvaluator: evaluator is disposed");
  }

  /**
   * Release pre-allocated WASM buffers and drop a pending background
   * validation (no warnings are reported afterwards). Idempotent: a second
   * call does nothing. Every other method throws afterwards.
   */
  dispose(): void {
    if (this.disposed) return;
    this.disposed = true;
    if (this.validationTimer !== undefined) clearTimeout(this.validationTimer);
    this.validationTimer = undefined;
    this.pendingValidation = undefined;
    this.wasm.dealloc(this.contextBuf.ptr, this.contextBuf.capacity);
    if (this.batchCap > 0) this.wasm.dealloc(this.batchPtr, this.batchCap);
    this.batchPtr = 0;
    this.batchCap = 0;
  }
}

const utf8 = new TextDecoder();
function readUtf8(bytes: Uint8Array): string {
  return utf8.decode(bytes);
}

/** Set `results[key]`, also for a key such as `__proto__` (own property, no setter). */
function setResult(results: Record<string, EvaluationResult>, key: string, result: EvaluationResult): void {
  if (key === "__proto__") {
    Object.defineProperty(results, key, { value: result, writable: true, enumerable: true, configurable: true });
  } else {
    results[key] = result;
  }
}

/** Lay out a snapshot's flags for evaluateAll: the host-answered ones, then the others in index order. */
function buildSnapshotBatch(cache: CacheSnapshot): SnapshotBatch {
  const staticKeys = [...cache.preEvaluated.keys()].sort();
  const entries: [string, number][] = [];
  for (const [key, index] of cache.flagIndices) {
    if (!cache.preEvaluated.has(key)) entries.push([key, index]);
  }
  entries.sort((a, b) => a[1] - b[1]);
  const ids = new Uint8Array(4 * entries.length);
  const view = new DataView(ids.buffer);
  entries.forEach(([, index], i) => view.setUint32(4 * i, index, true));
  return { static: staticKeys, keys: entries.map((e) => e[0]), indices: entries.map((e) => e[1]), ids };
}

/**
 * Call `load_flags_since` on an instance with a configuration and the reuse
 * token records of the flags it holds (none: a whole load); the parsed response.
 */
function loadFlags(wasm: WasmExports, configBytes: Uint8Array, known?: Uint8Array): LoadFlagsResponse {
  const configPtr = wasm.alloc(configBytes.byteLength);
  if (configPtr === 0) {
    throw new Error("Failed to allocate WASM memory for config");
  }
  new Uint8Array(wasm.memory.buffer).set(configBytes, configPtr);
  let knownPtr = 0;
  const knownLen = known?.byteLength ?? 0;
  if (known && knownLen > 0) {
    knownPtr = wasm.alloc(knownLen);
    if (knownPtr === 0) throw new Error("Failed to allocate WASM memory for reuse tokens");
    new Uint8Array(wasm.memory.buffer).set(known, knownPtr);
  }
  const packed = wasm.load_flags_since(configPtr, configBytes.byteLength, knownPtr, knownLen);
  const [resultPtr, resultLen] = unpackPtrLen(packed);
  // Read the result before freeing it.
  const resultJson = readString(wasm.memory, resultPtr, resultLen);
  wasm.dealloc(resultPtr, resultLen);
  if (knownPtr !== 0) wasm.dealloc(knownPtr, knownLen);
  wasm.dealloc(configPtr, configBytes.byteLength);
  const result = JSON.parse(resultJson) as LoadFlagsResponse;
  if (result.success) {
    // The tokens come apart from the response; taken (and freed in the
    // instance) before the instance is snapshotted.
    const [ptr, len] = unpackPtrLen(wasm.take_load_tokens());
    if (len > 0) {
      result.records = new Uint8Array(wasm.memory.buffer, ptr, len).slice();
      wasm.dealloc(ptr, len);
    }
    // What an incremental load loaded (#362), taken in every mode so no
    // snapshot holds it; only strict validates it.
    const reduced = wasm.take_load_reduced();
    if (reduced !== 0n) {
      const [rPtr, rLen] = unpackPtrLen(reduced);
      result.reduced = new Uint8Array(wasm.memory.buffer, rPtr, rLen).slice();
      wasm.dealloc(rPtr, rLen);
    }
  }
  return result;
}

const EMPTY_CONFIG = new TextEncoder().encode('{"flags":{}}');

/**
 * Validate a configuration on a validator-module instance with
 * `validate_flags`. The result's JSON as the module returned it, and its
 * parsed verdict.
 */
function validateConfig(
  wasm: ValidatorExports,
  configBytes: Uint8Array,
): { json: string; valid: boolean; errors: ValidationError[] } {
  const configPtr = wasm.alloc(configBytes.byteLength);
  if (configPtr === 0) throw new Error("Failed to allocate WASM memory for config");
  new Uint8Array(wasm.memory.buffer).set(configBytes, configPtr);
  const packed = wasm.validate_flags(configPtr, configBytes.byteLength);
  const [resultPtr, resultLen] = unpackPtrLen(packed);
  const json = readString(wasm.memory, resultPtr, resultLen);
  wasm.dealloc(resultPtr, resultLen);
  wasm.dealloc(configPtr, configBytes.byteLength);
  const parsed = JSON.parse(json) as { valid: boolean; errors?: ValidationError[] };
  return { json, valid: parsed.valid === true, errors: parsed.errors ?? [] };
}

/** Asks an instance whether load_flags_since with `known` would load rather than refuse at once (#330). */
function loadPossible(wasm: WasmExports, configBytes: Uint8Array, known: Uint8Array): boolean {
  const configPtr = wasm.alloc(configBytes.byteLength);
  const knownPtr = wasm.alloc(known.byteLength);
  try {
    if (configPtr === 0 || knownPtr === 0) return false;
    const mem = new Uint8Array(wasm.memory.buffer);
    mem.set(configBytes, configPtr);
    mem.set(known, knownPtr);
    return wasm.load_flags_since_possible(configPtr, configBytes.byteLength, knownPtr, known.byteLength) === 1;
  } finally {
    if (knownPtr !== 0) wasm.dealloc(knownPtr, known.byteLength);
    if (configPtr !== 0) wasm.dealloc(configPtr, configBytes.byteLength);
  }
}

/** Bytes of a reuse token record. */
const TOKEN_RECORD = 24;

/** The token records of a response's `count` flags; empty when they are absent or do not match. */
function recordsOf(result: LoadFlagsResponse, count: number): Uint8Array {
  const records = result.records;
  if (!records || count === 0 || records.byteLength !== TOKEN_RECORD * count) return new Uint8Array(0);
  return records;
}

/**
 * The caches after an incremental load_flags_since response (#330): the
 * current flags not at the `stale` indices, in their order, and the loaded
 * flags at their `at` indices. Throws on an inconsistent response.
 */
function mergeCacheSnapshot(
  cur: CacheSnapshot,
  curTable: BinaryFlag[],
  curTokens: Uint8Array,
  result: LoadFlagsResponse,
): { cache: CacheSnapshot; binaryTable: BinaryFlag[]; tokens: Uint8Array } {
  const flags = result.flags ?? [];
  const stale = result.stale ?? [];
  const at = result.at ?? [];
  const n = curTable.length;
  const count = result.count ?? -1;
  const tokens = result.records ?? new Uint8Array(0);
  if (at.length !== flags.length || count !== n - stale.length + flags.length || tokens.byteLength !== TOKEN_RECORD * flags.length) {
    throw new Error("inconsistent incremental load_flags_since response");
  }
  const keys: string[] = new Array(n);
  for (const [key, index] of cur.flagIndices) keys[index] = key;
  const preEvaluated = new Map(cur.preEvaluated);
  const requiredContextKeys = new Map(cur.requiredContextKeys);
  const hashes = new Map(cur.hashes);
  const isStale = new Array<boolean>(n).fill(false);
  for (const i of stale) {
    if (i >= n || isStale[i]) throw new Error(`stale index ${i} of ${n}`);
    isStale[i] = true;
    preEvaluated.delete(keys[i]);
    requiredContextKeys.delete(keys[i]);
    hashes.delete(keys[i]);
  }
  const loaded = buildCacheSnapshot(result);
  const binaryTable: BinaryFlag[] = new Array(count);
  const mergedTokens = new Uint8Array(TOKEN_RECORD * count);
  const flagIndices = new Map<string, number>();
  flags.forEach((flag, j) => {
    const i = at[j];
    if (i >= count || binaryTable[i] !== undefined) throw new Error(`index ${i} of ${count}`);
    binaryTable[i] = loaded.binaryTable[j];
    mergedTokens.set(tokens.subarray(j * TOKEN_RECORD, (j + 1) * TOKEN_RECORD), i * TOKEN_RECORD);
    flagIndices.set(flag.key, i);
    hashes.set(flag.key, flag.hash);
    const pre = loaded.cache.preEvaluated.get(flag.key);
    if (pre) preEvaluated.set(flag.key, pre);
    const required = loaded.cache.requiredContextKeys.get(flag.key);
    if (required) requiredContextKeys.set(flag.key, required);
  });
  let slot = 0;
  for (let i = 0; i < n; i++) {
    if (isStale[i]) continue;
    while (slot < count && binaryTable[slot] !== undefined) slot++;
    if (slot === count) throw new Error("more kept flags than indices");
    binaryTable[slot] = curTable[i];
    mergedTokens.set(curTokens.subarray(i * TOKEN_RECORD, (i + 1) * TOKEN_RECORD), slot * TOKEN_RECORD);
    flagIndices.set(keys[i], slot);
    slot++;
  }
  if (flagIndices.size !== count || hashes.size !== count) {
    throw new Error("inconsistent incremental load_flags_since response");
  }
  return {
    cache: {
      preEvaluated,
      requiredContextKeys,
      flagIndices,
      hashes,
      // A load is incremental only when the top-level members are unchanged.
      flagSetMetadata: cur.flagSetMetadata,
      notFoundMetadata: cur.notFoundMetadata,
    },
    binaryTable,
    tokens: mergedTokens,
  };
}

/**
 * The flags added, removed, or with a different definition hash from `old` to
 * `hashes`, sorted by Unicode code point (the byte order of their UTF-8 keys,
 * as every wrapper sorts them); every flag when there is no old configuration.
 */
function diffHashes(old: Map<string, string> | undefined, hashes: Map<string, string>): string[] {
  const changed: string[] = [];
  for (const [key, hash] of hashes) {
    if (old?.get(key) !== hash) changed.push(key);
  }
  if (old) {
    for (const key of old.keys()) {
      if (!hashes.has(key)) changed.push(key);
    }
  }
  return changed.sort(compareCodePoints);
}

/**
 * Order strings by Unicode code point, which is the byte order of their UTF-8
 * encoding. The default sort orders by UTF-16 code unit, which differs for keys
 * that mix characters U+E000 to U+FFFF with characters above U+FFFF.
 */
export function compareCodePoints(a: string, b: string): number {
  let i = 0;
  let j = 0;
  while (i < a.length && j < b.length) {
    const ca = a.codePointAt(i)!;
    const cb = b.codePointAt(j)!;
    if (ca !== cb) return ca - cb;
    i += ca > 0xffff ? 2 : 1;
    j += cb > 0xffff ? 2 : 1;
  }
  return (a.length - i) - (b.length - j);
}

function invalidContext(message: string): EvaluationResult {
  return { value: null, reason: "ERROR", errorCode: "INVALID_CONTEXT", errorMessage: message };
}

function jsonType(v: unknown): string {
  return Array.isArray(v) ? "array" : v === null ? "null" : typeof v;
}

function errorMessage(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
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
 * Build a CacheSnapshot and the variant table from a successful load_flags
 * response: a flag's index is its position in `flags`.
 */
function buildCacheSnapshot(result: LoadFlagsResponse): { cache: CacheSnapshot; binaryTable: BinaryFlag[] } {
  const flags = result.flags ?? [];
  const preEvaluated = new Map<string, EvaluationResult>();
  const requiredContextKeys = new Map<string, Set<string>>();
  const flagIndices = new Map<string, number>();
  const hashes = new Map<string, string>();
  // The plan of each entry that lists its keys, by position: an entry with
  // `requiredContextKeysOf` shares it (one plan per distinct list).
  const plans = new Map<number, ContextPlan>();
  flags.forEach((flag, index) => {
    if (hashes.has(flag.key)) throw new Error(`load_flags returned flag ${flag.key} twice`);
    hashes.set(flag.key, flag.hash);
    flagIndices.set(flag.key, index);
    // The entries come from a fresh JSON.parse and are not shared with
    // anything else, so they are kept as they are (no copy).
    if (flag.preEvaluated) {
      // Cached results report the same reasons as evaluations.
      const pre = flag.preEvaluated;
      pre.reason = publicReason(pre.reason);
      preEvaluated.set(flag.key, pre);
    }
    if (flag.requiredContextKeys) {
      const plan = new ContextPlan(flag.requiredContextKeys);
      plans.set(index, plan);
      requiredContextKeys.set(flag.key, plan);
    } else if (flag.requiredContextKeysOf !== undefined) {
      const plan = plans.get(flag.requiredContextKeysOf);
      if (!plan || flag.requiredContextKeysOf >= index) {
        throw new Error(`load_flags: flag ${flag.key} refers to the keys of entry ${flag.requiredContextKeysOf}`);
      }
      requiredContextKeys.set(flag.key, plan);
    }
  });
  const binaryTable = buildBinaryTable(flags);

  // The flag-set metadata without `$` keys; FLAG_NOT_FOUND carries it too
  // (absent when empty).
  const visible = Object.entries(result.flagSetMetadata ?? {}).filter(([key]) => !key.startsWith("$"));
  const flagSetMetadata = Object.fromEntries(visible);
  const notFoundMetadata = visible.length > 0 ? flagSetMetadata : undefined;
  return {
    cache: { preEvaluated, requiredContextKeys, flagIndices, hashes, flagSetMetadata, notFoundMetadata },
    binaryTable,
  };
}

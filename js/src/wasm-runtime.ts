/** WASM exports from the flagd-evaluator module. */
export interface WasmExports {
  memory: WebAssembly.Memory;
  alloc: (len: number) => number;
  dealloc: (ptr: number, len: number) => void;
  /**
   * Loads a configuration: a packed ptr/len to the per-flag entries (see
   * LoadFlagsResponse). With the reuse token records of the flags the
   * instance holds (`knownLen` > 0), only the changed flags (#330).
   */
  load_flags_since: (configPtr: number, configLen: number, knownPtr: number, knownLen: number) => bigint;
  /**
   * The reuse token records of the last successful load_flags_since (24 bytes
   * per flag of its response), packed ptr/len the host frees; 0 when none.
   */
  take_load_tokens: () => bigint;
  /**
   * What the last successful incremental load_flags_since loaded (#362): the
   * changed and new flags and every non-flag top-level member, as JSON, packed
   * ptr/len the host frees; 0 after a whole load, a rejection or a refusal.
   * Strict validates it in place of the whole configuration.
   */
  take_load_reduced: () => bigint;
  /**
   * Whether load_flags_since with these records, in an instance holding their
   * flags, would load rather than refuse at once: 1 or 0. Any instance answers.
   */
  load_flags_since_possible: (configPtr: number, configLen: number, knownPtr: number, knownLen: number) => number;
  /** Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md). */
  evaluate_by_index_bin: (
    flagIndex: number,
    contextPtr: number,
    contextLen: number,
    /** Unix seconds: the core sets `$flagd.timestamp` to it. */
    timestamp: bigint,
  ) => number;
  /**
   * Batch form of evaluate_by_index_bin: little-endian u32 indices in, a
   * module-owned output (status word, codes, messages) out, packed ptr/len.
   */
  evaluate_by_index_batch_bin: (
    idsPtr: number,
    idsLen: number,
    contextPtr: number,
    contextLen: number,
    timestamp: bigint,
  ) => bigint;
  binary_result_message: () => bigint;
}

/** WASM exports from the flagd-validator module (flagd_validator.wasm, #348). */
export interface ValidatorExports {
  memory: WebAssembly.Memory;
  alloc: (len: number) => number;
  dealloc: (ptr: number, len: number) => void;
  /**
   * Validates a configuration against the flagd schema: packed ptr/len to
   * `{"valid":bool,"errors":[{"path","message"}]}`, which the host frees.
   */
  validate_flags: (configPtr: number, configLen: number) => bigint;
}

const encoder = new TextEncoder();
const decoder = new TextDecoder();

/** Unpack a packed u64 into (ptr, len). Upper 32 = ptr, lower 32 = len. */
export function unpackPtrLen(packed: bigint): [number, number] {
  const ptr = Number(packed >> 32n);
  const len = Number(packed & 0xffffffffn);
  return [ptr, len];
}

/**
 * Decode a UTF-8 string straight out of WASM memory.
 *
 * The view is not copied: `TextDecoder.decode` is synchronous and returns an
 * independent JS string, so callers only need to read the result before they
 * `dealloc` the region or make another WASM call.
 */
export function readString(
  memory: WebAssembly.Memory,
  ptr: number,
  len: number,
): string {
  return decoder.decode(new Uint8Array(memory.buffer, ptr, len));
}

/**
 * A fixed-size, pre-allocated region of WASM memory that strings are encoded
 * into in place with `TextEncoder.encodeInto`, avoiding an intermediate
 * `Uint8Array` per call.
 *
 * The view over the region is cached and rebuilt whenever `memory.buffer`
 * changes: growing WASM memory replaces (and detaches) the old ArrayBuffer.
 */
export class WasmBuffer {
  readonly ptr: number;
  readonly capacity: number;
  private readonly memory: WebAssembly.Memory;
  private buffer: ArrayBufferLike | null = null;
  private view: Uint8Array = new Uint8Array(0);

  constructor(
    memory: WebAssembly.Memory,
    ptr: number,
    capacity: number,
  ) {
    this.memory = memory;
    this.ptr = ptr;
    this.capacity = capacity;
  }

  /**
   * Encode `text` as UTF-8 at the start of the region and return the byte
   * length, or -1 if the encoded text does not fit (the region then holds a
   * truncated prefix).
   */
  tryWrite(text: string): number {
    const buffer = this.memory.buffer;
    if (buffer !== this.buffer) {
      this.buffer = buffer;
      this.view = new Uint8Array(buffer, this.ptr, this.capacity);
    }
    const { read, written } = encoder.encodeInto(text, this.view);
    return read === text.length ? written : -1;
  }
}

/**
 * Instantiate the compiled module: a fresh instance at the module's initial memory.
 *
 * The module imports nothing, so the import object is empty: a module that did
 * import something would fail to instantiate.
 */
export function instantiate<T = WasmExports>(module: WebAssembly.Module): T {
  return new WebAssembly.Instance(module, {}).exports as unknown as T;
}

/** WASM page size in bytes. */
const WASM_PAGE = 65536;

/**
 * An idle instance's linear memory: all its bytes, which fill whole pages.
 *
 * The module's only mutable global is `__stack_pointer`, which is back at its
 * initial value whenever no call is running, and it imports nothing, so the
 * memory is the instance's whole state. Copying it into a fresh instance of the
 * same module gives an instance in the same state, without parsing or
 * validating the configuration again.
 */
export interface MemorySnapshot {
  readonly bytes: Uint8Array;
  /**
   * The snapshot source's context buffer, allocated in `bytes`: where an
   * instance spawned from the snapshot starts with its buffer.
   */
  readonly contextPtr: number;
  readonly contextSize: number;
}

/**
 * A copy of the memory of an idle instance (no call running), with that
 * instance's context buffer.
 */
export function takeSnapshot(
  memory: WebAssembly.Memory,
  contextPtr: number,
  contextSize: number,
): MemorySnapshot {
  return { bytes: new Uint8Array(memory.buffer.slice(0)), contextPtr, contextSize };
}

/**
 * Spawn an instance at a snapshot: instantiate the module, grow its memory to
 * the snapshot's page count and write the snapshot's bytes into it.
 */
export function spawn<T extends { memory: WebAssembly.Memory } = WasmExports>(
  module: WebAssembly.Module,
  snapshot: MemorySnapshot,
): T {
  const wasm = instantiate<T>(module);
  const pages = snapshot.bytes.byteLength / WASM_PAGE;
  const current = wasm.memory.buffer.byteLength / WASM_PAGE;
  if (pages > current) wasm.memory.grow(pages - current);
  new Uint8Array(wasm.memory.buffer).set(snapshot.bytes);
  return wasm;
}

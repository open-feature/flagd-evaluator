import { readFileSync } from "node:fs";
import { webcrypto } from "node:crypto";

/** WASM exports from the flagd-evaluator module. */
export interface WasmExports {
  memory: WebAssembly.Memory;
  alloc: (len: number) => number;
  dealloc: (ptr: number, len: number) => void;
  update_state: (configPtr: number, configLen: number) => bigint;
  /** Status: 0 when the mode is set, 1 when the mode is invalid. */
  set_validation_mode: (mode: number) => number;
  /** Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md). */
  evaluate_by_index_bin: (
    flagIndex: number,
    contextPtr: number,
    contextLen: number,
    /** Unix seconds: the core sets `$flagd.timestamp` to it. */
    timestamp: bigint,
  ) => number;
  variant_table: () => bigint;
  binary_result_message: () => bigint;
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
  private readonly label: string;
  private buffer: ArrayBufferLike | null = null;
  private view: Uint8Array = new Uint8Array(0);

  constructor(
    memory: WebAssembly.Memory,
    ptr: number,
    capacity: number,
    label: string,
  ) {
    this.memory = memory;
    this.ptr = ptr;
    this.capacity = capacity;
    this.label = label;
  }

  /**
   * Encode `text` as UTF-8 at the start of the region and return the byte
   * length. Throws if the encoded text does not fit; never truncates.
   */
  write(text: string): number {
    const buffer = this.memory.buffer;
    if (buffer !== this.buffer) {
      this.buffer = buffer;
      this.view = new Uint8Array(buffer, this.ptr, this.capacity);
    }
    const { read, written } = encoder.encodeInto(text, this.view);
    if (read !== text.length) {
      throw new Error(
        `${this.label} exceeds maximum size of ${this.capacity} bytes`,
      );
    }
    return written;
  }
}

/** Build the import object for WASM instantiation using prefix-based matching. */
function buildImports(
  moduleImports: WebAssembly.ModuleImportDescriptor[],
  memoryRef: { memory: WebAssembly.Memory | null },
): WebAssembly.Imports {
  const imports: WebAssembly.Imports = {};

  // Collect required modules and function names
  const required = new Map<string, Set<string>>();
  for (const imp of moduleImports) {
    if (imp.kind !== "function") continue;
    if (!required.has(imp.module)) required.set(imp.module, new Set());
    required.get(imp.module)!.add(imp.name);
  }

  // Host functions by module and prefix
  const hostFunctions: Record<
    string,
    Record<string, (...args: number[]) => number | bigint | void>
  > = {
    __wbindgen_placeholder__: {
      __wbg_getRandomValues_: (
        _self: number,
        bufferPtr: number,
      ) => {
        const randomBytes = new Uint8Array(32);
        (webcrypto as unknown as Crypto).getRandomValues(randomBytes);
        new Uint8Array(memoryRef.memory!.buffer).set(randomBytes, bufferPtr);
      },
      __wbg_new_0_: () => 0,
      __wbg_getTime_: () => Date.now(),
      __wbg___wbindgen_throw: (ptr: number, len: number) => {
        const msg = readString(memoryRef.memory!, ptr, len);
        throw new Error(`WASM threw: ${msg}`);
      },
      __wbindgen_object_drop_ref: () => {},
      __wbindgen_describe: () => {},
    },
    __wbindgen_externref_xform__: {
      __wbindgen_externref_table_grow: () => 128,
      __wbindgen_externref_table_set_null: () => {},
    },
  };

  // Match imports by prefix
  for (const [moduleName, funcNames] of required) {
    const moduleImportObj: Record<
      string,
      (...args: number[]) => number | bigint | void
    > = {};
    const handlers = hostFunctions[moduleName];

    if (!handlers) {
      // Unknown module — provide no-op stubs
      for (const name of funcNames) {
        moduleImportObj[name] = () => {};
      }
      imports[moduleName] = moduleImportObj;
      continue;
    }

    for (const name of funcNames) {
      // Exact match first, then prefix match
      if (handlers[name]) {
        moduleImportObj[name] = handlers[name];
      } else {
        const prefix = Object.keys(handlers).find((p) => name.startsWith(p));
        if (prefix) {
          moduleImportObj[name] = handlers[prefix];
        } else {
          moduleImportObj[name] = () => {};
        }
      }
    }
    imports[moduleName] = moduleImportObj;
  }

  return imports;
}

/** Compile the WASM module once; every instance is instantiated from it. */
/** Set the validation mode (0 strict, 1 permissive); throws if the module rejects it. */
export function setValidationMode(wasm: WasmExports, mode: number): void {
  const status = wasm.set_validation_mode(mode);
  if (status !== 0) {
    throw new Error(`Failed to set validation mode ${mode}: invalid mode (status ${status})`);
  }
}

export async function compileWasm(wasmPath: string): Promise<WebAssembly.Module> {
  return WebAssembly.compile(readFileSync(wasmPath));
}

/** Instantiate the compiled module: a fresh instance at the module's initial memory. */
export function instantiate(module: WebAssembly.Module): WasmExports {
  // Use a ref object so host functions can access memory after instantiation
  const memoryRef: { memory: WebAssembly.Memory | null } = { memory: null };
  const imports = buildImports(WebAssembly.Module.imports(module), memoryRef);

  const instance = new WebAssembly.Instance(module, imports);
  const exports = instance.exports as unknown as WasmExports;
  memoryRef.memory = exports.memory;

  return exports;
}

/** WASM page size in bytes. */
export const WASM_PAGE = 65536;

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
}

/** A copy of the memory of an idle instance (no call running). */
export function takeSnapshot(memory: WebAssembly.Memory): MemorySnapshot {
  return { bytes: new Uint8Array(memory.buffer.slice(0)) };
}

/**
 * Spawn an instance at a snapshot: instantiate the module, grow its memory to
 * the snapshot's page count and write the snapshot's bytes into it.
 */
export function spawn(
  module: WebAssembly.Module,
  snapshot: MemorySnapshot,
): WasmExports {
  const wasm = instantiate(module);
  const pages = snapshot.bytes.byteLength / WASM_PAGE;
  const current = wasm.memory.buffer.byteLength / WASM_PAGE;
  if (pages > current) wasm.memory.grow(pages - current);
  new Uint8Array(wasm.memory.buffer).set(snapshot.bytes);
  return wasm;
}

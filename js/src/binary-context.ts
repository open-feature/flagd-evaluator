/**
 * Binary evaluation context (prototype, see `src/binary_context.rs`): the
 * context of a flag with known required keys, written straight into WASM
 * memory as typed records instead of JSON.
 *
 * Layout (little-endian): i64 `$flagd.timestamp`, then per present key
 * `u16 key index | u8 tag | payload`. The key index is the position in the
 * flag's sorted `requiredContextKeys`. Tags: 0 null, 1 false, 2 true,
 * 3 i64, 4 f64, 5 string (u32 length + UTF-8), 6 JSON (u32 length + text).
 *
 * The records carry exactly what `serializeFilteredContext` would serialize:
 * keys missing from the context or with a value `JSON.stringify` drops are
 * left out, `targetingKey` defaults to `""`.
 */

const TAG_NULL = 0;
const TAG_FALSE = 1;
const TAG_TRUE = 2;
const TAG_INT = 3;
const TAG_FLOAT = 4;
const TAG_STRING = 5;
const TAG_JSON = 6;
const TWO_POW_32 = 4294967296;

const encoder = new TextEncoder();

/** A pre-allocated region of WASM memory a binary context is written into. */
export class BinaryContextWriter {
  private readonly memory: WebAssembly.Memory;
  readonly ptr: number;
  readonly capacity: number;
  private buffer: ArrayBufferLike | null = null;
  private bytes = new Uint8Array(0);
  private view = new DataView(new ArrayBuffer(0));
  private pos = 0;

  constructor(memory: WebAssembly.Memory, ptr: number, capacity: number) {
    this.memory = memory;
    this.ptr = ptr;
    this.capacity = capacity;
  }

  /** Writes the context of a flag with the sorted required `keys`; returns the length. */
  write(
    context: Record<string, unknown> | undefined,
    keys: readonly string[],
    timestamp: number,
  ): number {
    const buffer = this.memory.buffer;
    if (buffer !== this.buffer) {
      this.buffer = buffer;
      this.bytes = new Uint8Array(buffer, this.ptr, this.capacity);
      this.view = new DataView(buffer, this.ptr, this.capacity);
    }
    this.pos = 0;
    this.int64(timestamp);
    for (let i = 0; i < keys.length; i++) {
      const key = keys[i];
      let value: unknown;
      if (key === "targetingKey") {
        value = context?.targetingKey;
        if (value === undefined) value = "";
      } else {
        if (!context || !(key in context)) continue;
        value = context[key];
      }
      this.value(i, value);
    }
    return this.pos;
  }

  private value(index: number, value: unknown): void {
    switch (typeof value) {
      case "string":
        this.head(index, TAG_STRING);
        this.text(value);
        return;
      case "boolean":
        this.head(index, value ? TAG_TRUE : TAG_FALSE);
        return;
      case "number":
        if (Number.isSafeInteger(value)) {
          this.head(index, TAG_INT);
          this.int64(value);
        } else if (!Number.isFinite(value)) {
          this.head(index, TAG_NULL); // JSON.stringify writes null
        } else if (Number.isInteger(value)) {
          this.json(index, value); // keep JSON's integer digits exactly
        } else {
          this.head(index, TAG_FLOAT);
          this.ensure(8);
          this.view.setFloat64(this.pos, value, true);
          this.pos += 8;
        }
        return;
      case "undefined":
      case "function":
      case "symbol":
        return; // dropped by JSON.stringify
      default:
        if (value === null) {
          this.head(index, TAG_NULL);
          return;
        }
        this.json(index, value);
    }
  }

  private json(index: number, value: unknown): void {
    const text = JSON.stringify(value); // throws for a bigint, like the JSON path
    if (text === undefined) return;
    this.head(index, TAG_JSON);
    this.text(text);
  }

  private head(index: number, tag: number): void {
    this.ensure(3);
    this.view.setUint16(this.pos, index, true);
    this.bytes[this.pos + 2] = tag;
    this.pos += 3;
  }

  private int64(value: number): void {
    this.ensure(8);
    const hi = Math.floor(value / TWO_POW_32);
    this.view.setUint32(this.pos, value - hi * TWO_POW_32, true);
    this.view.setInt32(this.pos + 4, hi, true);
    this.pos += 8;
  }

  private text(text: string): void {
    this.ensure(4);
    const start = this.pos + 4;
    const { read, written } = encoder.encodeInto(text, this.bytes.subarray(start));
    if (read !== text.length) this.overflow();
    this.view.setUint32(this.pos, written, true);
    this.pos = start + written;
  }

  private ensure(n: number): void {
    if (this.pos + n > this.capacity) this.overflow();
  }

  private overflow(): never {
    throw new Error(`Context exceeds maximum size of ${this.capacity} bytes`);
  }
}

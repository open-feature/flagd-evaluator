// Tasks 3/4: wrapper-fix prototypes, measured end-to-end (local, not for commit).
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import { serializeFilteredContext, serializeContext } from "../src/context.js";
import { unpackPtrLen } from "../src/wasm-runtime.js";
import { time, consume, sink } from "./harness.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");
const FLAGS_JSON = readFileSync(resolve(__dirname, "../../benchmarks/shared/flags.json"), "utf8");

const API = { environment: "production", service: "checkout" };
const SMALL: Record<string, unknown> = { ...API, targetingKey: "user-123", tier: "premium", role: "admin", region: "us-east", score: 85 };
const LARGE: Record<string, unknown> = { ...SMALL };
for (let i = 0; i < 100; i++) LARGE[`attr_${i}`] = [`value-${i}`, i * 7, i % 2 === 0, i * 1.5][i % 4];
const SCEN = [
  { id: "U2", flag: "targeted-access", ctx: SMALL },
  { id: "U3", flag: "targeted-access", ctx: LARGE },
  { id: "U4", flag: "ab-test", ctx: SMALL },
];
const REASONS = ["STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED"];

interface Opts {
  encodeInto?: boolean; // (a)
  noSlice?: boolean;    // decode straight from WASM memory (no copy)
  noBigInt?: boolean;   // (b) i32 return + out-slot
  fixed?: boolean;      // (c) reused result buffer, no dealloc
  noKeys?: boolean;     // no Object.keys(context).length
  binary?: "fresh" | "cached"; // task 4
}

const enc = new TextEncoder();
const dec = new TextDecoder();
const MAX_CONTEXT_SIZE = 1024 * 1024;

function hasAnyKey(o: Record<string, unknown>): boolean {
  for (const _ in o) return true;
  return false;
}

async function make(opts: Opts) {
  const ev = await FlagEvaluator.create(WASM_PATH);
  ev.updateState(FLAGS_JSON);
  const a = ev as any;
  const wasm = a.wasm;
  const cache = a.cache;
  const ctxPtr: number = a.contextBufPtr;
  const slot: number = wasm.proto_out_slot() >>> 2;
  let u8 = new Uint8Array(wasm.memory.buffer);
  let u32 = new Uint32Array(wasm.memory.buffer);
  let ctxView = new Uint8Array(wasm.memory.buffer, ctxPtr, MAX_CONTEXT_SIZE);
  const refresh = () => {
    if (u8.byteLength === 0) { // detached by memory.grow
      u8 = new Uint8Array(wasm.memory.buffer);
      u32 = new Uint32Array(wasm.memory.buffer);
      ctxView = new Uint8Array(wasm.memory.buffer, ctxPtr, MAX_CONTEXT_SIZE);
    }
  };
  // Variant table (task 4): flagKey -> [[name, value]...] in core's index order.
  const [tp, tl] = unpackPtrLen(wasm.proto_variant_table());
  const table: Record<string, [string, unknown][]> = JSON.parse(dec.decode(new Uint8Array(wasm.memory.buffer, tp, tl)));
  wasm.dealloc(tp, tl);
  // Per flag index: variants + pre-built result objects per (reason, variant).
  const byIndex: { names: string[]; values: unknown[]; cached: Map<number, unknown> }[] = [];
  for (const [k, v] of Object.entries(table)) {
    byIndex[cache.flagIndices.get(k)] = { names: v.map((x) => x[0]), values: v.map((x) => x[1]), cached: new Map() };
  }

  return (flagKey: string, context: Record<string, unknown>): any => {
    const pre = cache.preEvaluated.get(flagKey);
    if (pre) return pre;
    const requiredKeys = cache.requiredContextKeys.get(flagKey);
    const nonEmpty = opts.noKeys ? context !== undefined : Object.keys(context).length > 0;
    const json = requiredKeys && nonEmpty ? serializeFilteredContext(context, requiredKeys, flagKey) : serializeContext(context, flagKey);
    const idx = cache.flagIndices.get(flagKey);

    let clen: number;
    if (opts.encodeInto) {
      refresh();
      clen = enc.encodeInto(json, ctxView).written;
    } else {
      const b = enc.encode(json);
      new Uint8Array(wasm.memory.buffer).set(b, ctxPtr);
      clen = b.byteLength;
    }

    if (opts.binary) {
      const code: number = wasm.proto_eval_bin(idx, ctxPtr, clen);
      if (code >= 0) {
        const t = byIndex[idx];
        if (opts.binary === "cached") {
          let r = t.cached.get(code);
          if (!r) t.cached.set(code, (r = Object.freeze({ value: t.values[code & 0xffffff], variant: t.names[code & 0xffffff], reason: REASONS[code >>> 24] })));
          return r;
        }
        const vi = code & 0xffffff;
        return { value: t.values[vi], variant: t.names[vi], reason: REASONS[code >>> 24] };
      }
      refresh();
      const p = u32[slot];
      return JSON.parse(dec.decode(u8.subarray(p, p + (code & 0x7fffffff))));
    }

    let ptr: number, len: number;
    if (opts.noBigInt && opts.fixed) {
      len = wasm.proto_eval_fixed(idx, ctxPtr, clen);
      refresh();
      ptr = u32[slot];
    } else if (opts.noBigInt) {
      ptr = wasm.proto_eval_ptr(idx, ctxPtr, clen) >>> 0;
      refresh();
      len = u32[slot + 1];
    } else if (opts.fixed) {
      [ptr, len] = unpackPtrLen(wasm.proto_eval_fixed_packed(idx, ctxPtr, clen));
    } else {
      [ptr, len] = unpackPtrLen(wasm.evaluate_by_index(idx, ctxPtr, clen));
    }
    let s: string;
    if (opts.noSlice) {
      refresh();
      s = dec.decode(u8.subarray(ptr, ptr + len));
    } else {
      s = dec.decode(new Uint8Array(wasm.memory.buffer, ptr, len).slice());
    }
    if (!opts.fixed) wasm.dealloc(ptr, len);
    return JSON.parse(s);
  };
}

const VARIANTS: [string, Opts][] = [
  ["base (current wrapper logic)", {}],
  ["(a) encodeInto", { encodeInto: true }],
  ["(s) decode without slice()", { noSlice: true }],
  ["(b) no BigInt (i32 + out-slot)", { noBigInt: true }],
  ["(c) fixed buffer, no dealloc", { fixed: true }],
  ["(k) no Object.keys", { noKeys: true }],
  ["(w) a+s+k (wrapper-only, no core change)", { encodeInto: true, noSlice: true, noKeys: true }],
  ["(d) a+b+c", { encodeInto: true, noBigInt: true, fixed: true }],
  ["(d+) a+b+c+s+k", { encodeInto: true, noBigInt: true, fixed: true, noSlice: true, noKeys: true }],
  ["(d+) + binary, fresh object", { encodeInto: true, noKeys: true, binary: "fresh" }],
  ["(d+) + binary, cached object", { encodeInto: true, noKeys: true, binary: "cached" }],
];

const only = process.argv[2];
const out: Record<string, Record<string, number>> = {};
const ref = await FlagEvaluator.create(WASM_PATH);
ref.updateState(FLAGS_JSON);
for (const [name, opts] of VARIANTS) {
  if (only && !name.startsWith(only)) continue;
  const f = await make(opts);
  out[name] = {};
  for (const s of SCEN) {
    const got = f(s.flag, s.ctx);
    const want = ref.evaluateFlag(s.flag, s.ctx);
    if (got.value !== want.value || got.variant !== want.variant || got.reason !== want.reason) throw new Error(`${name} ${s.id}: ${JSON.stringify(got)} != ${JSON.stringify(want)}`);
    out[name][s.id] = Math.round(time(name, () => consume(f(s.flag, s.ctx)), { n: 200_000, rounds: 15 }));
  }
  out[name]["e2e evaluateFlag (unchanged)"] = 0;
  delete out[name]["e2e evaluateFlag (unchanged)"];
}
console.table(out);
console.log("sink", sink);

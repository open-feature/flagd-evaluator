// Task 1: per-step breakdown of one JS evaluation (local, not for commit).
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import { serializeFilteredContext } from "../src/context.js";
import { unpackPtrLen } from "../src/wasm-runtime.js";
import { time, timeBatched, consume, sink } from "./harness.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");
const FLAGS_JSON = readFileSync(resolve(__dirname, "../../benchmarks/shared/flags.json"), "utf8");

const API = { environment: "production", service: "checkout" };
const SMALL: Record<string, unknown> = { ...API, targetingKey: "user-123", tier: "premium", role: "admin", region: "us-east", score: 85 };
const LARGE: Record<string, unknown> = { ...SMALL };
for (let i = 0; i < 100; i++) {
  LARGE[`attr_${i}`] = [`value-${i}`, i * 7, i % 2 === 0, i * 1.5][i % 4];
}
const SCEN = [
  { id: "U2", flag: "targeted-access", ctx: SMALL },
  { id: "U3", flag: "targeted-access", ctx: LARGE },
  { id: "U4", flag: "ab-test", ctx: SMALL },
];

const ev = await FlagEvaluator.create(WASM_PATH);
ev.updateState(FLAGS_JSON);
const anyEv = ev as any;
const wasm = anyEv.wasm;
const cache = anyEv.cache;
const ctxPtr: number = anyEv.contextBufPtr;
const enc = new TextEncoder();
const dec = new TextDecoder();

const rows: Record<string, unknown>[] = [];
for (const s of SCEN) {
  const { flag, ctx } = s;
  const req: Set<string> = cache.requiredContextKeys.get(flag);
  const idx: number = cache.flagIndices.get(flag);
  const json = serializeFilteredContext(ctx, req, flag);
  const bytes = enc.encode(json);
  new Uint8Array(wasm.memory.buffer).set(bytes, ctxPtr);
  const clen = bytes.byteLength;
  const packed0: bigint = wasm.evaluate_by_index(idx, ctxPtr, clen);
  const [rp0, rl0] = unpackPtrLen(packed0);
  const resultStr = dec.decode(new Uint8Array(wasm.memory.buffer, rp0, rl0).slice());
  wasm.dealloc(rp0, rl0);
  console.log(s.id, "ctx:", json, `(${clen} B)`, "result:", resultStr, `(${rl0} B)`);

  const r: Record<string, number> = {};
  r["e2e evaluateFlag"] = time("e2e", () => consume(ev.evaluateFlag(flag, ctx)));
  r["0 cache lookups+keys"] = time("lk", () => {
    consume(cache.preEvaluated.get(flag));
    consume(cache.requiredContextKeys.get(flag));
    consume(Object.keys(ctx).length);
    consume(cache.flagIndices.get(flag));
  });
  r["1 filter+stringify"] = time("ser", () => consume(serializeFilteredContext(ctx, req, flag)));
  r["1b JSON.stringify only"] = (() => {
    const filtered = JSON.parse(json);
    return time("str", () => consume(JSON.stringify(filtered)));
  })();
  r["2 encode+set"] = time("enc", () => {
    const b = enc.encode(json);
    new Uint8Array(wasm.memory.buffer).set(b, ctxPtr);
    consume(b);
  });
  r["2' encodeInto (ref)"] = time("encInto", () => {
    consume(enc.encodeInto(json, new Uint8Array(wasm.memory.buffer, ctxPtr, 4096)).written);
  });
  // Step 3: raw evaluate_by_index on a pre-written buffer; dealloc untimed.
  const ptrs = new Int32Array(1000), lens = new Int32Array(1000);
  r["3 evaluate_by_index raw"] = timeBatched(
    () => {},
    (b) => {
      for (let i = 0; i < b; i++) {
        const p = wasm.evaluate_by_index(idx, ctxPtr, clen);
        ptrs[i] = Number(p >> 32n);
        lens[i] = Number(p & 0xffffffffn);
      }
    },
    (b) => { for (let i = 0; i < b; i++) wasm.dealloc(ptrs[i], lens[i]); },
  );
  r["3+6 call+unpack+dealloc"] = time("cud", () => {
    const p = wasm.evaluate_by_index(idx, ctxPtr, clen);
    const [a, l] = unpackPtrLen(p);
    wasm.dealloc(a, l);
  });
  r["4 unpack BigInt"] = time("unp", () => {
    const [a, l] = unpackPtrLen(packed0);
    consume(a + l);
  });
  // Step 5: readString on a live result.
  {
    const p = wasm.evaluate_by_index(idx, ctxPtr, clen);
    const [a, l] = unpackPtrLen(p);
    r["5 slice+decode"] = time("rd", () => consume(dec.decode(new Uint8Array(wasm.memory.buffer, a, l).slice())));
    r["5a slice only"] = time("sl", () => consume(new Uint8Array(wasm.memory.buffer, a, l).slice()));
    wasm.dealloc(a, l);
  }
  r["6 dealloc"] = timeBatched(
    (b) => {
      for (let i = 0; i < b; i++) {
        const p = wasm.evaluate_by_index(idx, ctxPtr, clen);
        ptrs[i] = Number(p >> 32n);
        lens[i] = Number(p & 0xffffffffn);
      }
    },
    (b) => { for (let i = 0; i < b; i++) wasm.dealloc(ptrs[i], lens[i]); },
    () => {},
  );
  r["7 JSON.parse"] = time("parse", () => consume(JSON.parse(resultStr)));
  r["empty WASM call (cache_len)"] = time("noop", () => consume(wasm.cache_len()));

  const steps = ["0 cache lookups+keys", "1 filter+stringify", "2 encode+set", "3 evaluate_by_index raw", "4 unpack BigInt", "5 slice+decode", "6 dealloc", "7 JSON.parse"];
  r["sum of steps 0-7"] = steps.reduce((a, k) => a + r[k], 0);
  for (const [k, v] of Object.entries(r)) rows.push({ scen: s.id, step: k, ns: Math.round(v) });
}
const by: Record<string, Record<string, number>> = {};
for (const row of rows) (by[row.step as string] ??= {})[row.scen as string] = row.ns as number;
console.table(by);
console.log("sink", sink);

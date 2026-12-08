// In-WASM per-step split (Node/V8 Liftoff->TurboFan), local only.
import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
const __dirname = dirname(fileURLToPath(import.meta.url));
const ev = await FlagEvaluator.create(resolve(__dirname, "../flagd_evaluator.wasm"));
ev.updateState(readFileSync(resolve(__dirname, "../../benchmarks/shared/flags.json"), "utf8"));
const a = ev as any, wasm = a.wasm, cache = a.cache;
const names = ["arena reset", "+parse", "+$flagd scan", "+enrich(forced)", "parse+scan+datalogic", "full eval (result struct)", "+to_json_string", "+alloc/copy/dealloc", "serialize only", "alloc/copy/dealloc only", "full eval + to_writer(reused Vec)", "binary (eval+variant idx)"];
const ts = Math.floor(Date.now() / 1000);
const cases: [string, string, string][] = [
  ["U2/U3", "targeted-access", `{"role":"admin","tier":"premium","targetingKey":"user-123","$flagd":{"flagKey":"targeted-access","timestamp":${ts}}}`],
  ["U4", "ab-test", `{"targetingKey":"user-123","$flagd":{"flagKey":"ab-test","timestamp":${ts}}}`],
];
const out: Record<string, Record<string, number>> = {};
const iters = 100_000;
for (const [id, flag, ctx] of cases) {
  const b = new TextEncoder().encode(ctx);
  new Uint8Array(wasm.memory.buffer).set(b, a.contextBufPtr);
  const idx = cache.flagIndices.get(flag);
  for (let step = 0; step < names.length; step++) {
    wasm.proto_split(idx, a.contextBufPtr, b.length, step, iters);
    const v: number[] = [];
    for (let r = 0; r < 11; r++) {
      const t0 = process.hrtime.bigint();
      wasm.proto_split(idx, a.contextBufPtr, b.length, step, iters);
      v.push(Number(process.hrtime.bigint() - t0) / iters);
    }
    v.sort((x, y) => x - y);
    ((out[`${step} ${names[step]}`] ??= {})[id] = Math.round(v[5] * 10) / 10);
  }
}
console.table(out);

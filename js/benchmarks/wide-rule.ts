// A rule that reads 4,096 context keys, evaluated with a 2-key context (#343):
// filtering the context should cost the context, not the rule. "first"
// matches the first branch of the if chain, "last" the last one. Mirrors
// BenchmarkE14_WideRule_SmallContext in go/.
//
//   node --import tsx benchmarks/wide-rule.ts
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { Bench } from "tinybench";
import { FlagEvaluator } from "../src/evaluator.js";

const WASM_PATH = resolve(dirname(fileURLToPath(import.meta.url)), "../flagd_evaluator.wasm");

const KEYS = 4096;

/** One flag whose branch i matches when k<i> is "v" (as in #336). */
function wideConfig(n: number): string {
  const chain: string[] = [];
  for (let i = 0; i < n; i++) chain.push(`{"==":[{"var":"k${i}"},"v"]},"on"`);
  return `{"flags":{"wide":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"if":[${chain.join(",")},"off"]}}}}`;
}

const ev = await FlagEvaluator.create(WASM_PATH);
const res = ev.updateState(wideConfig(KEYS));
if (!res.success) throw new Error(res.error ?? "updateState failed");

const cases: [string, Record<string, unknown>][] = [
  ["first", { targetingKey: "user-1", k0: "v" }],
  ["last", { targetingKey: "user-1", [`k${KEYS - 1}`]: "v" }],
];
const bench = new Bench({ time: 2000, warmupTime: 500 });
for (const [name, ctx] of cases) {
  if (ev.evaluateFlag("wide", ctx).value !== true) throw new Error(`${name}: unexpected result`);
  bench.add(name, () => {
    ev.evaluateFlag("wide", ctx);
  });
}
await bench.run();
for (const t of bench.tasks) {
  const r = t.result as { latency?: { mean: number; p50?: number } } | undefined;
  console.log(`${t.name}\tmean ${((r?.latency?.mean ?? NaN) * 1000).toFixed(2)} µs\tp50 ${((r?.latency?.p50 ?? NaN) * 1000).toFixed(2)} µs`);
}

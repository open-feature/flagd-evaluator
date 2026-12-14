// The two context filters over (plan keys, context keys) pairs around the
// gate (#343): the numbers behind CONTEXT_WALK_FACTOR. Every context key is
// a plan key (the context walk's worst case). Mirrors
// BenchmarkFilteredContextWalks in go/.
//
//   node --import tsx benchmarks/context-walk.ts
import { Bench } from "tinybench";
import { ContextPlan, serializeContextWalk, serializePlanWalk } from "../src/context.js";

const cases: [number, number][] = [
  [9, 8], [32, 2], [32, 8], [32, 16], [64, 4], [64, 8], [64, 16], [64, 40],
  [256, 16], [256, 32], [256, 64], [256, 128], [4096, 2], [4096, 512], [4096, 1024], [4096, 2048],
];
for (const [n, m] of cases) {
  const keys = Array.from({ length: n }, (_, i) => `key${String(i).padStart(5, "0")}`);
  const plan = new ContextPlan(keys);
  const ctx: Record<string, unknown> = {};
  for (let i = 0; i < m; i++) ctx[keys[Math.floor((i * n) / m)]] = "value";
  const bench = new Bench({ time: 300, warmupTime: 100 });
  bench.add("plan", () => serializePlanWalk(ctx, plan));
  bench.add("context", () => serializeContextWalk(ctx, Object.getOwnPropertyNames(ctx), plan));
  await bench.run();
  const [p, c] = bench.tasks.map((t) => ((t.result as { latency: { mean: number } }).latency.mean * 1e6));
  console.log(`plan=${n}\tctx=${m}\tplan ${p.toFixed(0)} ns\tcontext ${c.toFixed(0)} ns\tratio ${(c / p).toFixed(2)}`);
}

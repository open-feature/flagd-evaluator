// What a sync costs (#330): updateState for n flags with 1, 10% or 100% of
// them changed, alternating between two versions of the configuration (the
// configurations of go/sync_cost_test.go). Run one case per process for its
// peak RSS:
//
//   SYNC_CASE=20000/10pct node --expose-gc --import tsx benchmarks/sync-cost.ts
//
// Prints one Markdown row: flags, changed, median update ms, RSS after the
// syncs, the peak RSS during the syncs (VmHWM, reset after the first load)
// and the generation snapshot, in MiB.
import { readFileSync, writeFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));

function syncCostConfig(n: number, every: number, version: number): string {
  const parts: string[] = [];
  for (let i = 0; i < n; i++) {
    const v = every > 0 && i % every === 0 ? version : 0;
    switch (i % 5) {
      case 0:
        parts.push(`"flag-${i}":{"state":"ENABLED","defaultVariant":"on","variants":{"on":${v + 1},"off":0}}`);
        break;
      case 1:
        parts.push(`"flag-${i}":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"premium-${i}-${v}"]},{"in":[{"var":"email"},["a${i}@x.io","b@x.io"]]}]},"on","off"]},"metadata":{"team":"t${i % 7}"}}`);
        break;
      case 2:
        parts.push(`"flag-${i}":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0","blue":"#00f"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",50],["green",${30 + v}],["blue",${20 + i}]]}}`);
        break;
      case 3:
        parts.push(`"flag-${i}":{"state":"ENABLED","defaultVariant":"v1","variants":{"v1":{"limit":10,"name":"basic"},"v2":{"limit":100,"name":"pro"}},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.${i}.${v}"]},"v2",{"starts_with":[{"var":"email"},"admin${i}"]},"v2","v1"]}}`);
        break;
      default:
        parts.push(`"flag-${i}":{"state":"DISABLED","defaultVariant":"off","variants":{"on":${v + 1},"off":0}}`);
    }
  }
  return `{"flags":{${parts.join(",")}},"metadata":{"flagSetId":"sync-cost"}}`;
}

function vmHWM(): number {
  const line = readFileSync("/proc/self/status", "utf8").split("\n").find((l) => l.startsWith("VmHWM:"));
  return line ? Number(line.split(/\s+/)[1]) * 1024 : -1;
}

const mib = (b: number) => (b / (1024 * 1024)).toFixed(2);

const [nText, change] = (process.env.SYNC_CASE ?? "1000/1").split("/");
const n = Number(nText);
const every = change === "1" ? n : change === "10pct" ? 10 : 1;
const configs = [syncCostConfig(n, every, 0), syncCostConfig(n, every, 1)];
const want = Math.ceil(n / every);

const ev = await FlagEvaluator.create(resolve(__dirname, "../flagd_evaluator.wasm"));
const first = ev.updateState(configs[0]);
if (!first.success) throw new Error(first.error ?? "load failed");
(globalThis as { gc?: () => void }).gc?.();
writeFileSync("/proc/self/clear_refs", "5"); // resets VmHWM
const syncs = n > 1000 ? 7 : 21;
const times: number[] = [];
for (let i = 1; i <= syncs; i++) {
  const start = performance.now();
  const r = ev.updateState(configs[i % 2]);
  times.push(performance.now() - start);
  if (!r.success) throw new Error(r.error ?? "update failed");
  if (r.changedFlags.length !== want) throw new Error(`${r.changedFlags.length} changed flags, want ${want}`);
}
times.sort((a, b) => a - b);
(globalThis as { gc?: () => void }).gc?.();
const snapshot = (ev as unknown as { snapshot: { bytes: Uint8Array } }).snapshot.bytes.byteLength;
console.log(`| ${n} | ${change} | ${times[times.length >> 1].toFixed(1)} | ${mib(process.memoryUsage().rss)} | ${mib(vmHWM())} | ${mib(snapshot)} |`);

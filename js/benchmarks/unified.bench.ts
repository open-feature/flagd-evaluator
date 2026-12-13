/**
 * Unified cross-language comparison benchmark (see benchmarks/shared/SPEC.md).
 *
 * Compares this repo's WASM evaluator (FlagEvaluator, production API path:
 * pre-evaluated cache, context-key filtering, evaluate_by_index_bin) against the
 * PUBLISHED @openfeature/flagd-core library, used the way the flagd JS
 * provider's in-process service uses it (new FlagdCore(); setConfigurations();
 * resolve*Evaluation(flagKey, default, mergedContext)).
 *
 * Usage:
 *   tsx --expose-gc benchmarks/unified.bench.ts [--time ms] [--warmup ms]
 *       [--variant name] [--out file.json] [--m1-trials n]
 *
 * Internal mode (spawned for M1 so every measurement starts in a fresh isolate):
 *   tsx --expose-gc benchmarks/unified.bench.ts --m1 <evaluator|flagd-core>
 */
import { spawnSync } from "node:child_process";
import { readFileSync, writeFileSync, mkdirSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import v8 from "node:v8";
import { Bench } from "tinybench";
import { FlagdCore } from "@openfeature/flagd-core";
import type { EvaluationContext } from "@openfeature/core";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");
const FLAGS_PATH = resolve(__dirname, "../../benchmarks/shared/flags.json");

// ============================================================================
// CLI
// ============================================================================

function arg(name: string, def?: string): string | undefined {
  const i = process.argv.lastIndexOf(`--${name}`); // last wins: run-js.sh passes defaults first
  return i >= 0 && i + 1 < process.argv.length ? process.argv[i + 1] : def;
}

const TIME_MS = Number(arg("time", "2000"));
const WARMUP_MS = Number(arg("warmup", "500"));
const VARIANT = arg("variant", "current")!;
const OUT = arg("out");
const M1_TRIALS = Number(arg("m1-trials", "3"));
/** Inner calls per tinybench iteration for the per-op scenarios (U1–U5). */
const BATCH = 100;
/** Calls used to measure JS-heap bytes allocated per op. */
const ALLOC_CALLS = 20_000;

type Impl = "evaluator" | "flagd-core";
const IMPLS: Impl[] = ["evaluator", "flagd-core"];

// ============================================================================
// Fixture, contexts, generated flags (per SPEC.md)
// ============================================================================

const FLAGS_JSON = readFileSync(FLAGS_PATH, "utf8");
const FIXTURE = JSON.parse(FLAGS_JSON) as {
  flags: Record<string, Record<string, unknown>>;
};

// API-level attrs, merged into every context as a provider would.
const API_ATTRS = { environment: "production", service: "checkout" };

const EMPTY: EvaluationContext = { ...API_ATTRS };
const SMALL: EvaluationContext = {
  ...API_ATTRS,
  targetingKey: "user-123",
  tier: "premium",
  role: "admin",
  region: "us-east",
  score: 85,
};
const LARGE: EvaluationContext = { ...SMALL };
for (let i = 0; i < 100; i++) {
  switch (i % 4) {
    case 0:
      LARGE[`attr_${i}`] = `value-${i}`;
      break;
    case 1:
      LARGE[`attr_${i}`] = i * 7;
      break;
    case 2:
      LARGE[`attr_${i}`] = i % 2 === 0;
      break;
    case 3:
      LARGE[`attr_${i}`] = i * 1.5;
      break;
  }
}
const SMALL_SEMVER: EvaluationContext = { ...SMALL, appVersion: "2.4.1" };

/** flag-<i>: even i = copy of simple-bool, odd i = copy of targeted-access. */
function generateFlags(n: number): string {
  const flags: Record<string, unknown> = {};
  for (let i = 0; i < n; i++) {
    flags[`flag-${i}`] =
      i % 2 === 0 ? FIXTURE.flags["simple-bool"] : FIXTURE.flags["targeted-access"];
  }
  return JSON.stringify({ flags });
}

// ============================================================================
// Implementation adapters
// ============================================================================

type Kind = "boolean" | "string";
interface Adapter {
  load(config: string): void;
  /** Returns the resolved value. */
  eval(flagKey: string, kind: Kind, ctx: EvaluationContext): unknown;
  /** Extra info for logging in setup assertions. */
  describe(flagKey: string, kind: Kind, ctx: EvaluationContext): string;
}

async function makeAdapter(impl: Impl): Promise<Adapter> {
  if (impl === "evaluator") {
    // Default (strict) validation mode, as a provider would run it.
    const ev = await FlagEvaluator.create(WASM_PATH);
    return {
      load(config) {
        const r = ev.updateState(config);
        if (!r.success) throw new Error(`evaluator updateState failed: ${r.error}`);
      },
      eval(flagKey, _kind, ctx) {
        return ev.evaluateFlag(flagKey, ctx as Record<string, unknown>).value;
      },
      describe(flagKey, _kind, ctx) {
        const r = ev.evaluateFlag(flagKey, ctx as Record<string, unknown>);
        return `value=${JSON.stringify(r.value)} variant=${r.variant} reason=${r.reason}${r.errorCode ? ` error=${r.errorCode}: ${r.errorMessage}` : ""}`;
      },
    };
  }
  // Mirrors js-sdk-contrib providers/flagd InProcessService: new FlagdCore(undefined, logger),
  // setConfigurations(json), resolve(type, key, default, ctx, logger).
  const core = new FlagdCore();
  const resolveTyped = (flagKey: string, kind: Kind, ctx: EvaluationContext) =>
    kind === "boolean"
      ? core.resolveBooleanEvaluation(flagKey, false, ctx)
      : core.resolveStringEvaluation(flagKey, "", ctx);
  return {
    load(config) {
      core.setConfigurations(config);
    },
    eval(flagKey, kind, ctx) {
      return resolveTyped(flagKey, kind, ctx).value;
    },
    describe(flagKey, kind, ctx) {
      const r = resolveTyped(flagKey, kind, ctx);
      return `value=${JSON.stringify(r.value)} variant=${r.variant} reason=${r.reason}${r.errorCode ? ` error=${r.errorCode}: ${r.errorMessage}` : ""}`;
    },
  };
}

// ============================================================================
// Output rows
// ============================================================================

interface Row {
  lang: string;
  impl: Impl;
  impl_version: string;
  runtime: string;
  runtime_version: string;
  scenario: string;
  threads: number | null;
  ns_per_op: number | null;
  ops_per_sec: number | null;
  bytes_per_op: number | null;
  ms: number | null;
  mb: number | null;
  notes: string | null;
}

function implVersion(impl: Impl): string {
  if (impl === "flagd-core") {
    const pkg = JSON.parse(
      readFileSync(resolve(__dirname, "../node_modules/@openfeature/flagd-core/package.json"), "utf8"),
    );
    return pkg.version;
  }
  const pkg = JSON.parse(readFileSync(resolve(__dirname, "../package.json"), "utf8"));
  const sha = process.env.FLAGD_EVALUATOR_GIT_SHA;
  return sha ? `${pkg.version}+${sha}` : pkg.version;
}

function row(impl: Impl, scenario: string, fields: Partial<Row>): Row {
  return {
    lang: "js",
    impl,
    impl_version: implVersion(impl),
    runtime: "node",
    runtime_version: process.version,
    scenario,
    threads: null,
    ns_per_op: null,
    ops_per_sec: null,
    bytes_per_op: null,
    ms: null,
    mb: null,
    notes: null,
    ...fields,
  };
}

// ============================================================================
// Scenarios
// ============================================================================

interface EvalScenario {
  id: string;
  flag: string;
  kind: Kind;
  ctx: EvaluationContext;
  check: (v: unknown) => boolean;
  expected: string;
}

const EVAL_SCENARIOS: EvalScenario[] = [
  { id: "U1", flag: "simple-bool", kind: "boolean", ctx: EMPTY, check: (v) => v === true, expected: "true" },
  { id: "U2", flag: "targeted-access", kind: "boolean", ctx: SMALL, check: (v) => v === true, expected: "true" },
  { id: "U3", flag: "targeted-access", kind: "boolean", ctx: LARGE, check: (v) => v === true, expected: "true" },
  {
    id: "U4",
    flag: "ab-test",
    kind: "string",
    ctx: SMALL,
    check: (v) => v === "control" || v === "treatment",
    expected: "control|treatment",
  },
  { id: "U5", flag: "semver-gate", kind: "boolean", ctx: SMALL_SEMVER, check: (v) => v === true, expected: "true" },
];

let sink = 0;
function consume(v: unknown): void {
  if (v === undefined) sink++;
}

/** JS-heap bytes allocated per op (v8 total_allocated_bytes delta over a batch). */
function measureAllocPerOp(fn: () => unknown): number {
  const allocated = () => v8.getHeapStatistics().total_allocated_bytes;
  // Calibrate the measurement's own overhead with an empty loop.
  const e0 = allocated();
  for (let i = 0; i < ALLOC_CALLS; i++) consume(i);
  const overhead = allocated() - e0;
  const a0 = allocated();
  for (let i = 0; i < ALLOC_CALLS; i++) consume(fn());
  const bytes = allocated() - a0 - overhead;
  return Math.max(0, Math.round(bytes / ALLOC_CALLS));
}

function stats(bench: Bench, name: string) {
  const t = bench.getTask(name)!;
  const r = t.result;
  if (r.state !== "completed") throw new Error(`task ${name} did not complete: ${r.state}`);
  return { mean: r.latency.mean, rme: r.latency.rme, samples: r.latency.samplesCount };
}

async function runEvalScenarios(adapters: Record<Impl, Adapter>, rows: Row[]): Promise<void> {
  for (const s of EVAL_SCENARIOS) {
    // Assert expected values once in setup — fail loudly on mismatch.
    const values: Partial<Record<Impl, unknown>> = {};
    for (const impl of IMPLS) {
      const a = adapters[impl];
      const v = a.eval(s.flag, s.kind, s.ctx);
      values[impl] = v;
      console.log(`  [${s.id}] ${impl.padEnd(10)} ${a.describe(s.flag, s.kind, s.ctx)}`);
      if (!s.check(v)) {
        throw new Error(
          `${s.id}: ${impl} returned ${JSON.stringify(v)} for ${s.flag}, expected ${s.expected}`,
        );
      }
    }
    if (values.evaluator !== values["flagd-core"]) {
      throw new Error(
        `${s.id}: implementations disagree: evaluator=${JSON.stringify(values.evaluator)} flagd-core=${JSON.stringify(values["flagd-core"])}`,
      );
    }

    const bench = new Bench({ time: TIME_MS, warmupTime: WARMUP_MS });
    for (const impl of IMPLS) {
      const a = adapters[impl];
      const { flag, kind, ctx } = s;
      // Batch BATCH calls per iteration so timer overhead (~tens of ns) does not
      // dominate sub-µs operations; report the per-call mean.
      bench.add(`${s.id} ${impl}`, () => {
        const t0 = bench.now();
        for (let i = 0; i < BATCH; i++) consume(a.eval(flag, kind, ctx));
        const elapsed = bench.now() - t0;
        return { overriddenDuration: elapsed / BATCH, overriddenIterationCost: elapsed };
      });
    }
    await bench.run();

    for (const impl of IMPLS) {
      const a = adapters[impl];
      const { mean, rme, samples } = stats(bench, `${s.id} ${impl}`);
      const ns = mean * 1e6;
      const bytes = measureAllocPerOp(() => a.eval(s.flag, s.kind, s.ctx));
      rows.push(
        row(impl, s.id, {
          threads: 1,
          ns_per_op: round(ns, 1),
          ops_per_sec: Math.round(1e9 / ns),
          bytes_per_op: bytes,
          notes: `value=${JSON.stringify(values[impl])}; rme=±${rme.toFixed(2)}%; samples=${samples}x${BATCH}; bytes_per_op=JS heap only (v8 total_allocated_bytes)`,
        }),
      );
    }
  }

  for (const [id, threads, ctxName] of [
    ["U6", 4, "SMALL"],
    ["U7", 16, "LARGE"],
  ] as const) {
    for (const impl of IMPLS) {
      rows.push(
        row(impl, id, {
          threads,
          notes: `n/a: JS has no shared-memory threads for this workload (targeted-access/${ctxName}); worker_threads would each hold a separate evaluator/heap, so it is not comparable`,
        }),
      );
    }
  }
}

/**
 * Bulk evaluation (OFREP bulk / ResolveAll): every flag of a 56- and a
 * 1,006-flag configuration against SMALL, one `evaluateFlag` per flag against
 * one `evaluateAll`. Evaluator only (flagd-core has no bulk call); serial,
 * since JS has no shared-memory threads. Each op is one whole bulk request.
 */
async function runBulk(rows: Row[]): Promise<void> {
  for (const n of [56, 1006]) {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const r = ev.updateState(generateFlags(n));
    if (!r.success) throw new Error(`bulk updateState failed: ${r.error}`);
    const keys = Object.keys(ev.evaluateAll(SMALL as Record<string, unknown>));
    const ctx = SMALL as Record<string, unknown>;
    const all = ev.evaluateAll(ctx);
    for (const k of keys) {
      if (JSON.stringify(all[k]) !== JSON.stringify(ev.evaluateFlag(k, ctx))) {
        throw new Error(`bulk ${n}: evaluateAll differs from evaluateFlag for ${k}`);
      }
    }
    const variants: [string, () => unknown][] = [
      ["per-flag", () => { for (const k of keys) consume(ev.evaluateFlag(k, ctx)); }],
      ["batch", () => consume(ev.evaluateAll(ctx))],
    ];
    const bench = new Bench({ time: TIME_MS, warmupTime: WARMUP_MS });
    for (const [name, fn] of variants) bench.add(`B${n} ${name}`, fn);
    await bench.run();
    for (const [name, fn] of variants) {
      const { mean, rme, samples } = stats(bench, `B${n} ${name}`);
      const ns = mean * 1e6;
      rows.push(
        row("evaluator", `B${n}-${name}`, {
          threads: 1,
          ns_per_op: round(ns, 1),
          ops_per_sec: Math.round(1e9 / ns),
          bytes_per_op: measureAllocPerOp(fn),
          notes: `bulk of ${keys.length} flags, SMALL context; rme=±${rme.toFixed(2)}%; samples=${samples}; one op = one whole bulk request`,
        }),
      );
    }
    ev.dispose();
  }
}

async function runL1(rows: Row[]): Promise<void> {
  const config = generateFlags(1000);
  const bench = new Bench({ time: TIME_MS, warmupTime: WARMUP_MS });
  for (const impl of IMPLS) {
    const a = await makeAdapter(impl);
    a.load(config);
    // Sanity: generated flags evaluate.
    const v0 = a.eval("flag-0", "boolean", EMPTY);
    const v1 = a.eval("flag-1", "boolean", SMALL);
    if (v0 !== true || v1 !== true) {
      throw new Error(`L1: ${impl} generated flags evaluate wrong: flag-0=${v0} flag-1=${v1}`);
    }
    bench.add(`L1 ${impl}`, () => a.load(config));
  }
  await bench.run();
  for (const impl of IMPLS) {
    const { mean, rme, samples } = stats(bench, `L1 ${impl}`);
    rows.push(
      row(impl, "L1", {
        ms: round(mean, 3),
        notes: `1000 generated flags, same config JSON string re-loaded into one instance; rme=±${rme.toFixed(2)}%; samples=${samples}`,
      }),
    );
  }
}

// ---------------------------------------------------------------------------
// M1: retained memory after loading 10,000 generated flags.
// Run in a fresh child process per trial (needs --expose-gc).
// ---------------------------------------------------------------------------

function gcFull(): void {
  const gc = (globalThis as { gc?: () => void }).gc;
  if (!gc) throw new Error("M1 requires --expose-gc");
  for (let i = 0; i < 4; i++) gc();
}

interface M1Result {
  heapMb: number;
  externalMb: number;
  totalMb: number;
  rssMb: number;
}

async function m1Child(impl: Impl): Promise<void> {
  const config = generateFlags(10_000);
  const a = await makeAdapter(impl); // instance (incl. WASM module) exists in the baseline
  gcFull();
  const before = process.memoryUsage();
  a.load(config);
  gcFull();
  const after = process.memoryUsage();
  if (a.eval("flag-1", "boolean", SMALL) !== true) throw new Error("M1: flag-1 evaluated wrong");
  const mb = (n: number) => n / (1024 * 1024);
  // external includes WebAssembly.Memory (the evaluator's flag state lives there).
  const res: M1Result = {
    heapMb: mb(after.heapUsed - before.heapUsed),
    externalMb: mb(after.external - before.external),
    totalMb: mb(after.heapUsed + after.external - (before.heapUsed + before.external)),
    rssMb: mb(after.rss - before.rss),
  };
  process.stdout.write(`M1RESULT ${JSON.stringify(res)}\n`);
}

function median(xs: number[]): number {
  const s = [...xs].sort((a, b) => a - b);
  const m = s.length >> 1;
  return s.length % 2 ? s[m] : (s[m - 1] + s[m]) / 2;
}

function runM1(rows: Row[]): void {
  for (const impl of IMPLS) {
    const trials: M1Result[] = [];
    for (let t = 0; t < M1_TRIALS; t++) {
      const p = spawnSync(
        process.execPath,
        [...process.execArgv, fileURLToPath(import.meta.url), "--m1", impl],
        { encoding: "utf8" },
      );
      const line = p.stdout.split("\n").find((l) => l.startsWith("M1RESULT "));
      if (p.status !== 0 || !line) {
        throw new Error(`M1 child (${impl}) failed: ${p.status}\n${p.stdout}\n${p.stderr}`);
      }
      trials.push(JSON.parse(line.slice("M1RESULT ".length)));
    }
    const med = (k: keyof M1Result) => round(median(trials.map((x) => x[k])), 2);
    rows.push(
      row(impl, "M1", {
        mb: med("totalMb"),
        notes: `median of ${M1_TRIALS} fresh processes; retained = delta(heapUsed + external) after gc; heap=${med("heapMb")}MB external(incl. WASM memory)=${med("externalMb")}MB rss=${med("rssMb")}MB`,
      }),
    );
  }
}

function round(n: number, digits: number): number {
  const f = 10 ** digits;
  return Math.round(n * f) / f;
}

// ============================================================================
// Main
// ============================================================================

async function main(): Promise<void> {
  const m1Impl = arg("m1");
  if (m1Impl) {
    await m1Child(m1Impl as Impl);
    return;
  }
  if (!(globalThis as { gc?: unknown }).gc) {
    throw new Error("run with --expose-gc (needed for M1)");
  }

  console.log(
    `Unified benchmark: node ${process.version}, time=${TIME_MS}ms warmup=${WARMUP_MS}ms, ` +
      `evaluator ${implVersion("evaluator")}, flagd-core ${implVersion("flagd-core")}`,
  );

  const rows: Row[] = [];
  const adapters = {} as Record<Impl, Adapter>;
  for (const impl of IMPLS) {
    adapters[impl] = await makeAdapter(impl);
    adapters[impl].load(FLAGS_JSON);
  }

  console.log("\nU1–U5 (setup assertions):");
  await runEvalScenarios(adapters, rows);
  console.log("\nBulk ...");
  await runBulk(rows);
  console.log("\nL1 ...");
  await runL1(rows);
  console.log("M1 ...");
  runM1(rows);

  console.table(
    rows.map((r) => ({
      scenario: r.scenario,
      impl: r.impl,
      "ns/op": r.ns_per_op,
      "ops/s": r.ops_per_sec,
      "B/op": r.bytes_per_op,
      ms: r.ms,
      mb: r.mb,
    })),
  );

  const out = OUT ?? resolve(__dirname, `../../benchmarks/results/js-${VARIANT}.json`);
  mkdirSync(dirname(out), { recursive: true });
  writeFileSync(out, JSON.stringify(rows, null, 2) + "\n");
  console.log(`\nwrote ${out} (sink=${sink})`);
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});

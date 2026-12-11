#!/usr/bin/env bash
# Runs the unified cross-language benchmark suite (benchmarks/shared/SPEC.md) for .NET:
# this repo's Wasmtime-based evaluator (stateful mode as "evaluator", the default compile-cache
# mode as "evaluator-cache") vs the published OpenFeature.Providers.Flagd.Core (NuGet), and writes benchmarks/results/dotnet-<variant>.json.
#
# Usage: benchmarks/run-dotnet.sh [variant] [extra BenchmarkDotNet args...]
#   variant defaults to "current". Extra args are passed to BenchmarkDotNet, e.g.
#   `benchmarks/run-dotnet.sh smoke --job dry` for a fast sanity run.
#   Requires the .NET 8 SDK, cargo (wasm32-unknown-unknown target), python3. With mise:
#   `mise exec -- benchmarks/run-dotnet.sh`.
#
# Production settings: BenchmarkDotNet default job (auto warmup/iteration counts) for U1–U7 and L1.
# M1 runs once per implementation, each in a fresh process (see UnifiedFixture.RunM1); for the
# compile cache also the worst case "evaluator-cache-worst" (all 10k flags compiled on every pool
# instance) and the per-call miss vs hit latency (UnifiedFixture.RunMiss, scenario "MISS").
set -euo pipefail

VARIANT="${1:-current}"
shift || true

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DOTNET_DIR="$ROOT/dotnet"
PROJ="$DOTNET_DIR/benchmarks/FlagdEvaluator.Benchmarks"
OUT_DIR="$ROOT/benchmarks/results"
OUT="$OUT_DIR/dotnet-$VARIANT.json"
ARTIFACTS="$(mktemp -d "${TMPDIR:-/tmp}/bdn-unified.XXXXXX")"
trap 'rm -rf "$ARTIFACTS"' EXIT
mkdir -p "$OUT_DIR"

# Build the WASM module (gitignored) and the benchmark project.
make -C "$DOTNET_DIR" wasm
dotnet build "$PROJ/FlagdEvaluator.Benchmarks.csproj" -c Release --nologo -v q
DLL="$PROJ/bin/Release/net8.0/FlagdEvaluator.Benchmarks.dll"

# Correctness gate: both implementations must return the expected values (and agree).
dotnet "$DLL" --verify
VERSIONS="$(dotnet "$DLL" --versions)"

# U1–U7 + L1 via BenchmarkDotNet with the JSON exporter.
(cd "$PROJ" && dotnet "$DLL" \
  --filter '*ComparisonBenchmarks*' '*ComparisonLoadBenchmarks*' \
  --exporters json --artifacts "$ARTIFACTS" "$@")

# M1: fresh process per implementation.
M1_EV="$(dotnet "$DLL" --m1 evaluator)"
M1_EV_CACHE="$(dotnet "$DLL" --m1 evaluator-cache)"
M1_EV_CACHE_WORST="$(dotnet "$DLL" --m1 evaluator-cache-worst)"
M1_CORE="$(dotnet "$DLL" --m1 flagd-core)"
MISS="$(dotnet "$DLL" --miss)"

python3 - "$ARTIFACTS/results" "$OUT" "$VERSIONS" "$M1_EV" "$M1_EV_CACHE" "$M1_EV_CACHE_WORST" "$M1_CORE" "$MISS" <<'PY'
import glob, json, os, sys

results_dir, out, versions, m1_ev, m1_ev_cache, m1_ev_cache_worst, m1_core, miss = sys.argv[1:]
versions = json.loads(versions)
miss = json.loads(miss)
m1 = {"evaluator": json.loads(m1_ev), "evaluator-cache": json.loads(m1_ev_cache),
      "evaluator-cache-worst": json.loads(m1_ev_cache_worst), "flagd-core": json.loads(m1_core)}

IMPL = {"Evaluator": "evaluator", "EvaluatorCache": "evaluator-cache", "FlagdCore": "flagd-core"}
VERSION = {"evaluator": versions["evaluator"], "evaluator-cache": versions["evaluator"],
           "evaluator-cache-worst": versions["evaluator"], "flagd-core": versions["flagd_core"]}
THREADS = {"U6": 4, "U7": 16}

benchmarks, runtime_version = [], versions["runtime"]
files = sorted(glob.glob(os.path.join(results_dir, "*-report-full-compressed.json")))
if not files:
    sys.exit(f"no BenchmarkDotNet JSON reports in {results_dir}")
for f in files:
    data = json.load(open(f))
    runtime_version = data.get("HostEnvironmentInfo", {}).get("RuntimeVersion") or runtime_version
    benchmarks += data["Benchmarks"]

def base(impl):
    return {"lang": "dotnet", "impl": impl, "impl_version": VERSION[impl],
            "runtime": "wasmtime-dotnet (Wasmtime NuGet)" if impl.startswith("evaluator") else ".NET CLR",
            "runtime_version": runtime_version}

def row(impl, scenario, threads=None, ns=None, ops=None, bpo=None, ms=None, mb=None, notes=None):
    return {**base(impl), "scenario": scenario, "threads": threads, "ns_per_op": ns,
            "ops_per_sec": ops, "bytes_per_op": bpo, "ms": ms, "mb": mb, "notes": notes}

rows = []
for b in benchmarks:
    scenario, _, impl_key = b["Method"].partition("_")
    impl = IMPL[impl_key]
    stats = b.get("Statistics") or {}
    mean = stats.get("Mean")
    bpo = (b.get("Memory") or {}).get("BytesAllocatedPerOperation")
    if mean is None:
        rows.append(row(impl, scenario, notes="benchmark produced no measurement"))
        continue
    if scenario == "L1":
        rows.append(row(impl, "L1", ms=mean / 1e6, bpo=bpo,
                        notes="UpdateState/SetConfigurations of 1,000 generated flags on an initialized "
                              "instance; bytes_per_op = bytes allocated per load"
                              + ("; evaluator loads on one loader instance, then refreshes the pool (min 2, max ProcessorCount)"
                                 if impl == "evaluator" else "")
                              + ("; evaluator-cache parses once on one instance, instances compile lazily"
                                 if impl == "evaluator-cache" else "")))
    elif scenario in THREADS:
        n = THREADS[scenario]
        rows.append(row(impl, scenario, threads=n, ns=mean, ops=1e9 / mean, bpo=bpo,
                        notes=f"{n} thread-pool tasks x 1000 evals per invocation, OperationsPerInvoke={n * 1000}; "
                              f"ns_per_op = wall-clock / total evals (1/aggregate throughput), "
                              f"per-thread latency ~= ns_per_op*{n}"))
    else:
        rows.append(row(impl, scenario, threads=1, ns=mean, ops=1e9 / mean, bpo=bpo))

for impl, m in m1.items():
    note = (f"mb = managed heap delta via GC.GetTotalMemory(true) after loading {m['flags']} flags; "
            f"RSS delta = {m['rss_bytes'] / 1e6:.1f} MB")
    if impl.startswith("evaluator"):
        note += (f"; WASM linear memory is native (not GC heap), so heap delta excludes it — "
                 f"RSS delta covers the {m['pool_size']} pooled WASM instances live at measurement (pool min 2, max ProcessorCount)")
    if impl == "evaluator-cache-worst":
        note += "; worst case: every targeting flag evaluated (compiled) on every pool instance"
    rows.append(row(impl, "M1", mb=m["heap_bytes"] / 1e6, notes=note))

rows.append(row("evaluator-cache", "MISS", threads=1, ns=miss["miss_ns"], ops=1e9 / miss["miss_ns"],
                notes=f"compile-cache miss (eval_cached_bin miss + eval_compile_bin of the payload + evaluate), "
                      f"mean over {miss['flags']} distinct targeting flags, SMALL context, pool size 1, "
                      f"best of {miss['rounds']} rounds; hit on the same flags = {miss['hit_ns']:.0f} ns"))

order = {s: i for i, s in enumerate(["U1", "U2", "U3", "U4", "U5", "U6", "U7", "L1", "M1", "MISS"])}
rows.sort(key=lambda r: (order.get(r["scenario"], 99), r["impl"]))
json.dump(rows, open(out, "w"), indent=2)
print(f"wrote {out} ({len(rows)} rows)")
for r in rows:
    val = r["ns_per_op"] and f"{r['ns_per_op']:.1f} ns/op" or r["ms"] and f"{r['ms']:.2f} ms" \
        or r["mb"] is not None and f"{r['mb']:.2f} MB" or "n/a"
    print(f"  {r['scenario']:<4} {r['impl']:<21} {val:>16}  bytes/op={r['bytes_per_op']}")
PY

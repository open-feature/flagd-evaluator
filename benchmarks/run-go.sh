#!/usr/bin/env bash
# Unified comparison benchmark (benchmarks/shared/SPEC.md) for Go:
# flagd-evaluator (wazero WASM, ../go) vs published github.com/open-feature/flagd/core.
#
# Usage: benchmarks/run-go.sh [variant]          (variant defaults to "current")
# Writes benchmarks/results/go-<variant>.json.
#
# Env overrides (for smoke runs only; defaults are the production settings):
#   BENCHTIME (default 2s)   COUNT (default 5)   M1_COUNT (default 5)
#   e.g. BENCHTIME=100x COUNT=1 M1_COUNT=1 benchmarks/run-go.sh smoke
set -euo pipefail

VARIANT="${1:-current}"
BENCHTIME="${BENCHTIME:-2s}"
COUNT="${COUNT:-5}"
M1_COUNT="${M1_COUNT:-5}"

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BENCH_DIR="$ROOT/benchmarks/go"
RESULTS_DIR="$ROOT/benchmarks/results"
OUT="$RESULTS_DIR/go-$VARIANT.json"
mkdir -p "$RESULTS_DIR"

GO=(go)
if ! command -v go >/dev/null 2>&1 && command -v mise >/dev/null 2>&1; then
  GO=(mise exec -- go)
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

cd "$BENCH_DIR"
GO_VERSION="$("${GO[@]}" env GOVERSION)"
CORE_VERSION="$("${GO[@]}" list -m -f '{{.Version}}' github.com/open-feature/flagd/core)"
WAZERO_VERSION="$("${GO[@]}" list -m -f '{{.Version}}' github.com/tetratelabs/wazero)"
EVAL_VERSION="git-$(git -C "$ROOT" rev-parse --short HEAD)$(git -C "$ROOT" diff --quiet HEAD -- go src 2>/dev/null || echo '-dirty')"

echo ">> building test binary ($GO_VERSION, flagd/core $CORE_VERSION, wazero $WAZERO_VERSION)"
"${GO[@]}" test -c -o "$WORK/unified.test" .

# Correctness: expected values per scenario + cross-implementation agreement.
# Recorded in the result notes; a failure is reported but does not abort the run.
echo ">> correctness check"
if "$WORK/unified.test" -test.run '^TestExpectedValues$' -test.v -test.count 1 >"$WORK/expected.txt" 2>&1; then
  echo "   all expected values match and implementations agree"
else
  echo "   CORRECTNESS ISSUES (see notes in $OUT):"
  grep -E 'CORRECTNESS|FAIL' "$WORK/expected.txt" | sed 's/^/   /' || true
fi

echo ">> U1-U7, L1 (benchtime=$BENCHTIME count=$COUNT)"
"$WORK/unified.test" -test.run '^$' -test.bench '^Benchmark(U[1-7]|L1)$' \
  -test.benchmem -test.benchtime "$BENCHTIME" -test.count "$COUNT" | tee "$WORK/bench.txt"

# M1 in a fresh process per sample and implementation, so RSS / heap deltas
# are not polluted by earlier benchmarks or earlier samples.
echo ">> M1 ($M1_COUNT fresh processes per implementation)"
for impl in evaluator evaluator-cache flagd-core; do
  for _ in $(seq "$M1_COUNT"); do
    "$WORK/unified.test" -test.run '^$' -test.bench "^BenchmarkM1\$/^${impl}\$" \
      -test.benchtime 1x -test.count 1 | tee -a "$WORK/bench.txt"
  done
done

python3 - "$WORK/bench.txt" "$WORK/expected.txt" "$OUT" \
  "$GO_VERSION" "$CORE_VERSION" "$WAZERO_VERSION" "$EVAL_VERSION" <<'PY'
import json, re, statistics, sys
bench_txt, expected_txt, out, go_ver, core_ver, wazero_ver, eval_ver = sys.argv[1:]

THREADS = {"U6": 4, "U7": 16}
samples = {}  # (scenario, impl) -> unit -> [values]
line_re = re.compile(r"^Benchmark(\w+)/([\w-]+?)(?:-\d+)?\s+(\d+)\s+(.*)$")
for line in open(bench_txt):
    m = line_re.match(line.strip())
    if not m:
        continue
    scenario, impl, _n, rest = m.groups()
    parts = rest.split()
    metrics = samples.setdefault((scenario, impl), {})
    for val, unit in zip(parts[0::2], parts[1::2]):
        metrics.setdefault(unit, []).append(float(val))

# Correctness log lines: "U4 evaluator  ab-test -> treatment"
values = {}
for line in open(expected_txt):
    m = re.search(r"\b(U\d) (\S+)\s+(\S+)\s+-> (\S+)", line)
    if m:
        values.setdefault(m.group(1), {})[m.group(2)] = m.group(4)
problems = [l.strip() for l in open(expected_txt) if "CORRECTNESS" in l]

def mean(metrics, unit):
    v = metrics.get(unit)
    return statistics.fmean(v) if v else None

rows = []
for (scenario, impl), metrics in sorted(samples.items()):
    ns = mean(metrics, "ns/op")
    n_samples = len(metrics.get("ns/op", []))
    notes = [f"mean of {n_samples} samples"]
    version = core_ver if impl == "flagd-core" else eval_ver
    if impl.startswith("evaluator"):
        notes.append(f"wazero {wazero_ver}, pool min 2 / max GOMAXPROCS, permissive validation, EvaluateFlag")
        if impl == "evaluator-cache":
            notes.append("WithCompileCache")
    else:
        notes.append("store.NewFlags+evaluator.NewJSON, SetState/Resolve<T>Value as in go-sdk-contrib in_process")
    row = {
        "lang": "go", "impl": impl, "impl_version": version,
        "runtime": "go", "runtime_version": go_ver,
        "scenario": scenario, "threads": THREADS.get(scenario, 1),
        "ns_per_op": None, "ops_per_sec": None, "bytes_per_op": None,
        "ms": None, "mb": None, "notes": None,
    }
    if scenario.startswith("U"):
        row["ns_per_op"] = ns
        row["ops_per_sec"] = 1e9 / ns if ns else None
        row["bytes_per_op"] = mean(metrics, "B/op")
        a = mean(metrics, "allocs/op")
        if a is not None:
            notes.append(f"allocs/op={a:g}")
        if scenario in THREADS:
            notes.append(f"exactly {THREADS[scenario]} goroutines, b.N split statically; ns/op = wall/total ops")
        v = values.get(scenario, {}).get(impl)
        if v is not None:
            notes.append(f"value={v}")
    elif scenario == "L1":
        row["ms"] = mean(metrics, "ms/load")
        row["bytes_per_op"] = mean(metrics, "B/op")
        notes.append("reload of 1000 generated flags into a live instance")
        if impl == "evaluator":
            notes.append("loads on one loader instance, then refreshes the pool (min 2, max GOMAXPROCS); wall time")
    elif scenario == "M1":
        row["mb"] = mean(metrics, "MB-heap")
        notes.append("mb = Go HeapAlloc delta after GC (construct + load 10000 flags)")
        for unit in ("MB-inuse", "MB-rss", "MB-empty-heap"):
            m_ = mean(metrics, unit)
            if m_ is not None:
                notes.append(f"{unit}={m_:.2f}")
    for p in problems:
        if f" {scenario}" in p and (impl in p or "disagree" in p):
            notes.append(p)
    row["notes"] = "; ".join(notes)
    rows.append(row)

with open(out, "w") as f:
    json.dump(rows, f, indent=2)
    f.write("\n")
print(f">> wrote {len(rows)} rows to {out}")
PY

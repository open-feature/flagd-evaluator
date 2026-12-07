#!/usr/bin/env bash
# Runs the unified cross-language benchmark suite (benchmarks/shared/SPEC.md) for the
# native Rust core and writes benchmarks/results/rust-<variant>.json.
#
# Usage: benchmarks/run-rust.sh [variant] [extra criterion args...]
#   variant defaults to "current". Extra args are passed to criterion, e.g.
#   `benchmarks/run-rust.sh smoke --quick` for a fast sanity run.
#
# Production settings: criterion defaults (3s warmup, 5s measurement, 100 samples)
# with --measurement-time 10 for the evaluation scenarios.
set -euo pipefail

VARIANT="${1:-current}"
shift || true

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

TARGET_DIR="$(cargo metadata --format-version 1 --no-deps | jq -r .target_directory)"
CRITERION_DIR="$TARGET_DIR/criterion"
EXTRA="$CRITERION_DIR/unified-extra.json"
OUT_DIR="$ROOT/benchmarks/results"
OUT="$OUT_DIR/rust-$VARIANT.json"
mkdir -p "$OUT_DIR"

# Drop stale estimates so a filtered/partial run cannot report old numbers.
rm -rf "$CRITERION_DIR/unified" "$EXTRA"

if [ "$#" -eq 0 ]; then
  set -- --measurement-time 10
fi
UNIFIED_EXTRA_OUT="$EXTRA" cargo bench --bench unified -- --noplot "$@"

IMPL_VERSION="$(cargo metadata --format-version 1 --no-deps \
  | jq -r '.packages[] | select(.name=="flagd-evaluator") | .version')+$(git rev-parse --short HEAD 2>/dev/null || echo unknown)"
RUSTC_VERSION="$(rustc --version | awk '{print $2}')"

python3 - "$CRITERION_DIR" "$EXTRA" "$OUT" "$IMPL_VERSION" "$RUSTC_VERSION" <<'PY'
import json, os, sys

crit_dir, extra_path, out, impl_version, rustc = sys.argv[1:]
extra = json.load(open(extra_path))

def mean_ns(sid):
    p = os.path.join(crit_dir, "unified", sid, "new", "estimates.json")
    if not os.path.exists(p):
        return None
    return json.load(open(p))["mean"]["point_estimate"]

base = {
    "lang": "rust",
    "impl": "evaluator",
    "impl_version": impl_version,
    "runtime": "rustc (native, no WASM)",
    "runtime_version": rustc,
}

def row(scenario, threads=None, ns=None, ops=None, bpo=None, ms=None, mb=None, notes=None):
    return {**base, "scenario": scenario, "threads": threads, "ns_per_op": ns,
            "ops_per_sec": ops, "bytes_per_op": bpo, "ms": ms, "mb": mb, "notes": notes}

rows = []
for sid in ["U1", "U2", "U3", "U4", "U5", "U6", "U7"]:
    ns = mean_ns(sid)
    e = extra.get(sid, {})
    threads = e.get("threads", 1)
    notes = "FlagEvaluator::evaluate_flag; owned context clone per op included"
    if threads > 1:
        ops = threads * 1e9 / ns if ns else None
        notes += f"; one evaluator per thread ({threads} threads, std::thread::scope); ns_per_op = per-thread wall time / op, ops_per_sec = aggregate; bytes_per_op measured single-threaded"
    else:
        ops = 1e9 / ns if ns else None
    if sid == "U4":
        notes += f"; value={e.get('value')}"
    rows.append(row(sid, threads, ns, ops, e.get("bytes_per_op"), notes=notes))

l1 = mean_ns("L1")
rows.append(row("L1", 1, ms=l1 / 1e6 if l1 else None,
                notes="update_state(1,000 generated flags, Strict validation) into a fresh evaluator"))
m1 = extra.get("M1", {})
rows.append(row("M1", mb=m1.get("mb"),
                notes="counting global allocator: live heap bytes retained by update_state(10,000 generated flags); MB = 2^20 bytes"))

json.dump(rows, open(out, "w"), indent=2)
print(f"wrote {out}")
for r in rows:
    print(f"  {r['scenario']:3} threads={r['threads']} ns/op={r['ns_per_op']} ops/s={r['ops_per_sec']} B/op={r['bytes_per_op']} ms={r['ms']} mb={r['mb']}")
PY

#!/usr/bin/env bash
# Unified comparison benchmark for Python (see benchmarks/shared/SPEC.md).
#
# Usage: benchmarks/run-python.sh [variant]        (variant defaults to "current")
#   BENCH_SMOKE=1  short sanity run (few rounds, small batches); NOT for published numbers
#   UV_PYTHON=3.14 pick another interpreter for the venv (default: uv's choice for python/)
#
# Writes benchmarks/results/python-<variant>.json. Compares:
#   evaluator       PyO3 native bindings (release-py profile via maturin develop)
#   evaluator-wasm  wasmtime-py + flagd_evaluator.wasm/flagd_validator.wasm (informative extra column)
#   flagd-core      PyPI openfeature-flagd-core (version pinned in python/uv.lock)
set -euo pipefail

VARIANT="${1:-current}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PY_DIR="$ROOT/python"
RESULTS="$ROOT/benchmarks/results"
mkdir -p "$RESULTS"

echo "==> building WASM modules"
"$ROOT/scripts/build-wasm.sh"
# The WASM wrapper needs both modules: Strict (its default) compiles the validator at construction.
cp "$ROOT/target/wasm32-unknown-unknown/release/flagd_evaluator.wasm" \
   "$ROOT/target/wasm32-unknown-unknown/release/flagd_validator.wasm" "$PY_DIR/flagd_evaluator_wasm/"

echo "==> syncing venv and building release extension"
cd "$PY_DIR"
uv sync --group dev --group bench
# `uv run` would re-sync and replace the release build with a debug one, so call the venv directly.
.venv/bin/maturin develop  # profile release-py from pyproject.toml (do not pass --release: it overrides it)

export PYTHONPATH="$PY_DIR"
FLAGD_EVALUATOR_GIT_SHA="$(git -C "$ROOT" rev-parse --short HEAD)"
export FLAGD_EVALUATOR_GIT_SHA

BENCH_JSON="$RESULTS/python-$VARIANT.pytest-benchmark.json"
PYTEST_ARGS=(benchmarks/unified/test_unified.py --benchmark-only --benchmark-json="$BENCH_JSON"
  --benchmark-columns=mean,stddev,ops,rounds --benchmark-sort=name -p no:cacheprovider -q)
if [[ "${BENCH_SMOKE:-0}" == "1" ]]; then
  PYTEST_ARGS+=(--benchmark-max-time=0.05 --benchmark-min-rounds=3)
else
  PYTEST_ARGS+=(--benchmark-warmup=on)   # otherwise pytest-benchmark defaults
fi

echo "==> timing (pytest-benchmark)"
.venv/bin/python -m pytest "${PYTEST_ARGS[@]}"

echo "==> bytes/op + M1, assembling results"
.venv/bin/python benchmarks/unified/collect.py --bench-json "$BENCH_JSON" \
  --out "$RESULTS/python-$VARIANT.json"

#!/usr/bin/env bash
# Unified comparison benchmark for JS/TS (see benchmarks/shared/SPEC.md).
# Compares the WASM evaluator (js/) against the published @openfeature/flagd-core.
#
# Usage: benchmarks/run-js.sh [variant]   (default variant: "current")
# Output: benchmarks/results/js-<variant>.json
# Extra args after the variant are passed to the harness (e.g. --time 100 for a smoke run).
set -euo pipefail

VARIANT="${1:-current}"
shift || true

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$ROOT/benchmarks/results/js-$VARIANT.json"

cd "$ROOT/js"
[ -d node_modules ] || npm ci
make wasm   # flagd_evaluator.wasm is gitignored; always rebuild from this checkout

FLAGD_EVALUATOR_GIT_SHA="$(git -C "$ROOT" rev-parse --short HEAD)$(git -C "$ROOT" diff --quiet HEAD || echo -dirty)" \
  node --expose-gc --import tsx benchmarks/unified.bench.ts \
    --time 2000 --warmup 500 --m1-trials 3 \
    --variant "$VARIANT" --out "$OUT" "$@"

#!/usr/bin/env bash
# Fail when the committed WASM binaries are not the build of this checkout.
#
# Usage: scripts/check-wasm-staleness.sh [built.wasm]
# The argument defaults to the output of scripts/build-wasm.sh. flagd_evaluator.wasm
# and go/flagd_evaluator.wasm are committed and must both equal it; the other
# language directories git-ignore their copies, which are checked only if present.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
BUILT="${1:-$ROOT/target/wasm32-unknown-unknown/release/flagd_evaluator.wasm}"

if [ ! -f "$BUILT" ]; then
    echo "::error::No built module at $BUILT; run ./scripts/build-wasm.sh first."
    exit 1
fi

cd "$ROOT"
BUILT_HASH=$(sha256sum "$BUILT" | awk '{print $1}')
echo "Built: $BUILT_HASH"
STALE=0

check() { # path, required
    if [ ! -f "$1" ]; then
        if [ "$2" = required ]; then
            echo "::error file=$1::$1 is missing; it must be committed."
            STALE=1
        fi
        return
    fi
    local hash
    hash=$(sha256sum "$1" | awk '{print $1}')
    if [ "$hash" != "$BUILT_HASH" ]; then
        echo "::error file=$1::$1 ($hash) does not match the WASM built from this commit."
        STALE=1
    else
        echo "$1 is up to date."
    fi
}

check flagd_evaluator.wasm required
check go/flagd_evaluator.wasm required
check dotnet/src/FlagdEvaluator/flagd_evaluator.wasm optional
check js/flagd_evaluator.wasm optional
check python/flagd_evaluator_wasm/flagd_evaluator.wasm optional

if [ "$STALE" -eq 1 ]; then
    echo ""
    echo "Rebuild with the toolchain pinned in rust-toolchain.toml and commit both copies:"
    echo "  ./scripts/build-wasm.sh"
    echo "  cp target/wasm32-unknown-unknown/release/flagd_evaluator.wasm flagd_evaluator.wasm"
    echo "  cp target/wasm32-unknown-unknown/release/flagd_evaluator.wasm go/flagd_evaluator.wasm"
    exit 1
fi

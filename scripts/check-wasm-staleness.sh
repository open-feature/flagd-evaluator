#!/usr/bin/env bash
# Fail when the committed WASM binaries are not the build of this checkout.
#
# Usage: scripts/check-wasm-staleness.sh [built.wasm]
# The argument defaults to the output of scripts/build-wasm.sh. flagd_evaluator.wasm
# and go/flagd_evaluator.wasm are committed and must both equal it. The other
# language directories git-ignore their copies; a stale one is only a warning.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
BUILT="${1:-$ROOT/target/wasm32-unknown-unknown/release/flagd_evaluator.wasm}"

if [ ! -f "$BUILT" ]; then
    echo "::error::No built module at $BUILT; run ./scripts/build-wasm.sh first."
    exit 1
fi

cd "$ROOT"

# Hashes are for display only; the comparison is cmp, which every system has.
hash_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        echo "sha256 unavailable"
    fi
}

echo "Built: $(hash_of "$BUILT")"
STALE=0
STALE_LOCAL=()

check_committed() {
    if [ ! -f "$1" ]; then
        echo "::error file=$1::$1 is missing; it must be committed."
        STALE=1
    elif ! cmp -s "$1" "$BUILT"; then
        echo "::error file=$1::$1 ($(hash_of "$1")) does not match the WASM built from this commit."
        STALE=1
    else
        echo "$1 is up to date."
    fi
}

# Git-ignored copies never reach CI, so a stale one is a warning, not a failure.
check_local() {
    [ -f "$1" ] || return 0
    if ! cmp -s "$1" "$BUILT"; then
        echo "::warning file=$1::$1 ($(hash_of "$1")) is a stale local copy (git-ignored, not checked by CI)."
        STALE_LOCAL+=("$1")
    else
        echo "$1 is up to date."
    fi
}

check_committed flagd_evaluator.wasm
check_committed go/flagd_evaluator.wasm
check_local dotnet/src/FlagdEvaluator/flagd_evaluator.wasm
check_local js/flagd_evaluator.wasm
check_local python/flagd_evaluator_wasm/flagd_evaluator.wasm

if [ "${#STALE_LOCAL[@]}" -gt 0 ]; then
    echo ""
    echo "Stale local copies only affect local test runs of that wrapper. Re-copy or delete them:"
    for copy in "${STALE_LOCAL[@]}"; do
        echo "  cp \"$BUILT\" $copy"
    done
fi

if [ "$STALE" -eq 1 ]; then
    echo ""
    echo "Rebuild with the toolchain pinned in rust-toolchain.toml and commit both copies:"
    echo "  ./scripts/build-wasm.sh"
    echo "  cp target/wasm32-unknown-unknown/release/flagd_evaluator.wasm flagd_evaluator.wasm"
    echo "  cp target/wasm32-unknown-unknown/release/flagd_evaluator.wasm go/flagd_evaluator.wasm"
    exit 1
fi

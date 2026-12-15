#!/usr/bin/env bash
# Fail when the committed WASM binaries are not the build of this checkout.
#
# Usage: scripts/check-wasm-staleness.sh [built-dir]
# built-dir holds the two modules of one scripts/build-wasm.sh run,
# flagd_evaluator.wasm and flagd_validator.wasm; it defaults to that script's
# output directory. Each module is committed at the root and in go/, and all
# four copies must equal the build, so the two modules always come from the
# same build (#348). The other language directories git-ignore their copies;
# a stale one is only a warning.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
BUILT_DIR="${1:-$ROOT/target/wasm32-unknown-unknown/release}"
MODULES=(flagd_evaluator.wasm flagd_validator.wasm)

for module in "${MODULES[@]}"; do
    if [ ! -f "$BUILT_DIR/$module" ]; then
        echo "::error::No built module at $BUILT_DIR/$module; run ./scripts/build-wasm.sh first."
        exit 1
    fi
done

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

STALE=0
STALE_LOCAL=()

# check_committed and check_local compare $1 with $BUILT, the module of the
# same name.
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

for module in "${MODULES[@]}"; do
    BUILT="$BUILT_DIR/$module"
    echo "Built $module: $(hash_of "$BUILT")"
    check_committed "$module"
    check_committed "go/$module"
    check_local "dotnet/src/FlagdEvaluator/$module"
    check_local "js/$module"
    check_local "python/flagd_evaluator_wasm/$module"
done

if [ "${#STALE_LOCAL[@]}" -gt 0 ]; then
    echo ""
    echo "Stale local copies only affect local test runs of that wrapper. Re-copy or delete them:"
    for copy in "${STALE_LOCAL[@]}"; do
        echo "  cp \"$BUILT_DIR/$(basename "$copy")\" $copy"
    done
fi

if [ "$STALE" -eq 1 ]; then
    echo ""
    echo "Rebuild with the toolchain pinned in rust-toolchain.toml and commit all four copies:"
    echo "  just build-wasm"
    echo "or:"
    echo "  ./scripts/build-wasm.sh"
    for module in "${MODULES[@]}"; do
        echo "  cp target/wasm32-unknown-unknown/release/$module $module"
        echo "  cp target/wasm32-unknown-unknown/release/$module go/$module"
    done
    exit 1
fi

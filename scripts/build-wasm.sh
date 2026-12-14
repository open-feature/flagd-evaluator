#!/usr/bin/env bash
# Build the two WASM modules reproducibly, in one run (#348):
#
#   target/wasm32-unknown-unknown/release/flagd_evaluator.wasm  evaluation (feature `evaluator`)
#   target/wasm32-unknown-unknown/release/flagd_validator.wasm  schema validation only (`validation`)
#
# Both are this crate, built with one Cargo feature each. Cargo writes either
# build to flagd_evaluator.wasm, so the validator is built first and copied
# to its name, and the evaluator build leaves its own module in place.
#
# Panic locations embed the source path of every dependency. Without remapping,
# that is the absolute $CARGO_HOME of the building machine (/home/<user>/.cargo
# locally, /home/runner/.cargo in CI), so builds of one commit differ between
# machines and leak the builder's home directory. This script remaps those
# prefixes to fixed ones with the stable --remap-path-prefix flag.
#
# The flags go through `cargo --config`, whose arrays are appended to the
# target rustflags in .cargo/config.toml (-simd128, getrandom backend). Setting
# RUSTFLAGS instead would replace those flags.
#
# Extra arguments are passed to both cargo builds.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
CARGO_HOME_DIR="${CARGO_HOME:-$HOME/.cargo}"
if [ -d "$CARGO_HOME_DIR" ]; then CARGO_HOME_DIR="$(cd "$CARGO_HOME_DIR" && pwd -P)"; fi

# With several matching prefixes, rustc applies the last one, so $CARGO_HOME
# wins should it live inside the checkout.
REMAP="target.wasm32-unknown-unknown.rustflags=[\"--remap-path-prefix=${ROOT}=/build\", \"--remap-path-prefix=${CARGO_HOME_DIR}=/cargo\"]"

OUT="$ROOT/target/wasm32-unknown-unknown/release"

cd "$ROOT"
build() {
    cargo build --target wasm32-unknown-unknown --release --lib \
        --config "$REMAP" --no-default-features --features "$1" "${@:2}"
}
build validation "$@"
cp "$OUT/flagd_evaluator.wasm" "$OUT/flagd_validator.wasm"
build evaluator "$@"

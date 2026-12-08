#!/usr/bin/env bash
# Build target/wasm32-unknown-unknown/release/flagd_evaluator.wasm reproducibly.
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
# Extra arguments are passed to cargo build.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
CARGO_HOME_DIR="${CARGO_HOME:-$HOME/.cargo}"
if [ -d "$CARGO_HOME_DIR" ]; then CARGO_HOME_DIR="$(cd "$CARGO_HOME_DIR" && pwd -P)"; fi

# With several matching prefixes, rustc applies the last one, so $CARGO_HOME
# wins should it live inside the checkout.
REMAP="target.wasm32-unknown-unknown.rustflags=[\"--remap-path-prefix=${ROOT}=/build\", \"--remap-path-prefix=${CARGO_HOME_DIR}=/cargo\"]"

cd "$ROOT"
exec cargo build --target wasm32-unknown-unknown --no-default-features --release --lib \
    --config "$REMAP" "$@"

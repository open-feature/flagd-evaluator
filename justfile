# One entry point for building, testing, linting and formatting every language.
# Install just (https://github.com/casey/just), then `just` lists the recipes.
#
# CI calls the tools directly; the recipes mirror the CI commands. Every recipe
# runs from the repository root.

set shell := ["bash", "-euo", "pipefail", "-c"]

wasm_out := "target/wasm32-unknown-unknown/release"
wasm_modules := "flagd_evaluator.wasm flagd_validator.wasm"

# List the recipes.
default:
    @just --list

# Dev build of the Rust crates.
build:
    cargo build

# Reproducible build of both WASM modules (evaluator and validator), copied to the root and go/ (run after Rust changes).
build-wasm:
    ./scripts/build-wasm.sh
    for m in {{wasm_modules}}; do cp {{wasm_out}}/$m $m; cp {{wasm_out}}/$m go/$m; done

# Fail when the committed WASM binaries are not the build of this checkout.
check-wasm:
    ./scripts/check-wasm-staleness.sh

# build-wasm, plus the git-ignored copies the JS, .NET and Python wrappers read.
[private]
wasm-local: build-wasm
    mkdir -p python/flagd_evaluator_wasm
    for m in {{wasm_modules}}; do for d in js dotnet/src/FlagdEvaluator python/flagd_evaluator_wasm; do cp {{wasm_out}}/$m $d/$m; done; done

# Note: the test-* recipes that need the WASM module rebuild it and overwrite the committed
# modules at the root and in go/, so `git status` shows them modified after an
# uncommitted Rust edit.

# Every test suite.
test: test-rust test-rust-stack test-go test-js test-dotnet test-java test-python test-python-wasm

# Rust: unit, integration, golden and doc tests (needs the testbed submodule).
test-rust:
    cargo test -- --test-threads=1

# Rust: the native stack test (release only; an overflow aborts the process, so it runs alone, #313).
test-rust-stack:
    cargo test --release --lib validates_within_one_mib_of_stack

# Go (the latency tests are skipped, as in CI). Needs the testbed submodule for the golden tests.
test-go:
    cd go && go test -short -count=1 ./...

# Install the JavaScript dependencies when they are missing.
[private]
js-deps:
    cd js && { [ -d node_modules ] || npm ci; }

# JavaScript: type check and vitest.
test-js: wasm-local js-deps
    cd js && npx tsc --noEmit
    cd js && npx vitest run

# .NET.
test-dotnet: wasm-local
    cd dotnet && dotnet test dotnet.sln -c Release

# Java: both artifacts (flagd-evaluator-java-redline, flagd-evaluator-java-bytecode). Maven builds
# the WASM itself unless it is already built (here it is).
test-java: build-wasm
    cd java && ./mvnw clean verify -Dexec.skip=true

# Java: one artifact only.
test-java-redline: build-wasm
    cd java && ./mvnw clean verify -Dexec.skip=true -pl redline -am

test-java-bytecode: build-wasm
    cd java && ./mvnw clean verify -Dexec.skip=true -pl bytecode -am

# Python: the native (PyO3) bindings.
test-python:
    cd python && uv sync --group dev
    cd python && .venv/bin/maturin develop
    cd python && .venv/bin/python -m mypy.stubtest flagd_evaluator --allowlist stubtest-allowlist.txt
    cd python && FLAGD_REQUIRE_NATIVE=1 .venv/bin/pytest tests/ -v --ignore=tests/test_wasm_evaluator.py

# Python: the WASM evaluator.
test-python-wasm: wasm-local
    cd python && uv sync --group dev --group wasm
    cd python && FLAGD_REQUIRE_WASM=1 .venv/bin/pytest tests/test_wasm_evaluator.py tests/test_validation_mode.py tests/test_incremental.py tests/test_golden_results.py tests/test_typed_golden.py tests/test_basic.py tests/test_flag_evaluation.py -v

# Lint: clippy (whole workspace), go vet (go, benchmarks/go, the conformance module), tsc.
lint: js-deps
    cargo clippy --workspace --all-targets -- -D warnings
    cargo clippy --lib --no-default-features --features evaluator -- -D warnings
    cargo clippy --lib --no-default-features --features validation -- -D warnings
    cd go && go vet ./...
    cd benchmarks/go && go vet ./...
    cd go/internal/conformance && go vet ./...
    cd js && npx tsc --noEmit

# Format in place: rustfmt, gofmt, dotnet format (whitespace).
fmt:
    cargo fmt --all
    gofmt -w go benchmarks/go
    dotnet format whitespace dotnet/dotnet.sln

# The same formatters in check mode.
fmt-check:
    cargo fmt --all -- --check
    unformatted="$(gofmt -l go benchmarks/go)"; if [ -n "$unformatted" ]; then echo "gofmt needed on:"; echo "$unformatted"; exit 1; fi
    dotnet format whitespace dotnet/dotnet.sln --verify-no-changes

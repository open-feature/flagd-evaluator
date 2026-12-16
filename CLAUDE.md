# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

flagd-evaluator is a **Rust-based feature flag evaluation engine** that replaces per-language JSON Logic implementations (json-logic-java, json-logic-utils, etc.) with a single core — one implementation, one test suite, consistent behavior everywhere. Thin wrapper libraries expose it via WASM runtimes (Java/Endive, Go/wazero, .NET/Wasmtime, JS/Node.js) or native bindings (Python/PyO3). The integration is chosen per language by benchmark — e.g., PyO3 native bindings beat WASM through wasmtime-py. See [BENCHMARKS.md](BENCHMARKS.md).

## Quick Reference

```bash
just                                                                     # list every recipe (one entry point for all languages, see CONTRIBUTING.md)
just build-wasm                                                          # reproducible build of both WASM modules (evaluator, validator), copied to both committed locations
just lint && just fmt                                                    # clippy, go vet, tsc; rustfmt, gofmt, dotnet format
just test-rust                                                           # also: test-go, test-js, test-dotnet, test-java (both Java artifacts; test-java-redline, test-java-bytecode), test-python (native bindings), test-python-wasm, test
cargo build                                                              # dev build
./scripts/build-wasm.sh                                                  # the WASM build alone (build-wasm also copies it)
cargo test                                                               # all Rust tests
cargo fmt --all && cargo clippy --workspace --all-targets -- -D warnings  # lint (required before commit)
```

## Architecture at a Glance

```
src/
├── lib.rs              # WASM exports, per-instance FlagEvaluator singleton
├── evaluator.rs        # FlagEvaluator: state, update_state, evaluation, BinaryPlan, context filtering
├── binary_result.rs    # Binary result code (i32) and variant table
├── compile_cache.rs    # Compile cache (prepare_flags, eval_cached_bin / eval_compile_bin)
├── memory.rs           # alloc/dealloc, ptr/len packing, string reading
├── limits.rs           # Size and depth limits
├── operators/          # Custom operators: fractional, sem_ver, starts_with, ends_with, resolve (+ cbor.rs for fractional hashing input)
├── model/              # Flag configuration data structures
├── types.rs            # EvaluationResult, ResolutionReason, ErrorCode
├── validation.rs       # JSON Schema validation (boon crate); the separate flagd_validator.wasm
└── yaml.rs             # YAML configuration support
```

**Key concepts:**
- **Two modules** — `flagd_evaluator.wasm` (feature `evaluator`, no schema validation) and `flagd_validator.wasm` (feature `validation`: `validate_flags`), one build; hosts validate with the second (Strict: what the load loaded, before publishing it, the reduced config of an incremental load via `take_load_reduced`; Permissive: in the background; Off: never loaded)
- **No imports** — The module imports no host functions; the host passes the Unix time as the `timestamp` argument of the evaluation exports
- **Binary results** — Evaluation exports return one `i32` code that the host rebuilds with the variant table; JSON-returning exports return a packed u64 (pointer upper 32 bits, length lower 32 bits)
- **Host-side answers** — Static, disabled and unknown flags are answered by the wrappers without WASM; the host sends only each flag's `requiredContextKeys`
- **Context enrichment** — The core adds `$flagd.flagKey` and `$flagd.timestamp` (no default `targetingKey`); hosts never send `$flagd`
- **Two Java artifacts** — `flagd-evaluator-java-redline` (Redline native code) and `flagd-evaluator-java-bytecode` (JVM bytecode only), same package and API; both compile the shared `java/src` with their own `WasmRuntime` (`java/redline/`, `java/bytecode/`), and every shared test runs against both
- **Golden results** — `tests/fixtures/evaluation-golden.jsonl` holds the core's results; every wrapper compares against it (regenerate with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`)

See [ARCHITECTURE.md](ARCHITECTURE.md) for the exports, result encoding, memory model and compile cache.

## Development Workflow

### Issue First

Create a GitHub issue before starting work (CONTRIBUTING.md asks for one for significant changes; agents always do). This ensures traceability and clear scope.

```bash
gh issue create --title "feat(go): add Go WASM bindings" --body "Description of the work"
```

### Work in Worktrees

All feature work happens in git worktrees under `./worktrees/`. This keeps the main working directory clean and allows parallel work on multiple issues.

```bash
# Create a branch and worktree for the issue
git worktree add worktrees/<short-name> -b feat/<short-name>

# Example for issue #42
git worktree add worktrees/go-bindings -b feat/go-bindings

# Work inside the worktree
cd worktrees/go-bindings
```

Branch naming should match the issue scope (e.g., `feat/go-bindings`, `fix/memory-leak`, `refactor/storage`).

### Plan Before Implementing

Before writing any code for an issue, **always enter planning mode** first. This ensures the approach is sound before investing effort.

- Use `EnterPlanMode` to explore the codebase, understand existing patterns, and design the implementation
- Present the plan for approval before writing code
- Use `AskUserQuestion` during planning to clarify ambiguous requirements

### Use Sub-Agents

Leverage sub-agents (the `Agent` tool) liberally:

- **Explore agents** for codebase research and understanding existing patterns
- **Plan agents** for designing implementation approaches
- **General-purpose agents** can also run builds, tests, and git operations

Launch multiple agents **in parallel** when their work is independent (e.g., researching two different subsystems simultaneously). This maximizes throughput.

### Workflow Summary

1. **Create a GitHub issue** describing the work
2. **Create a worktree** under `./worktrees/` on a feature branch
3. **Enter planning mode** to explore and design the approach
4. **Get plan approval** before writing code
5. **Implement** with regular commits referencing the issue
6. **Run tests** before creating a PR
7. **Create a PR** linking back to the issue

## Key Rules

**Memory safety (WASM exports):**
- Never panic — return JSON error responses or binary error codes; the WASM build uses `panic = "abort"`, so a panic traps and the host retires the instance
- Always validate UTF-8 via `str_from_memory()`
- All `unsafe` blocks require `// SAFETY:` comments
- Build WASM with `./scripts/build-wasm.sh` (both modules); after Rust changes, copy `flagd_evaluator.wasm` and `flagd_validator.wasm` to the root and `go/` (`just build-wasm`; CI checks all four)

**Testing:**
- Run tests after behavior changes and before PRs
- Don't run tests during exploration or documentation reading
- Integration tests: `tests/integration_tests.rs`; Gherkin tests: `tests/gherkin_tests.rs` (see [tests/GHERKIN_TESTS.md](tests/GHERKIN_TESTS.md)); golden results: `tests/golden_results_tests.rs`

**Commits:**
- Follow [Conventional Commits](https://www.conventionalcommits.org/): `<type>(<scope>): <description>`
- Commit regularly after logical units of work
- See CONTRIBUTING.md for full commit and PR guidelines

## Deep-Dive References

| Topic | File |
|-------|------|
| Architecture, memory model, cross-language integration | [ARCHITECTURE.md](ARCHITECTURE.md) |
| Build commands, code style, commit conventions, PR process | [CONTRIBUTING.md](CONTRIBUTING.md) |
| Benchmark matrix, performance expectations, scale testing | [BENCHMARKS.md](BENCHMARKS.md) |
| Java library (Endive; two artifacts: `-redline`, `-bytecode`) | [java/README.md](java/README.md) |
| Go package (wazero) | [go/README.md](go/README.md) |
| .NET library (Wasmtime) | [dotnet/README.md](dotnet/README.md) |
| JavaScript package (Node.js WebAssembly) | [js/README.md](js/README.md) |
| Python bindings (PyO3) | [python/README.md](python/README.md) |
| Usage examples, JS wrapper, custom operators | [README.md](README.md) |

## External Specifications

- [flagd Provider Specification](https://github.com/open-feature/flagd/blob/main/docs/reference/specifications/providers.md)
- [flagd Custom Operations](https://flagd.dev/reference/specifications/custom-operations/)
- [Flag Definitions Schema](https://flagd.dev/reference/flag-definitions/)
- [JSON Logic](https://jsonlogic.com/)
- [datalogic-rs](https://github.com/cozylogic/datalogic-rs)
- [Endive WASM Runtime](https://github.com/bytecodealliance/endive)

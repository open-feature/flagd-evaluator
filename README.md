# flagd-evaluator

A Rust engine that evaluates [flagd](https://flagd.dev) flag definitions (targeting rules, fractional rollouts, semver checks), with thin wrappers for Java, Go, .NET, JavaScript, Python and Rust.

[![CI](https://github.com/open-feature/flagd-evaluator/actions/workflows/ci.yml/badge.svg)](https://github.com/open-feature/flagd-evaluator/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)

## Why

- **One core** replaces the per-language JSON Logic evaluators (json-logic-java and friends): one implementation, one test suite, the same results everywhere.
- **Shared golden results** (`tests/fixtures/evaluation-golden.jsonl`): every wrapper is compared against the core's output.
- **The runtime is chosen per language by benchmark**: PyO3 native bindings for Python, WASM runtimes elsewhere. See [PERFORMANCE.md](PERFORMANCE.md) for the results and [BENCHMARKS.md](BENCHMARKS.md) for the method.
- **Not an OpenFeature provider.** It has no readiness state: with no configuration loaded, an evaluation returns `ERROR` / `FLAG_NOT_FOUND`. Providers are built on top of it.

## Status

Experimental, version `0.1.0-alpha`. Nothing is published to a registry and there are no releases yet; build from source. Breaking changes are expected.

## Try it in five minutes

```bash
git clone --recurse-submodules https://github.com/open-feature/flagd-evaluator
cd flagd-evaluator
cargo run --example evaluators_demo    # needs a Rust toolchain; prints evaluation results for the demo flags
```

It evaluates flag definitions like this one:

```json
{
  "flags": {
    "my-flag": {
      "state": "ENABLED",
      "defaultVariant": "on",
      "variants": { "on": true, "off": false },
      "targeting": {
        "if": [{ "==": [{ "var": "email" }, "admin@example.com"] }, "on", "off"]
      }
    }
  }
}
```

## Language bindings

| Language | Runtime | Status | Requires | Mode | Docs |
|----------|---------|--------|----------|------|------|
| Java | [Endive](https://github.com/bytecodealliance/endive) (experimental Redline native code, see its README) | `0.1.0-SNAPSHOT`, build from source | Java 11+ | pool, compile cache | [java](java/README.md) |
| Go | [wazero](https://wazero.io/) | untagged, `go get` of a pseudo-version | Go 1.26 | pool, compile cache | [go](go/README.md) |
| .NET | [Wasmtime](https://github.com/bytecodealliance/wasmtime-dotnet) | `0.1.0-alpha.0`, build from source | .NET 8 | pool, compile cache | [dotnet](dotnet/README.md) |
| JavaScript | Node.js `WebAssembly` | private package | Node 22.12+ | one instance | [js](js/README.md) |
| Python | PyO3 (native) | `0.1.0.dev0`, build from source | Python 3.10+ | native | [python](python/README.md) |
| Rust | native library | in-repo crate | Rust toolchain | in-process | [example](examples/evaluators_demo.rs) |

Every wrapper follows the same pattern, shown here in pseudocode. The names differ per language (Java `evaluateFlag`, Go `EvaluateFlag`, .NET `EvaluateFlag`, JavaScript `evaluateFlag`, Python `evaluate`, Rust `evaluate_flag`):

```
evaluator = create()
update = evaluator.updateState(configJson)
if not update.success: handle update.error     # `isSuccess()` / `Success` in Java and .NET; a rejected config keeps the previous state
result = evaluator.evaluateFlag("my-flag", context)   # value, variant, reason, error code
evaluator.close()
```

The API every binding must follow (typed methods, errors, update result, lifecycle) is the [Wrapper API Contract](ARCHITECTURE.md#wrapper-api-contract). Runnable snippets are in each wrapper's README.

## How it works

- The Rust core compiles to one WASM module that imports no host functions; Python links it natively.
- In the WASM wrappers, the host answers static, disabled and unknown flags itself, without a WASM call.
- For other flags it sends only the context keys the flag's targeting reads (`requiredContextKeys`).
- The core returns one `i32` code that the host rebuilds into value, variant and reason with a variant table.
- The Java, Go and .NET wrappers use an instance pool and run in compile-cache mode by default.

See [ARCHITECTURE.md](ARCHITECTURE.md) for the exports, result encoding, memory model and compile cache.

## Configuration input

`updateState` takes JSON or YAML text. `flags` is an object keyed by flag key or an array of flags with a `key`. Validation against the [flagd schemas](schemas/README.md) is **strict** by default (an invalid configuration is rejected), **permissive** (loaded at once without the schema, then validated in the background; errors arrive later through a warnings handler) or **off** (no schema validation, for configurations already validated upstream, e.g. by flagd's sync). In every mode the size and depth limits apply and a configuration that does not parse, a duplicate key in a flags array, or a `defaultVariant` that is not one of the flag's variants, rejects the configuration ([details](ARCHITECTURE.md#validation)).

## Limits and errors

Configs are limited to 100 MiB, contexts to 1 MiB, `$ref` chains to 64 hops and JSON nesting to 128 levels ([details](ARCHITECTURE.md#resource-limits)). By the contract, a rejected or oversized config returns `success: false` and the previous state keeps serving. Evaluation errors are `ERROR` results rather than exceptions; what does throw is listed under [Error signalling](ARCHITECTURE.md#error-signalling).

## Custom Operators

All [flagd custom operators](https://flagd.dev/reference/specifications/custom-operations/) are implemented. Full semantics, edge cases and examples are in [docs/operators.md](docs/operators.md).

| Operator | Purpose |
|----------|---------|
| `fractional` | Consistent-hash bucketing for A/B rollouts; matches every flagd implementation |
| `sem_ver` | Semantic version comparison; `^` matches the major and `~` the minor version |
| `starts_with` / `ends_with` | Case-sensitive prefix and suffix matching |
| `resolve` | Terminal result: a variant with optional reason and metadata |

## Building and testing

```bash
cargo build && cargo test                  # dev build and tests (the testbed submodule is required)
./scripts/build-wasm.sh                    # reproducible WASM build
cargo fmt --all && cargo clippy --workspace --all-targets -- -D warnings   # lint, required before commit
```

When the Rust code changes, copy both new modules to the committed `flagd_evaluator.wasm`, `flagd_validator.wasm` and their `go/` copies (`just build-wasm`; CI checks all four). [CONTRIBUTING.md](CONTRIBUTING.md) covers the wrappers' tests and the commit and PR process.

## Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md): design, exports, memory model, Wrapper API Contract
- [PERFORMANCE.md](PERFORMANCE.md): evaluator vs the native JSON Logic implementation, per language (raw runs on [#61](https://github.com/open-feature/flagd-evaluator/issues/61))
- [BENCHMARKS.md](BENCHMARKS.md): benchmark scenarios, method and how to run
- [CONTRIBUTING.md](CONTRIBUTING.md), [docs/operators.md](docs/operators.md), [schemas/README.md](schemas/README.md)
- Wrappers: [Java](java/README.md), [Go](go/README.md), [.NET](dotnet/README.md), [JavaScript](js/README.md), [Python](python/README.md)
- External: [flag definitions](https://flagd.dev/reference/flag-definitions/), [custom operations](https://flagd.dev/reference/specifications/custom-operations/), [provider specification](https://github.com/open-feature/flagd/blob/main/docs/reference/specifications/providers.md), [JSON Logic](https://jsonlogic.com/)

## License

Apache License, Version 2.0, see [LICENSE](LICENSE). Built on [datalogic-rs](https://github.com/cozylogic/datalogic-rs), [Endive](https://github.com/bytecodealliance/endive), [wazero](https://wazero.io/), [Wasmtime](https://wasmtime.dev/), [PyO3](https://pyo3.rs/) and [OpenFeature](https://openfeature.dev/).

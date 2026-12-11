# flagd-evaluator

A single Rust-based feature flag evaluation engine that replaces per-language JSON Logic implementations with one core — one implementation, one test suite, consistent behavior everywhere.

[![CI](https://github.com/open-feature/flagd-evaluator/actions/workflows/ci.yml/badge.svg)](https://github.com/open-feature/flagd-evaluator/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)

## Language Packages

Thin wrapper libraries expose the evaluator through WASM runtimes or native bindings. Each one bundles or loads the evaluator and handles all memory management internally. No package is published to a registry yet: build from source (see each README); Go can fetch the module with `go get`.

| Language | Runtime | Package | Docs |
|----------|---------|---------|------|
| **Java** | [Endive](https://github.com/bytecodealliance/endive) (pure JVM, Redline native code where available) | `dev.openfeature:flagd-evaluator-java` | [java/README.md](java/README.md) |
| **Go** | [wazero](https://wazero.io/) (pure Go) | `github.com/open-feature/flagd-evaluator/go` | [go/README.md](go/README.md) |
| **.NET** | [Wasmtime](https://github.com/bytecodealliance/wasmtime-dotnet) | `FlagdEvaluator` | [dotnet/README.md](dotnet/README.md) |
| **Python** | PyO3 (native) | `openfeature-flagd-evaluator` | [python/README.md](python/README.md) |
| **JavaScript** | Node.js `WebAssembly` | `@openfeature/flagd-wasm-evaluator` | [js/README.md](js/README.md) |
| **Rust** | Native library | `flagd-evaluator` crate | [ARCHITECTURE.md](ARCHITECTURE.md) |

## Quick Start

Every wrapper follows the same pattern: create evaluator, load config, evaluate flags.

### Java

```java
FlagEvaluator evaluator = new FlagEvaluator();
evaluator.updateState(configJson);

EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "my-flag", context);
boolean value = result.getValue();
```

### Go

```go
e, _ := evaluator.NewFlagEvaluator()
defer e.Close()

e.UpdateState(configJSON)
val := e.EvaluateBool("my-flag", ctx, false)
```

### .NET

```csharp
using var evaluator = new FlagEvaluator();
evaluator.UpdateState(configJson);

bool value = evaluator.EvaluateBool("my-flag", context, defaultValue: false);
```

### Python

```python
from flagd_evaluator import FlagEvaluator

evaluator = FlagEvaluator()
evaluator.update_state(config_json)
value = evaluator.evaluate_bool("my-flag", {}, False)
```

### JavaScript

```typescript
const evaluator = await FlagEvaluator.create("flagd_evaluator.wasm", { permissiveValidation: false });
evaluator.updateState(configJson);

const result = evaluator.evaluateFlag("my-flag", context);
evaluator.dispose();
```

See [js/README.md](js/README.md) for the API, limits and build steps. The TypeScript wrapper lives in `js/` (Node.js 22.12+, entry `src/evaluator.ts`); it uses one WASM
instance per `FlagEvaluator` and has no compile-cache mode. `updateState` loads and validates a
configuration in a fresh instance spawned from a snapshot of the current one's memory, and swaps it
in only on success; an evaluation that traps returns a `GENERAL` error and the instance is replaced
from the snapshot, as is an instance whose memory grows past twice the snapshot. `cd js && make test` builds the module
and runs the tests (including the golden results); `make bench` runs the
[unified benchmark](benchmarks/shared/SPEC.md).

### Rust

```rust
use flagd_evaluator::{FlagEvaluator, ValidationMode};

let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);
evaluator.update_state(&config).unwrap();

// Borrows the context and copies only the keys the flag's targeting reads.
// The type-checked `evaluate_bool("my-flag", context)` (and `_string`, `_int`,
// `_float`, `_object`) take an owned `serde_json::Value` instead.
let result = evaluator.evaluate_flag_ref("my-flag", &context);
```

For a runnable example with `$evaluators` and `$ref`, see
[examples/evaluators_demo.rs](examples/evaluators_demo.rs): `cargo run --example evaluators_demo`.

All wrappers accept a [flagd flag definition](https://flagd.dev/reference/flag-definitions/) config:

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

## How It Works

The Rust core compiles to one WASM module with no imports (or native bindings for Python). The
Java, Go and .NET wrappers run a pool of WASM instances for concurrent evaluation.

```
updateState(config)                          evaluateFlag(key, context)
       |                                              |
       v                                              v
  Parse & validate config                   Static, disabled or unknown flag?
  Detect changed flags             ------>    answer on the host, no WASM call
  Pre-evaluate static flags                         |
  Extract required context keys              Serialize only the required keys
  Assign flag indices                        Call evaluate_by_index_bin(index,
       |                                       context, timestamp) -> i32
       v                                              |
  Return: changedFlags, preEvaluated,                 v
    requiredContextKeys, flagIndices,        Rebuild value, variant, reason
    flagSetMetadata                            from the variant table
```

The `updateState` response carries what the wrappers use to keep boundary crossings few:

1. **Pre-evaluated results**: static and disabled flags are resolved at load time and answered on the host; so are unknown flags.
2. **Required context keys**: the core extracts the context keys each targeting rule reads (e.g. `{"var": "email"}` -> `email`), so the host serializes only those instead of the whole context.
3. **Flag indices and binary results**: the host evaluates by index and gets one `i32` code back, which it rebuilds with the variant table: no result JSON to allocate, read or parse. The core adds `$flagd.flagKey`, `$flagd.timestamp` (passed as an argument) and a default `targetingKey`.

The Java, Go and .NET wrappers run in compile-cache mode by default: the host keeps the flag state
and each instance compiles flags on first use. Their stateful mode, in which every instance holds
the parsed flag state as described above, is an option. [ARCHITECTURE.md](ARCHITECTURE.md) describes
the exports and the result encoding; [BENCHMARKS.md](BENCHMARKS.md) the measurements.

## Custom Operators

All [flagd custom operators](https://flagd.dev/reference/specifications/custom-operations/) are implemented:

### fractional

Consistent hashing for A/B testing. Same key always maps to the same bucket.

The bucketing input may be any non-null JSON value (string, number, boolean, object). It is
encoded as deterministic CBOR and hashed with MurmurHash3, so buckets match every flagd
implementation ([flagd#2011](https://github.com/open-feature/flagd/pull/2011)). Without an
explicit input, `[$flagd.flagKey, targetingKey]` is used; a missing, empty or non-string
`targetingKey` (or a `null` input) makes the operator return `null`, selecting the default variant.

Bucket names may be strings, booleans, numbers, `null` or JSON Logic; the selected name is the
operator's result, so `fractional` can also be a condition or feed another operator. A bucket's
weight defaults to 1; negative weights count as 0. Invalid buckets or weights, or weights that
sum to 0, make the operator return `null`.

```json
{"fractional": [{"var": "targetingKey"}, ["control", 50, "treatment", 50]]}
```

### sem_ver

Semantic version comparison with all standard operators plus caret (`^`) and tilde (`~`) ranges.

```json
{"sem_ver": [{"var": "app.version"}, ">=", "2.0.0"]}
```

Anything but three arguments, a value that is not a semantic version, or an unknown operator
makes the operator return `null`.

### starts_with / ends_with

Case-sensitive string prefix and suffix matching. Anything but two string arguments makes the
operator return `null`.

```json
{"starts_with": [{"var": "email"}, "admin@"]}
{"ends_with": [{"var": "filename"}, ".pdf"]}
```

### resolve

A terminal targeting result: a variant, and optionally a reason and metadata for the branch that
fired. Valid as the whole rule, as a result branch of `if` (single-clause `if` included), or as a
`fractional` bucket variant.

```json
{"if": [{"in": [{"var": "email"}, ["a@x.com"]]},
        {"resolve": ["on", "ALLOWLIST", [["details", "allowlisted"]]]},
        {"resolve": ["off", null, [["details", "everyone else"]]]}]}
```

- **Variant**: a string selects that variant; a boolean becomes `"true"`/`"false"`; a number is
  coerced like a plain result; `null` falls back like a plain `null` (default variant, `DEFAULT`).
  An empty or unknown variant is a `GENERAL` error.
- **Reason** (optional): replaces the reason the plain result would report. It is free-form and
  passed through as is; standard names such as `DISABLED` never change the outcome. `null` or
  `""` keeps the plain reason.
- **Metadata** (optional): `[key, value]` pairs (string key; string, boolean or finite number
  value), merged over the flag set and flag metadata. The last value of a duplicate key wins;
  the reserved keys `flagSetId` and `version` are skipped.

Every argument may be computed. A malformed call (not 1–3 arguments, an object, array or
non-finite variant, a non-string reason, malformed metadata) makes the operator return `null`,
selecting the default variant. Context data can't invoke or forge a `resolve` result.

## Building from Source

```bash
cargo build && cargo test                      # dev build + tests
./scripts/build-wasm.sh                        # WASM build (reproducible, remaps local paths)
cargo fmt && cargo clippy -- -D warnings       # lint (required before commit)
```

The WASM file is written to `target/wasm32-unknown-unknown/release/flagd_evaluator.wasm`. See
[CONTRIBUTING.md](CONTRIBUTING.md) for the wrappers' tests.

## Documentation

| Topic | File |
|-------|------|
| Architecture, memory model, WASM API | [ARCHITECTURE.md](ARCHITECTURE.md) |
| Benchmarks, performance matrix | [BENCHMARKS.md](BENCHMARKS.md) |
| Contributing guidelines | [CONTRIBUTING.md](CONTRIBUTING.md) |
| Java package | [java/README.md](java/README.md) |
| Go package | [go/README.md](go/README.md) |
| .NET package | [dotnet/README.md](dotnet/README.md) |
| JavaScript package | [js/README.md](js/README.md) |
| Python bindings | [python/README.md](python/README.md) |

**External specs:**
- [flagd Flag Definitions](https://flagd.dev/reference/flag-definitions/)
- [flagd Custom Operations](https://flagd.dev/reference/specifications/custom-operations/)
- [flagd Provider Specification](https://github.com/open-feature/flagd/blob/main/docs/reference/specifications/providers.md)
- [JSON Logic](https://jsonlogic.com/) | [datalogic-rs](https://github.com/cozylogic/datalogic-rs)

## License

Apache License, Version 2.0 — see [LICENSE](LICENSE).

## Acknowledgments

- [datalogic-rs](https://github.com/cozylogic/datalogic-rs) — JSON Logic engine
- [Endive](https://github.com/bytecodealliance/endive) — Pure Java WASM runtime
- [wazero](https://wazero.io/) — Pure Go WASM runtime
- [Wasmtime](https://wasmtime.dev/) — WASM runtime for .NET
- [PyO3](https://pyo3.rs/) — Rust-Python bindings
- [OpenFeature](https://openfeature.dev/) — Open standard for feature flag management

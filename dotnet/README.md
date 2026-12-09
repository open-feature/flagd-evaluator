# flagd-evaluator .NET

.NET wrapper for the flagd-evaluator WASM module. Provides high-performance feature flag evaluation using a pool of Wasmtime WASM instances with lock-free pre-evaluated caching and context key filtering.

## Requirements

- .NET 8.0 SDK
- Rust toolchain with `wasm32-unknown-unknown` target (for building WASM from source)

## Quick Start

```csharp
using FlagdEvaluator;

// Create evaluator (pool size defaults to Environment.ProcessorCount)
using var evaluator = new FlagEvaluator();

// Load flag configuration
var result = evaluator.UpdateState("""
{
    "flags": {
        "my-flag": {
            "state": "ENABLED",
            "defaultVariant": "on",
            "variants": { "on": true, "off": false },
            "targeting": {
                "if": [
                    { "==": [{ "var": "email" }, "admin@example.com"] },
                    "on", "off"
                ]
            }
        }
    }
}
""");

// Evaluate with context
var context = new Dictionary<string, object?> { ["email"] = "admin@example.com" };
var eval = evaluator.EvaluateFlag("my-flag", context);
// eval.Value = true, eval.Variant = "on", eval.Reason = "TARGETING_MATCH"

// Typed convenience methods (return default on error)
bool value = evaluator.EvaluateBool("my-flag", context, defaultValue: false);
```

## API Reference

### `FlagEvaluator`

| Method | Description |
|--------|-------------|
| `FlagEvaluator(FlagEvaluatorOptions?)` | Create evaluator with optional configuration |
| `UpdateState(string configJson)` | Update flag configuration across all instances |
| `EvaluateFlag(string flagKey, Dictionary<string, object?>?)` | Evaluate a flag, returns full `EvaluationResult` |
| `EvaluateBool(flagKey, context, defaultValue)` | Evaluate boolean flag with default fallback |
| `EvaluateString(flagKey, context, defaultValue)` | Evaluate string flag with default fallback |
| `EvaluateInt(flagKey, context, defaultValue)` | Evaluate integer flag with default fallback |
| `EvaluateDouble(flagKey, context, defaultValue)` | Evaluate double flag with default fallback |
| `PoolSize` | Number of WASM instances |
| `Dispose()` | Release all resources |

### `FlagEvaluatorOptions`

| Property | Default | Description |
|----------|---------|-------------|
| `PoolSize` | `Environment.ProcessorCount` | Number of WASM instances for parallel evaluation |
| `PermissiveValidation` | `false` | Accept invalid configs with warnings instead of rejecting |
| `UseCompileCache` | `false` | Opt-in compile-cache mode: the host holds the flag state, instances compile flags on first use (see below) |
| `CompileCacheLimit` | `0` | With `UseCompileCache`: most flags one instance keeps compiled; the cache is dropped when exceeded (0 = unbounded) |

#### Compile-cache mode

By default every pool instance holds a full parsed copy of the flag state, so memory and update
time grow with the pool size. With `UseCompileCache = true`, `UpdateState` validates and parses the
configuration once, on one instance (`prepare_flags`), and the host keeps each targeting flag as a
self-contained payload plus a content hash. Instances hold no flag state: each compiles a flag on
its first evaluation (`eval_compile_bin`) and serves later ones from its own cache (`eval_cached_bin`).
Static, disabled and constant-folded flags are answered by the host without WASM, as are unknown
flags (`FLAG_NOT_FOUND` with the flag-set metadata); `changedFlags` is computed from per-flag hashes.

```csharp
using var evaluator = new FlagEvaluator(new FlagEvaluatorOptions { UseCompileCache = true });
```

### `EvaluationResult`

| Property | Type | Description |
|----------|------|-------------|
| `Value` | `JsonElement?` | The resolved flag value |
| `Variant` | `string` | The variant name |
| `Reason` | `string` | `STATIC`, `DEFAULT`, `TARGETING_MATCH`, `DISABLED`, `ERROR`, `FLAG_NOT_FOUND` |
| `ErrorCode` | `string?` | Error code if evaluation failed |
| `ErrorMessage` | `string?` | Error description |
| `FlagMetadata` | `Dictionary<string, JsonElement>?` | Flag metadata |
| `IsError` | `bool` | True if evaluation resulted in an error |

## Build & Test

```bash
cd dotnet

# Build WASM from Rust source
make wasm

# Build .NET solution
make build

# Run tests
make test

# Run benchmarks
make bench
```

### Unified comparison benchmark

`ComparisonBenchmarks` / `ComparisonLoadBenchmarks` implement the cross-language suite in
`benchmarks/shared/SPEC.md` (U1–U7, L1, M1), comparing this evaluator (`evaluator`, and
`evaluator-cache` with `UseCompileCache`) with the published
`OpenFeature.Providers.Flagd.Core` NuGet package. Run from the repo root:

```bash
benchmarks/run-dotnet.sh [variant] [extra BenchmarkDotNet args]   # -> benchmarks/results/dotnet-<variant>.json
benchmarks/run-dotnet.sh smoke --job dry                          # quick sanity run
```

U6/U7 run 4/16 thread-pool tasks x 1000 evaluations per invocation (`OperationsPerInvoke`), so
the reported mean is wall-clock time per evaluation (inverse aggregate throughput). M1 reports the
managed-heap delta (`GC.GetTotalMemory(true)`) after loading 10,000 flags, measured in a fresh
process per implementation; the RSS delta is recorded in `notes` because the evaluator's WASM
linear memory is native and not visible to the GC.

## Architecture

- **WASM Instance Pool**: `BlockingCollection<WasmInstance>` sized to `ProcessorCount` for parallel evaluation
- **Pre-evaluated Cache**: Static/disabled flags served lock-free via `volatile` reference swap
- **Context Key Filtering**: Only serialize context keys referenced in targeting rules (32-34x speedup for large contexts)
- **Binary Results**: `evaluate_by_index_bin(u32)` evaluates by flag index and returns the result as one `i32` code, rebuilt on the host from the variant table (no result JSON, no flag key string); unknown flags are answered on the host
- **Generation Guard**: Detects stale cache snapshots when `UpdateState` races with `EvaluateFlag`
- **Pre-allocated Buffer**: Each instance pre-allocates a 1MB context buffer in WASM memory

## Thread Safety

`FlagEvaluator` is fully thread-safe:
- `UpdateState()` serialized via lock; drains all pool instances, updates in parallel, swaps cache atomically
- `EvaluateFlag()` acquires a pool instance, evaluates, returns it — concurrent up to pool size
- Pre-evaluated flags bypass the pool entirely (lock-free volatile read)
- Compile-cache mode: `UpdateState()` borrows a single instance (evaluations continue on the others),
  then publishes the new host-held state with one volatile write and bumps a generation; each
  instance clears its compile cache lazily on its next use. Cache entries are keyed by content hash,
  so an evaluation racing with an update sees the old or the new flag, never a mix

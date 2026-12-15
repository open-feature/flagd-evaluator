# flagd-evaluator .NET

.NET wrapper for the flagd-evaluator WASM module, running on [Wasmtime](https://github.com/bytecodealliance/wasmtime-dotnet)
(`Wasmtime` NuGet package). The module is embedded in the assembly and evaluated by a pool of
WASM instances; static and disabled flags are answered on the host without WASM.

## Requirements

- .NET 8.0 SDK
- Rust toolchain with the `wasm32-unknown-unknown` target: the `.wasm` is not checked in under
  `dotnet/`, `make wasm` builds and copies it. Compile-cache mode needs a module with the
  `prepare_flags_since` and `forget_cached` exports (#328 or later); an older module fails in the
  constructor with "missing compile-cache export 'prepare_flags_since'"

## Quick Start

```csharp
using FlagdEvaluator;

// Pool size defaults to Environment.ProcessorCount
using var evaluator = new FlagEvaluator();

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

var context = new Dictionary<string, object?> { ["email"] = "admin@example.com" };
var eval = evaluator.EvaluateFlag("my-flag", context);
// eval.Value = true, eval.Variant = "on", eval.Reason = "TARGETING_MATCH"

// Typed methods return the details: the value, or the default on an error or type mismatch
EvaluationResult<bool> details = evaluator.EvaluateBoolean("my-flag", context, defaultValue: false);
// details.Value, details.Variant, details.Reason, details.ErrorCode, details.FlagMetadata
```

## API Reference

### `FlagEvaluator`

| Member | Description |
|--------|-------------|
| `FlagEvaluator(FlagEvaluatorOptions?)` | Create an evaluator with optional configuration |
| `UpdateState(string configJson)` | Load a flag configuration (JSON or YAML text); returns `UpdateStateResult` (`Success`, `Error`, and `ChangedFlags`: read-only, never null, empty when rejected) |
| `EvaluateFlag(string flagKey, Dictionary<string, object?>?)` | Evaluate a flag, returns the full `EvaluationResult` |
| `EvaluateBoolean` / `EvaluateString` / `EvaluateInteger` (`int`) / `EvaluateDouble` / `EvaluateObject` (`JsonElement`) `(flagKey, context, defaultValue)` | Typed evaluation returning `EvaluationResult<T>`; the value is `defaultValue` on an error, a type mismatch (`TYPE_MISMATCH`) or no value |
| `GetFlagSetMetadata()` | Flag-set metadata of the current configuration without `$`-prefixed keys: read-only, never null (empty before the first successful update), replaced only by a successful update |
| `Dispose()` | Release all resources |

### `FlagEvaluatorOptions`

| Property | Default | Description |
|----------|---------|-------------|
| `PoolMin` | `2` | WASM instances the pool starts with (spawned eagerly) and never shrinks below |
| `PoolMax` | `Environment.ProcessorCount` | Most WASM instances the pool grows to under sustained contention (at least `PoolMin`); honours container CPU limits and `DOTNET_PROCESSOR_COUNT` |
| `IdleTimeout` | `60 s` | Instances above `PoolMin` unused for this long are retired |
| `ValidationMode` | `Strict` | How `UpdateState` checks configurations against the flag schema (see [Validation modes](#validation-modes)) |
| `PermissiveValidation` | `false` | Alias: `true` selects `ValidationMode.Permissive` (an explicitly set `ValidationMode` wins) |
| `ValidationWarningHandler` | writes to `Console.Error` | `Action<ValidationWarnings>` called with the schema errors background validation found (`Permissive` only) |
| `UseCompileCache` | `true` | Compile-cache mode: the host holds the flag state, instances compile flags on first use; `false` selects stateful mode (see below) |
| `CompileCacheLimit` | `0` | With `UseCompileCache`: most flags one instance keeps compiled; its whole cache is dropped when exceeded (0 = unbounded) |
| `CompileCacheBytes` | `0` | With `UseCompileCache`: byte budget for one instance's compile cache, by the module's estimate of the compiled size (flags with the same rule share it); its whole cache is dropped when reached (0 = unbounded; needs a module with `cache_bytes`, #344) |

#### Validation modes

| Mode | Behaviour |
|------|-----------|
| `Strict` (default) | `UpdateState` validates what it loaded against the schema before publishing and rejects an invalid configuration |
| `Permissive` | `UpdateState` loads without validation, so the configuration serves at once, and validates it in the background; schema errors go to `ValidationWarningHandler` |
| `Off` | No schema validation, for configurations validated upstream |

The library embeds two WASM modules (#348): `flagd_evaluator.wasm` loads and evaluates and never
validates, and `flagd_validator.wasm` (about 2 MB) holds the flag schema and validates. Which mode
loads the validator:

- `Strict` compiles it in the constructor, on a thread-pool task concurrently with the evaluator
  module, and the constructor throws `EvaluatorException` when it fails to compile or lacks an
  export. Every update validates what it loaded before publishing, on a throwaway validator
  instance (`validate_flags`): the whole configuration after a whole load, and only the changed
  flags, plus everything that is not a flag, after an incremental update (the reduced
  configuration the load or prepare left, `take_load_reduced`), in stateful and compile-cache
  mode alike. A core rejection is reported first, before any validation. An invalid configuration is rejected with `Success = false` and the validator's JSON as `Error`
  (`{"valid":false,"errors":[{"path":…,"message":…}]}`); the current configuration keeps serving.
- `Permissive` compiles it lazily, on the background task's first validation, off the update path.
- `Off` never compiles or instantiates it.

Validator instances are spawned from an image (a validator instance's memory after validating an
empty configuration, so the schema is compiled in it), one per validation, so validations never
share an instance.

The other limits apply in every mode: the size limit, the JSON depth limit, the parse, the `$ref`
budget and the resolved depth.

In `Permissive`, each successful update puts its configuration into one latest-wins slot, and at
most one background task per evaluator validates it on a throwaway validator instance
(`validate_flags`).
The handler gets a `ValidationWarnings` (`Errors`: an `IReadOnlyList<ValidationError>` of `Path`,
a JSON pointer such as `/flags/my-flag/state`, and `Message`) only when errors were found, only
for the configuration still serving (a newer update supersedes a pending or running validation),
and never after `Dispose`. An update whose configuration is identical to the last one posted is
not validated or reported again (a file watcher re-sending the same configuration fires the
handler once). It runs on a thread-pool thread. The default handler writes the errors to
`Console.Error`; an exception the handler throws, and a validation that fails, are written there
too.

```csharp
using var evaluator = new FlagEvaluator(new FlagEvaluatorOptions
{
    ValidationMode = ValidationMode.Permissive,
    ValidationWarningHandler = w => logger.LogWarning("Invalid flag configuration: {Errors}", w),
});
```

**Breaking (#341):** in `Permissive`, `UpdateState` no longer validates synchronously (it used to
validate and accept with warnings); warnings now arrive later, via the handler. Also:

- `Dispose()` blocks while a handler call is in flight, until it returns. It does not wait for a
  running validation (up to one validation, seconds for very large configurations): that
  finishes in the background, reports nothing, and the pool and runtime are freed when it ends.
- Each in-flight validation holds one copy of the configuration and one throwaway validator
  instance spawned from the validator image, outside the pool's accounting (`PoolMax`, idle
  retirement). For a very large configuration that instance can take several times the
  configuration's size.
- In `Permissive`, a validator module that fails to compile is reported on `Console.Error` by the
  background task (no warnings are reported then); the evaluator keeps working.
- The default `ValidationWarningHandler` writes to `Console.Error` (it is not routed through
  `Trace` or an `ILogger`; set a handler to log elsewhere).

#### Steady high concurrency

The pool starts with `PoolMin` instances and grows only under sustained contention, so under
constant load it takes a while to reach `PoolMax`. If many threads evaluate targeting flags all
the time, start the pool at full size instead:

```csharp
var evaluator = new FlagEvaluator(new FlagEvaluatorOptions
{
    PoolMin = Environment.ProcessorCount, // PoolMax is at least PoolMin
});
```

The cost is memory: every instance stays resident, and with `PoolMin` equal to `PoolMax`,
`IdleTimeout` never shrinks the pool. In compile-cache mode an instance holds only the flags it
has evaluated, so the extra memory is small; in stateful mode every instance holds the whole
configuration.

### `EvaluationResult`

| Property | Type | Description |
|----------|------|-------------|
| `Value` | `JsonElement?` | The resolved flag value |
| `Variant` | `string?` | The variant name; `null` when there is none |
| `Reason` | `string` | `STATIC`, `DEFAULT`, `TARGETING_MATCH`, `DISABLED`, `ERROR`, or a `resolve` rule's reason (see below) |
| `ErrorCode` | `string?` | Error code if evaluation failed |
| `ErrorMessage` | `string?` | Error description |
| `FlagMetadata` | `Dictionary<string, JsonElement>` | Flag metadata; empty when there is none |
| `IsError` | `bool` | True if `ErrorCode` is set |

The core reports the flagd-api reasons (`github.com/open-feature/flagd/api`), including `FALLBACK`
when no variant can be determined. The .NET wrapper reports `FALLBACK` as `DEFAULT`, as .NET
Flagd.Core does:

| Reason | When | `Value` / `Variant` |
|--------|------|---------------------|
| `STATIC` | no targeting, the default variant is used | the default variant |
| `TARGETING_MATCH` | targeting selected a variant | the selected variant |
| `DEFAULT` | targeting returned `null`, the default variant is used | the default variant |
| `DEFAULT` (core: `FALLBACK`) | no default variant, and no targeting or no match | `null` / `null`; the typed `Evaluate*` methods return the caller's `defaultValue` |
| `DISABLED` | the flag is disabled | `null` |
| `ERROR` | flag not found (`FLAG_NOT_FOUND`), variant not in `variants`, type mismatch, targeting error | `null` |

A `resolve` targeting result may give its own reason, which replaces the reason above and is
reported as is (a rule's `FALLBACK` stays `FALLBACK`), and its own metadata, merged over the flag
metadata. A rule reason never signals an error: check `ErrorCode` (`IsError`), not `Reason`.

## Errors and exceptions

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

Only an unusable installation and caller misuse throw:

- the `FlagEvaluator` constructor throws `EvaluatorException` when an embedded WASM module is
  missing or lacks an export (`flagd_validator.wasm` is checked at construction only in `Strict`);
- a `null` flag key or configuration throws `ArgumentNullException`, and every evaluation
  (host-answered flags included) and `UpdateState` after `Dispose()` throws
  `ObjectDisposedException`. `Dispose()` is idempotent.

Everything else is reported in the result, as in the JS wrapper:

- `EvaluateFlag` returns an `EvaluationResult` with reason `ERROR` and an `ErrorCode` (`IsError`)
  for a flag that isn't found, a targeting error, a context over 1 MB or one that can't be
  serialized (`INVALID_CONTEXT`), a result the wrapper can't decode, and a trapped WASM instance
  (`GENERAL`; the instance is replaced).
- The typed `Evaluate*` methods return an `EvaluationResult<T>` with the same error code and
  `defaultValue` as the value for every one of these, and `TYPE_MISMATCH` when the value doesn't
  fit the requested type (an integer must be integral and inside the `int` range); they never
  throw.
- `UpdateState` returns `Success = false` and an `Error` for an invalid or oversized
  configuration; the previous configuration keeps serving.

## How it works

The WASM ABI (exports, binary result, variant table, context contract) is described in
[ARCHITECTURE.md](../ARCHITECTURE.md).

- **Instance pool**: an elastic set of instances in a lock-free queue (`InstancePool`), built from
  two operations. **Spawn** instantiates the compiled module, grows its memory to the current
  generation's snapshot and copies the snapshot in (`Memory.Grow`, `Memory.GetSpan`): no parse,
  no validation. **Retire** disposes the instance's store. A generation is one loaded and
  validated configuration plus its snapshot: the linear memory of an idle instance after setup
  (compile-cache mode) or right after a load (stateful mode). The module's only mutable global,
  `__stack_pointer`, is back at its initial value between calls, so the memory is the whole state.
  - *initial*: `PoolMin` instances.
  - *grow*: a thread that finds no free instance spins briefly, then waits on a monitor; if it
    still has none 50 µs after it started looking (checked each time it wakes, at least every
    millisecond), it spawns one for itself while the pool is below `PoolMax`.
  - *shrink*: per `IdleTimeout` window the pool records the fewest instances free at any take;
    those were not needed all window, and the first return after it retires them, down to
    `PoolMin`. Checked lazily, without a timer.
  - *recycle*: an instance whose memory grew past twice the recycle reference is retired when
    returned. The reference is the larger of the setup snapshot's pages and the pages a whole
    prepare of the configuration needs (compile-cache mode: measured by the last whole prepare
    and scaled to the flag count after an incremental update), or the snapshot's pages (stateful
    mode).
  - *recovery*: an instance whose call traps is retired, never pooled again; the call returns
    reason `ERROR`, error code `GENERAL`.
  - *refill*: the thread that retires an instance (recycle, update, recovery) spawns its
    replacement from the current snapshot while the pool is below `PoolMin`, so evaluations do
    not pay for it. A replacement that fails to spawn is left to the next evaluation. The pool
    size stays between `PoolMin` and `PoolMax`, except while a replacement is being spawned and
    after one failed to spawn.
- **Host-side answers**: static and disabled flags come from the `preEvaluated` results, unknown
  flags get reason `ERROR`, error code `FLAG_NOT_FOUND` with the flag-set metadata. Both are served from an immutable
  `CacheSnapshot` read with one volatile load, without taking an instance.
- **Results are the caller's**: `EvaluateFlag` returns a new `EvaluationResult` with its own
  `FlagMetadata` dictionary on every call, also for static and disabled flags, so a caller may
  modify it (its values are immutable `JsonElement`s). The typed `Evaluate*` methods read the
  cached result without copying it. `GetFlagSetMetadata()` returns a read-only dictionary.
- **Binary results**: targeting flags are evaluated with `eval_cached_bin` / `eval_compile_bin`
  (compile-cache mode) or `evaluate_by_index_bin` (stateful mode) and rebuilt from the returned
  `i32` code and the flag's variant table (built from its payload, or fetched after each
  `UpdateState` in stateful mode). Only error
  results and `resolve` results with a rule reason or metadata cost a second call
  (`binary_result_message`).
- **Context**: serialized with a per-thread `Utf8JsonWriter`, filtered to the flag's
  `requiredContextKeys` when it has them, and copied into a 1 MB buffer pre-allocated in each
  instance. The context never contains `$flagd`: the module adds `$flagd.flagKey`,
  `$flagd.timestamp` (the current Unix time, passed as an export argument) and a default
  `targetingKey`.

### Modes

- **Compile cache (default).** `UpdateState` validates (in `Strict`, on the validator module) and
  parses the configuration once, on one instance (`prepare_flags_since`), and the host keeps each targeting flag as a self-contained
  payload plus a content hash. Instances hold no flag state: each compiles a flag on its first
  evaluation (`eval_compile_bin`) and serves later ones from its own cache (`eval_cached_bin`), so
  memory follows the flags actually evaluated. `ChangedFlags` is computed on the host from
  per-flag hashes. An update is incremental: it sends the reuse token of each flag it holds (an
  opaque record from the module, valid for the module build that issued it), and only the flags
  that changed are prepared again. A sync then costs a small amount per flag held (sending the
  tokens, hashing each flag's text, copying the snapshot) plus the preparing of the changed flags,
  instead of preparing every flag (see "Incremental prepare" in
  [ARCHITECTURE.md](../ARCHITECTURE.md)). Any change to a top-level member other than `flags`
  (`$evaluators`, the flag-set `metadata`, even in whitespace) prepares the whole configuration,
  so a flag set whose metadata carries a changing value (a version, a timestamp) never syncs
  incrementally.
- **Stateful.** Every pool instance holds a full copy of the flag state, so memory grows with the
  pool size. Once a configuration is loaded, an update loads only the flags that changed
  (`load_flags_since`, #330): 1 of 20,000 flags changed costs a fraction of a whole load. It
  loads the whole configuration when most flags or a top-level member other than `flags`
  changed, when the set shrank below 3/4 of the last whole load's, or when the incremental
  load's memory would exceed the last whole load's (WASM memory never shrinks), with the same
  result either way:

```csharp
using var evaluator = new FlagEvaluator(new FlagEvaluatorOptions { UseCompileCache = false });
```

## Thread Safety

`FlagEvaluator` is thread-safe:

- `UpdateState()` is serialized by a lock and runs on one instance spawned from the loader base
  (an instance after setup that has loaded an empty configuration, so no configuration is in it),
  outside the pool, so evaluations continue meanwhile.
  `ChangedFlags` is computed on the host from each flag's 64-bit definition hash: the flags added,
  removed or changed since the configuration that was serving (every flag on the first load),
  sorted by Unicode code point (UTF-8 byte order, the same in every wrapper). The hash is not
  collision-resistant; a collision would hide a change, which assumes trusted configuration
  sources. On failure `UpdateState` returns `Success = false` and the current generation keeps
  serving. In stateful mode that instance loads
  the configuration (`load_flags_since` without reuse tokens, which is `load_flags`); on success its
  memory, which holds that load only, becomes the new generation's snapshot and the pool
  switches to it at once: free instances of
  the old generation are replaced, checked-out ones are retired when returned. An evaluation uses
  the host state of its instance's generation, so it sees the old or the new configuration, never
  a mix. An incremental update (see above) first asks a throwaway instance spawned from the
  validator image whether the module would load incrementally (`load_flags_since_possible`), then
  loads the changed flags in an instance spawned from the current generation's snapshot, with the
  host's 24-byte reuse token per flag; the host merges its caches (the loaded flags at their new
  indices, the kept ones in order) and that instance's memory becomes the new snapshot, as above.
  Any refusal or failure falls back to the whole load.
- In compile-cache mode that instance runs `prepare_flags_since`, the new snapshot is the current
  one with the changed flags replaced, and the instances hold no flag state, so they stay across
  updates, and so do their compiled flags. An update logs the content hashes of the flags that
  changed or went away; each instance drops them the next time it is used (it clears its whole
  cache when most compiled flags are gone). Entries are keyed by content hash, so an evaluation
  racing with an update sees the old or the new flag, never a mix; one that compiled a flag from
  the replaced snapshot drops it on its instance's next use, unless the flag is unchanged. An
  update that changes nothing keeps the snapshot. Recycling compares with twice the memory a
  whole prepare needs, so a cache holding every flag is kept.
- `EvaluateFlag()` runs concurrently up to `PoolMax` targeting evaluations; host-side answers
  never wait for an instance.

## Build & Test

```bash
cd dotnet
make wasm    # build the WASM module (../scripts/build-wasm.sh) and copy it into src/FlagdEvaluator/
make build   # dotnet build -c Release
make test    # dotnet test
make bench   # BenchmarkDotNet switcher
```

`tests/FlagdEvaluator.Tests/GoldenResultsTests.cs` evaluates every flag of the shared fixtures in
both modes and compares the results with the core's golden results
(`../tests/fixtures/evaluation-golden.jsonl`).

### Unified comparison benchmark

`ComparisonBenchmarks` / `ComparisonLoadBenchmarks` implement the cross-language suite in
[`benchmarks/shared/SPEC.md`](../benchmarks/shared/SPEC.md), comparing this evaluator
(`evaluator` in stateful mode, and `evaluator-cache` in the default compile-cache mode) with the published
`OpenFeature.Providers.Flagd.Core` NuGet package. Run from the repo root:

```bash
benchmarks/run-dotnet.sh [variant] [extra BenchmarkDotNet args]   # -> benchmarks/results/dotnet-<variant>.json
benchmarks/run-dotnet.sh smoke --job dry                          # quick sanity run
```

U6/U7 run 4/16 thread-pool tasks x 1000 evaluations per invocation (`OperationsPerInvoke`), so
the reported mean is wall-clock time per evaluation (inverse aggregate throughput). M1 reports the
managed-heap delta (`GC.GetTotalMemory(true)`) after loading 10,000 flags, measured in a fresh
process per implementation; the RSS delta is recorded in `notes` because the evaluator's WASM
linear memory is native and not visible to the GC. Results are in [BENCHMARKS.md](../BENCHMARKS.md).

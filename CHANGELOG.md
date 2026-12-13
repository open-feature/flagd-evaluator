# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Core

- A targeting rule whose `$ref`s resolve deeper than `MAX_RESOLVED_DEPTH` (512 levels) fails only its flag (`PARSE_ERROR` at evaluation, in both validation modes). Such a `$ref` chain was within every other limit but overflowed the WASM stack in `update_state` / `prepare_flags`, failing the whole load (#297). Behaviour change: rules resolving past 512 levels used to load when they fit on the stack; they now fail per flag (datalogic already refused to compile rules past 256 rule levels).

### .NET (breaking)

- Typed `EvaluateBoolean/String/Integer/Double/Object` return `EvaluationResult<T>`; the bare-value `EvaluateBool/String/Int/Double` are removed.
- `Variant` is `null` (was `""`) when absent; `FlagMetadata` is non-null.
- A null `flagKey` or `configJson` throws `ArgumentNullException` (null used to reach the module or fail unrelatedly).
- Context serialization failures and spawn/take failures are results (`INVALID_CONTEXT` or `GENERAL`); they used to throw. The oversized-context message lost its `Evaluation failed:` prefix.
- `UpdateState` throws `ObjectDisposedException` after `Dispose()`; `Dispose()` now waits for in-flight calls (the last one out frees the pool), and unexpected exceptions retire the instance.
- Type changes: `EvaluationResult.FlagMetadata` is non-nullable and `Variant` is `string?` (nullable-annotation breakage under `<Nullable>enable</Nullable>`, e.g. `result.Variant.Length`).
- Behaviour change: `EvaluateInteger` accepts `2.0` (the old `EvaluateInt` returned the default). A null variant value is a `TYPE_MISMATCH`, as in the core.

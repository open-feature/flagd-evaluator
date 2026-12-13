# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Core (breaking)

- `$ref` resolution is bounded by depth and size, so a configuration within every other limit can no longer trap the WASM stack or exhaust memory (#297). A rule that resolves deeper than `MAX_RESOLVED_DEPTH` (256 levels), or whose `$ref`s copy more than 1 MiB out of `$evaluators` (fan-out: an evaluator referring to the next one twice), fails only its flag; all flags together may copy at most 16× the configuration's size (at most 100 MB). Such a flag is a `PARSE_ERROR` at evaluation, with the limit as the message, in both validation and both evaluation modes. Before, a deep chain overflowed the stack in `update_state` / `prepare_flags`, failing the whole load, and fan-out ran out of memory.
- Behaviour change: rules resolving to 257–512 levels used to work in stateful mode when they compiled, but already failed in compile-cache mode (datavalue's 256-level parse cap); both modes now refuse them. Flags resolved after the budget is spent fail too if they have `$ref`s (flags are resolved in key order).
- `FeatureFlag` has a new field, `resolve_error`, and compile-cache payloads carry it as `resolveError` (only for such flags; other payloads and hashes are unchanged).
- Schema validation no longer overflows the WASM stack on deeply nested targeting rules (#303). About 70 levels of `{"!": {...}}` (and `{"!": [...]}` or `!` around `and`/`if` at the depth limit), all within `MAX_JSON_DEPTH`, trapped `update_state` / `prepare_flags` in both validation modes and retired the instance. A rule or `$evaluators` entry nested deeper than `MAX_RULE_DEPTH` (40 objects) is now a validation error at its path. Behaviour change: strict mode rejects such rules, including ones that used to load (e.g. `and` nested 41–63 deep); permissive mode loads them, as with any validation error (its warning goes to stderr, which WASM hosts do not see).

### .NET (breaking)

- Typed `EvaluateBoolean/String/Integer/Double/Object` return `EvaluationResult<T>`; the bare-value `EvaluateBool/String/Int/Double` are removed.
- `Variant` is `null` (was `""`) when absent; `FlagMetadata` is non-null.
- A null `flagKey` or `configJson` throws `ArgumentNullException` (null used to reach the module or fail unrelatedly).
- Context serialization failures and spawn/take failures are results (`INVALID_CONTEXT` or `GENERAL`); they used to throw. The oversized-context message lost its `Evaluation failed:` prefix.
- `UpdateState` throws `ObjectDisposedException` after `Dispose()`; `Dispose()` now waits for in-flight calls (the last one out frees the pool), and unexpected exceptions retire the instance.
- Type changes: `EvaluationResult.FlagMetadata` is non-nullable and `Variant` is `string?` (nullable-annotation breakage under `<Nullable>enable</Nullable>`, e.g. `result.Variant.Length`).
- Behaviour change: `EvaluateInteger` accepts `2.0` (the old `EvaluateInt` returned the default). A null variant value is a `TYPE_MISMATCH`, as in the core.

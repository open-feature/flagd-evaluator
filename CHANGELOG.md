# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Validation modes (#341, all languages)

- New validation mode **Off** (2) in the core and every wrapper: the load skips schema validation; every other check (size, JSON depth, parse, `$ref` budget, resolved depth) stays. For configurations validated upstream.
- **Permissive** no longer validates during the load: the new generation serves at once, and the wrapper validates in the background (at most one worker per evaluator, latest update wins, close drops it) and reports the errors through a new warnings handler. Breaking: Permissive's warnings arrive asynchronously, through the handler, never from `UpdateState`. (They used to go to stderr only, which WASM hosts never saw.) Native Rust users of `ValidationMode::Permissive` get no warnings from the load; call `validate_config` themselves.
- New WASM export `validate_flags` and Rust `validate_config`: validate without loading. A wrapper requires the export only in Permissive mode; Strict and Off still instantiate an older or custom module without it.
- Breaking (Rust API): `ValidationMode` has a third variant, `Off`, so an exhaustive `match` on it no longer compiles. The load's `eprintln!` warning in Permissive is gone.
- Breaking (all wrappers): close/`Close()` waits for a background validation or handler call in flight (up to one validation: seconds for a very large configuration); .NET `Dispose()` waits only for a handler call in flight, and a running validation frees the runtime when it ends. Each in-flight validation holds one copy of the configuration and one throwaway instance spawned from the validator image, outside the pool's accounting. An update whose configuration bytes equal the last one validated is neither validated nor reported again.
- Breaking (Python): `permissive=True` with a conflicting `validation_mode` raises `ValueError`; the other wrappers let the explicit mode win.
- Breaking (.NET): the default warnings handler writes to `Console.Error`, and the `PermissiveValidation` getter reflects the resolved mode.
- JS: Permissive's validation is deferred on the event loop, not parallel: it blocks the loop for the validation's duration. For large configurations use `off` with upstream validation.
- Options: Go `WithValidationMode` and `WithValidationWarningHandler`; Java `ValidationMode.OFF` and `Builder.validationWarningHandler`; .NET `ValidationMode` enum, `FlagEvaluatorOptions.ValidationMode` and `ValidationWarningHandler`; JS `validationMode` and `onValidationWarnings`; Python `validation_mode` and `on_validation_warnings`. The boolean options (`WithPermissiveValidation`, `PermissiveValidation`, `permissiveValidation`, `permissive=`) stay as aliases of Permissive.

### Core (breaking)

- `$ref` resolution is bounded by depth and size, so a configuration within every other limit can no longer trap the WASM stack or exhaust memory (#297). A rule that resolves deeper than `MAX_RESOLVED_DEPTH` (256 levels), or whose `$ref`s copy more than 1 MiB out of `$evaluators` (fan-out: an evaluator referring to the next one twice), fails only its flag; all flags together may copy at most 16× the configuration's size (at most 100 MB). Such a flag is a `PARSE_ERROR` at evaluation, with the limit as the message, in both validation and both evaluation modes. Before, a deep chain overflowed the stack in `update_state` / `prepare_flags`, failing the whole load, and fan-out ran out of memory.
- Behaviour change: rules resolving to 257–512 levels used to work in stateful mode when they compiled, but already failed in compile-cache mode (datavalue's 256-level parse cap); both modes now refuse them. Flags resolved after the budget is spent fail too if they have `$ref`s (flags are resolved in key order).
- `FeatureFlag` has a new field, `resolve_error`, and compile-cache payloads carry it as `resolveError` (only for such flags; other payloads and hashes are unchanged).
- Schema validation no longer overflows the WASM stack on deeply nested targeting rules (#303). About 70 levels of `{"!": {...}}` (and `{"!": [...]}` or `!` around `and`/`if` at the depth limit), all within `MAX_JSON_DEPTH`, trapped `update_state` / `prepare_flags` in both validation modes and retired the instance. A rule or `$evaluators` entry nested deeper than `MAX_RULE_DEPTH` (20 objects) is now a validation error at its path. Behaviour change: strict mode rejects such rules, including ones that used to load (e.g. `and` nested 21–63 deep); permissive mode loads them, as with any validation error (its warning goes to stderr, which WASM hosts do not see).
- The WASM module's shadow stack is 512 KiB instead of 1 MiB, so every instance is 8 pages (512 KiB) smaller; a compile-cache pool instance goes from 28 to 20 pages (#318). To fit it, `MAX_RULE_DEPTH` is 20 objects instead of 40, since schema validation is by far the deepest path (~20 KB of stack per operation). Behaviour change: strict mode rejects targeting rules and `$evaluators` entries nested 21–40 objects deep; permissive mode loads them. This also applies to native users (Rust API, Python PyO3). Published flag configurations nest at most 6 objects. Go's `TestStackHeadroom` measures every path at its limits and keeps it under 85% of the stack.

### .NET (breaking)

- Typed `EvaluateBoolean/String/Integer/Double/Object` return `EvaluationResult<T>`; the bare-value `EvaluateBool/String/Int/Double` are removed.
- `Variant` is `null` (was `""`) when absent; `FlagMetadata` is non-null.
- A null `flagKey` or `configJson` throws `ArgumentNullException` (null used to reach the module or fail unrelatedly).
- Context serialization failures and spawn/take failures are results (`INVALID_CONTEXT` or `GENERAL`); they used to throw. The oversized-context message lost its `Evaluation failed:` prefix.
- `UpdateState` throws `ObjectDisposedException` after `Dispose()`; `Dispose()` now waits for in-flight calls (the last one out frees the pool), and unexpected exceptions retire the instance.
- Type changes: `EvaluationResult.FlagMetadata` is non-nullable and `Variant` is `string?` (nullable-annotation breakage under `<Nullable>enable</Nullable>`, e.g. `result.Variant.Length`).
- Behaviour change: `EvaluateInteger` accepts `2.0` (the old `EvaluateInt` returned the default). A null variant value is a `TYPE_MISMATCH`, as in the core.

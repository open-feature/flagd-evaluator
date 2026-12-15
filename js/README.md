# flagd-evaluator JavaScript

TypeScript wrapper for the flagd-evaluator WASM module, running on the Node.js built-in
`WebAssembly` API (no runtime dependencies). One `FlagEvaluator` owns one WASM instance; static,
disabled and unknown flags are answered on the host without WASM.

> **Status:** the package (`@openfeature/flagd-wasm-evaluator`) is private and not published to
> npm. Use the wrapper from this repository: import `js/src/evaluator.ts` (see
> [Quick Start](#quick-start)).

## Requirements

- Node.js 22.12 or newer
- Rust toolchain with the `wasm32-unknown-unknown` target: the `.wasm` is not checked in under
  `js/` (it is git-ignored), `make wasm` builds it with `../scripts/build-wasm.sh` and copies it to
  `js/flagd_evaluator.wasm`

```bash
cd js
npm install
make wasm
```

## Quick Start

```typescript
import { FlagEvaluator } from "./src/evaluator.js"; // from js/; run with tsx or any TS-aware loader

const evaluator = await FlagEvaluator.create("flagd_evaluator.wasm");

const update = evaluator.updateState(JSON.stringify({
  flags: {
    "my-flag": {
      state: "ENABLED",
      defaultVariant: "off",
      variants: { on: true, off: false },
      targeting: {
        if: [{ "==": [{ var: "email" }, "admin@example.com"] }, "on", "off"],
      },
    },
  },
}));
if (!update.success) throw new Error(update.error);

const result = evaluator.evaluateFlag("my-flag", { email: "admin@example.com" });
// { value: true, variant: "on", reason: "TARGETING_MATCH" }

evaluator.dispose();
```

## API Reference

### `FlagEvaluator`

| Member | Description |
|--------|-------------|
| `static create(wasmPath: string, options?: CreateOptions): Promise<FlagEvaluator>` | Compile and instantiate the module at `wasmPath`, and per the [validation mode](#validation-modes) the validator module `flagd_validator.wasm` beside it (or at `options.validatorPath`). Rejects if a module is missing or lacks a required export (a `.wasm` of another version) |
| `static fromModule(source: WebAssembly.Module \| BufferSource, options?: FlagEvaluatorOptions): Promise<FlagEvaluator>` | Create an evaluator from a precompiled module or the module's bytes, without `node:fs` (available from both entries; see [Edge runtimes](#edge-runtimes-cloudflare-workers)). In `strict` and `permissive` mode, pass the validator module as `options.validator` |
| `updateState(configJson: string): UpdateStateResult` | Load a flag configuration, validated per the [validation mode](#validation-modes); the new state is used only on success |
| `evaluateFlag(flagKey: string, context?: Record<string, unknown>): EvaluationResult` | Evaluate a flag, returns the full result with the raw JSON value |
| `evaluateBoolean` / `evaluateString` / `evaluateNumber` / `evaluateObject` `(flagKey, context, defaultValue): EvaluationResult<T>` | Typed details; `evaluateObject<T>` takes the default's type as `T`. `flagKey` must be a string (a `TypeError` otherwise). A value of another type (an array for `evaluateObject`, or a number JavaScript cannot represent, such as `1e999`) is `ERROR` / `TYPE_MISMATCH` with the default and the flag's metadata; an error result or a flag without a value returns `defaultValue`. JavaScript has one number type, so there is no integer method |
| `getFlagSetMetadata(): Record<string, unknown>` | Flag-set metadata of the last successful `updateState` without `$`-prefixed keys, as a copy; `{}` before the first one |
| `dispose(): void` | Release the pre-allocated context buffer. Idempotent; every other method throws `FlagEvaluator: evaluator is disposed` afterwards |

### `FlagEvaluatorOptions`

| Option | Default | Description |
|--------|---------|-------------|
| `validationMode` | `"strict"` | `"strict"`, `"permissive"` or `"off"`: how `updateState` validates against the flagd schema (see [Validation modes](#validation-modes)) |
| `permissiveValidation` | `false` | Same as `validationMode: "permissive"`; an explicit `validationMode` wins |
| `validator` | none | The validator module (`flagd_validator.wasm`) as a `WebAssembly.Module` or bytes: required by `fromModule` in `strict` and `permissive` mode, ignored in `off`. `create` sets it from `validatorPath` unless given |
| `validatorPath` (`create` only) | `flagd_validator.wasm` beside `wasmPath` | Where `create` reads the validator module; never read in `off` mode |
| `onValidationWarnings` | `console.warn` | `(warnings: ValidationWarnings) => void`, called in `permissive` mode when the background validation finds schema errors; `warnings.errors` is a list of `{ path, message }` (`path` a JSON pointer, `""` for the root). An exception it throws is caught and logged with `console.warn` |

### Validation modes

| Mode | `updateState` | Schema errors |
|------|---------------|---------------|
| `strict` (default) | Validates what it loaded before publishing, in the validator module; an incremental update validates only the changed flags (`take_load_reduced`) | Reject the configuration (`success: false`, `error` the validator's `{"valid":false,"errors":[...]}` JSON); the current configuration keeps serving |
| `permissive` | Loads at once, without validation; validates afterwards, deferred with `setTimeout(0)` on a throwaway validator instance | Reported to `onValidationWarnings`; the configuration stays loaded |
| `off` | Loads without validation | Not checked: for configurations validated upstream |

Schema validation lives in its own WASM module, `flagd_validator.wasm` (#348); the evaluator
module `flagd_evaluator.wasm` loads and evaluates only. Which mode loads which:

| Mode | `flagd_validator.wasm` |
|------|------------------------|
| `strict` | Compiled at creation (`create` compiles both modules at once); creation fails when it is missing or lacks an export. Every update validates what it loaded with `validate_flags` in a fresh instance of it, before publishing: the whole configuration after a whole load; after an incremental load only what it loaded (`take_load_reduced`: the changed and new flags and everything that is not a flag). Load errors are reported first; an invalid update is rejected without a whole-load retry |
| `permissive` | Read at creation (`create` fails when it is missing), compiled on the first background validation; a module that fails to compile or lacks an export is logged with `console.warn` and the update stands. Each validation runs `validate_flags` on the whole configuration |
| `off` | Never read, compiled or instantiated |

Validator instances are spawned from a snapshot of one that validated an empty configuration, so
the schema is compiled once per evaluator.

Every other check applies in every mode: the size limit, the JSON depth limit, the parse, the
`$ref` budget and the resolved depth. In `permissive` mode, one validation runs at a time and only
the latest successful update is validated: an update supersedes a pending validation, and warnings
are only reported for the configuration that is serving. An update with the same configuration
as the latest validated one is not validated or reported again (a poller re-sending an invalid
configuration gets one report per change). `dispose()` drops a pending validation.

**`permissive` blocks the event loop while it validates.** The validation is deferred with
`setTimeout(0)`, not run in parallel: it runs on the event loop, after `updateState` returns, and
blocks it for the validation's whole duration, as long as a `strict` load's validation (seconds
for very large configurations, about 4 s for 13.5 MiB). `permissive` moves that stall out of
`updateState`; it does not remove it. For large configurations, use `off` and validate upstream
(in the pipeline that produces the configuration, or in a worker thread).

`dispose()` never waits for a validation: JavaScript runs one thread, so a validation in progress
has finished before `dispose()` can run, and a scheduled one is dropped. While a validation runs,
it holds a copy of the configuration and a throwaway validator-module instance,
on top of the serving instance; for a very large configuration that instance can be several times
the configuration's size.

> **Breaking:** in `permissive` mode, `updateState` no longer validates synchronously; schema
> errors arrive later through `onValidationWarnings` (by default a `console.warn`).
>
> **Breaking (#348):** validation needs the second module, `flagd_validator.wasm`. `create` finds
> it beside `wasmPath`, so ship both files. `fromModule` without `options.validator` throws in
> `strict` (the default) and `permissive` mode; only `off` works with the evaluator module alone.
> The evaluator module no longer exports `validate_flags` or `set_validation_mode`.

### `EvaluationResult`

| Field | Type | Description |
|-------|------|-------------|
| `value` | `unknown` (`T` for the typed methods) | The resolved value; `null` for errors (the typed methods return the default) |
| `variant` | `string?` | The resolved variant name; absent when there is none (and on a typed `TYPE_MISMATCH`) |
| `reason` | `string` | `STATIC`, `DEFAULT`, `TARGETING_MATCH`, `DISABLED` or `ERROR`; a `resolve` rule can set its own reason |
| `errorCode` | `string?` | Set with `ERROR`, e.g. `FLAG_NOT_FOUND`, `GENERAL` |
| `errorMessage` | `string?` | Set with `ERROR` |
| `flagMetadata` | `Record<string, unknown>?` | Flag metadata merged over the flag-set metadata |

A flag without a default variant whose targeting selects none resolves with `DEFAULT`, value
`null` and no variant: apply your own code default. Every call returns a fresh object (object and
array values and metadata are copies), so callers may modify results.

### `UpdateStateResult`

| Field | Type | Description |
|-------|------|-------------|
| `success` | `boolean` | Whether the configuration was loaded |
| `error` | `string \| null` | The reason when `success` is `false`; `null` on success |
| `changedFlags` | `string[]` | Flags added, removed or changed relative to the configuration that was serving (every flag on the first load), by each flag's 64-bit definition hash (not collision-resistant: a collision would hide a change), sorted by Unicode code point (UTF-8 byte order, as in every wrapper); empty when `success` is `false` |

## Edge runtimes (Cloudflare Workers)

The `./edge` entry (`@openfeature/flagd-wasm-evaluator/edge`, `src/edge.ts`) imports no Node
built-ins. It exports the same `FlagEvaluator` without `create(wasmPath)`; build it with
`FlagEvaluator.fromModule(module, { validator })` from precompiled `WebAssembly.Module`s. Workers
forbid compiling bytes at runtime, so import both `.wasm` files and let the runtime compile them
(in `off` mode the validator is not needed):

```typescript
import { FlagEvaluator } from "@openfeature/flagd-wasm-evaluator/edge";
import wasmModule from "./flagd_evaluator.wasm"; // a WebAssembly.Module under wrangler
import validator from "./flagd_validator.wasm";

const evaluator = await FlagEvaluator.fromModule(wasmModule, { validator });
evaluator.updateState(flagConfigJson);
const result = evaluator.evaluateFlag("my-flag", { targetingKey: "user-1" });
```

TypeScript needs a declaration for the `.wasm` import, for example in a `.d.ts` file:

```typescript
declare module "*.wasm" {
  const module: WebAssembly.Module;
  export default module;
}
```

Runtimes that allow compiling at runtime (Node, Deno, browsers) can also pass the module's bytes.

> **Consumed as TypeScript source.** The package is private and unpublished, and `exports` points
> at `src/*.ts` (with matching `types` conditions): use it from a monorepo or a vendored copy and
> let your bundler (wrangler, tsup, esbuild) compile it. Your own `tsc` also type-checks that
> source under your compiler flags. A `dist` build (JS plus `.d.ts`) is needed before publishing.

- **Size:** the module is 3.9 MB raw, about 1.1 MB gzip, within Workers script limits.
- **Memory:** an instance's linear memory is about 4.5 MiB plus ~4 KiB per flag (measured in the
  [#272 research](https://github.com/open-feature/flagd-evaluator/issues/272#issuecomment-7651927889),
  `results/views-coefficients.txt`), so the 128 MB isolate limit holds roughly 10,000 flags.
  `updateState` loads the configuration in a second instance next to the serving one, so peak
  memory during an update is roughly twice that.
- **Lifecycle:** the evaluator lives in module scope, per isolate. Create it once and reuse it
  across requests, but isolates are recycled: call `updateState` again on every cold start.
- **Time:** on Workers `Date.now()` only advances at I/O boundaries, so `$flagd.timestamp` can be
  stale within one request (a request without I/O sees the time the request started).

## Error Behaviour

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

Evaluation errors are returned, not thrown:

- Unknown flag: `reason: "ERROR"`, `errorCode: "FLAG_NOT_FOUND"` (with the flag-set metadata, without `$` keys); before the first successful `updateState` the message says the state is not initialized.
- A WASM trap during evaluation: `errorCode: "GENERAL"`; the instance is replaced from the snapshot, so the next evaluation works.
- A context that cannot be serialized (a cycle, a `BigInt`) or exceeds the size limit: `errorCode: "INVALID_CONTEXT"`.
- A failed `updateState` (invalid configuration, a configuration over the size limit, or a trap while loading) returns `success: false` with `error`; the previous configuration keeps serving.

Thrown errors are caller misuse only: `create` for a missing file or a module without the required exports, a `flagKey` that is not a string (`TypeError`), and any method after `dispose`. An empty key is a `FLAG_NOT_FOUND` result.

## Limits

| Input | Maximum |
|-------|---------|
| Serialized context sent for a targeting flag (its required keys only; static, disabled and unknown flags are never serialized) | 1 MiB |
| Flag configuration | 100 MiB |

## How It Works

- `updateState` loads the configuration (`load_flags_since`) in a spawned instance, validates
  what it loaded (in `strict` mode, see [Validation modes](#validation-modes)),
  and swaps it in (with a new snapshot and host-side cache) only on success:
  - after the first load, only the flags that changed are loaded (#330), in an instance spawned
    from the current snapshot, which holds the others; the host keeps a 24-byte reuse token per
    flag for it, and asks first (`load_flags_since_possible`, in the serving instance, which the update
    replaces) whether the module would load them, so an update that loads whole copies no
    snapshot;
  - the first load, and any update where that is not possible (most flags or a top-level member
    changed, a rejection, the flag count fell below 3/4 of the last whole load's, or that
    instance's memory is over the last whole load's snapshot, scaled up for flags added), loads
    the whole configuration in an instance spawned from the loader snapshot (an instance
    after setup that has loaded an empty configuration, with no flags in it). WASM memory never shrinks, so a generation's snapshot is so at most a
    whole load's of 4/3 of its flags. `incrementalStats()` counts the incremental updates and
    the attempts that failed with an error (each then loaded the whole configuration).
- Static and disabled flags are answered from `preEvaluated`; unknown flags from the host. Only targeting flags call WASM.
- The host sends only each flag's `requiredContextKeys`; the core adds `$flagd.flagKey` and `$flagd.timestamp` (no default `targetingKey`).
- An evaluation is one WASM call (`evaluate_by_index_bin`) returning an `i32` code that the host rebuilds with the variant table.
- WASM memory never shrinks: an instance whose memory grows past twice the snapshot is replaced after the evaluation.

There is **no instance pool and no compile cache** (unlike Java, Go and .NET): one instance per `FlagEvaluator`, evaluated synchronously. JavaScript runs one thread, so use one `FlagEvaluator` per worker thread if you need parallelism.

## Build & Test

```bash
cd js
make wasm    # build the WASM modules and copy them to js/flagd_evaluator.wasm and js/flagd_validator.wasm
make build   # make wasm, then tsc --noEmit
make test    # make wasm, then vitest run
make bench   # make wasm, then the unified benchmark
```

The tests include the golden results: every flag of the shared fixtures is compared with the core's results (`../tests/fixtures/evaluation-golden.jsonl`). `make bench` implements the cross-language suite in [`benchmarks/shared/SPEC.md`](../benchmarks/shared/SPEC.md).

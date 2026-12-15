# flagd-evaluator for Python

Python bindings for [flagd-evaluator](../README.md). The package `openfeature-flagd-evaluator`
provides the module `flagd_evaluator`, a native extension built with [PyO3](https://pyo3.rs) and
[maturin](https://www.maturin.rs) (abi3, Python 3.10 or later). It calls the Rust core directly:
no WASM runtime.

The directory also holds `flagd_evaluator_wasm`, a `WasmFlagEvaluator` with the same methods,
signatures and results as `FlagEvaluator` (the tests run against both). It
runs the shared `flagd_evaluator.wasm`, and `flagd_validator.wasm` for schema validation, on
[wasmtime-py](https://github.com/bytecodealliance/wasmtime-py).
It is not part of the package: it exists for the WASM tests and the benchmark comparison.

## Usage

```python
import json
from flagd_evaluator import FlagEvaluator

evaluator = FlagEvaluator()              # strict: rejects configs that fail the flagd schema
evaluator.update_state(json.dumps({
    "flags": {
        "myFlag": {
            "state": "ENABLED",
            "variants": {"on": True, "off": False},
            "defaultVariant": "on",
        }
    }
}))

evaluator.evaluate_boolean("myFlag", {}, False)
# {'value': True, 'variant': 'on', 'reason': 'STATIC', 'errorCode': None,
#  'errorMessage': None, 'flagMetadata': {}}
evaluator.evaluate("myFlag", {"targetingKey": "user-1"})
# {'value': True, 'variant': 'on', 'reason': 'STATIC', ...}
```

## API

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

### Validation modes

`FlagEvaluator(permissive=False, *, validation_mode=None, on_validation_warnings=None)` (and
`WasmFlagEvaluator` with the same keyword arguments):

| `validation_mode` | Behavior |
|-------------------|----------|
| `"strict"` (default) | `update_state` validates against the flagd schema and rejects an invalid configuration (`success: False`). |
| `"permissive"` | `update_state` loads at once, without the schema, and the configuration is validated in the background. Schema errors arrive later through `on_validation_warnings`. |
| `"off"` | No schema validation, for configurations validated upstream. |

Every mode still applies the limits that do not need the schema: the size limit, the JSON depth
limit, the parse, the `$ref` budget and the resolved depth. The rule depth limit is part of the
schema, so Permissive and Off do not apply it. `permissive=True` is an alias for `validation_mode="permissive"`; combined with
another `validation_mode` it raises `ValueError`.

`on_validation_warnings(errors)` is called in Permissive mode only, from a background thread,
with a list of `{"path": ..., "message": ...}` dicts when the latest successful update failed the
schema. A newer update supersedes a pending or running validation, so only the latest
configuration is reported; an update identical to the previous one (the same bytes) is not
validated or reported again. The default handler logs a warning on the `flagd_evaluator` logger; a
handler that raises is logged there too. Each evaluator has at most one validation thread
(started on the first update); it holds no configuration while idle.

- **`close()` blocks** while a validation or a handler call is in flight: up to one validation,
  seconds for a very large configuration. It drops a pending validation, every `close()` call
  waits, and no handler is called after it returns.
- **Memory:** a validation in flight holds one copy of the configuration; the WASM evaluator's
  also holds a throwaway instance of the validation module spawned from its warm snapshot,
  outside the serving instance, which for a very large configuration can be several times its size.
- **Collection:** the validation thread reaches the handler only weakly, so an evaluator that is
  never closed is collected (and its thread exits) even when its handler refers back to it, for
  example a bound method of the object that owns the evaluator.
- **Fork:** after `os.fork()` (gunicorn `--preload`, `multiprocessing`), the child starts its own
  validation thread on its next update; the parent's thread is not inherited.
- **WASM (#348):** the schema lives in a second module, `flagd_validator.wasm` (exports
  `validate_flags`); `flagd_evaluator.wasm` no longer validates. Each
  `WasmFlagEvaluator` compiles the validation module on its own engine:
  - Strict: at construction, on a thread alongside the evaluator module (joined before the
    constructor returns). Each `update_state` validates what it loaded before publishing, in a
    throwaway validator instance (#362): an incremental update validates only the changed flags,
    with everything that is not a flag (`take_load_reduced`), a whole load the whole
    configuration. A configuration the evaluator module rejects is reported first. An invalid
    configuration is rejected (the current one keeps serving, and an invalid incremental update
    is not loaded whole) with the module's result as `error`, the JSON text
    `{"valid": false, "errors": [{"path", "message"}]}`.
  - Permissive: lazily, in the background thread on its first job; a failure there is logged and
    retried on the next job.
  - Off: never; the file need not exist.

  A validation module with imports or without one of those exports raises `RuntimeError` naming
  `flagd_validator.wasm` where it is compiled (construction in Strict).

**Breaking (#341):** in Permissive mode `update_state` no longer validates synchronously; the
warnings arrive later through the handler, `close()` blocks while a validation or handler call is
in flight, and the WASM evaluator refuses a module without `validate_flags`.

**Breaking (#348):** the WASM evaluator needs `flagd_validator.wasm` next to
`flagd_evaluator.wasm` in Strict and Permissive mode, and the evaluator module no longer exports
`set_validation_mode` or `validate_flags`.

| Method | Returns |
|--------|---------|
| `update_state(config: str)` | The `update_state` response as a dict (`success`, `error`, `changedFlags`). `config` is JSON or YAML text (JSON when it starts with `{`). Bad data never raises: an invalid configuration, YAML that cannot be parsed and (WASM) a trap or undecodable output while loading give `success: False` with the message in `error`, and the previous configuration keeps serving. |
| `evaluate(flag_key, context: dict)` | The core's raw result dict: `value`, `reason` and, when set, `variant`, `errorCode`, `errorMessage`, `flagMetadata`. |
| `evaluate_boolean` / `evaluate_string` / `evaluate_integer` / `evaluate_float` / `evaluate_object` `(flag_key, context, default_value)` | The details dict, always with all of `value`, `variant`, `reason`, `errorCode`, `errorMessage` (`None` when unset) and `flagMetadata` (`{}` when unset). |
| `get_flag_set_metadata()` | A copy of the flag-set metadata of the last successful `update_state`, without `$`-prefixed keys (`{}` before the first). |
| `close()` | Releases the state. Idempotent; every later call raises `RuntimeError("evaluator is closed")`. |

The typed methods apply the contract's [coercion rule](../ARCHITECTURE.md#coercion-rule):
`evaluate_integer` accepts a number with an integral value in the i64 range (`2.0` is `2`; `1.5`,
out-of-range values and `True` are not integers), `evaluate_float` any number (as a `float`),
`evaluate_object` only a dict, and `evaluate_boolean` / `evaluate_string` only their own type.
Any other value is `reason: "ERROR"`, `errorCode: "TYPE_MISMATCH"`, with `default_value` as value
and the flag's metadata. On any error, and when the flag has no value (disabled, or no default
variant, including targeting that returned `null` without one), `value` is `default_value` and
`variant` is `None`. `default_value` is returned as given: the same object, neither converted
nor checked. Targeting that returns `null` with a default variant resolves to that variant
(`DEFAULT`).

Errors are results, not exceptions: an unknown flag, a rule error, or a context that breaks the
context rule (`INVALID_CONTEXT`). Both evaluators apply the same rule to the values they convert,
which are only the keys a flag's rule reads when they are known (`$flagd` is never read):
containers are `dict`, `list` and `tuple` only, with `str` keys, nesting at most 128 levels counting the context itself (a
cycle hits the limit); scalars are `None`, `bool`, `str` (valid UTF-8), `int` in
`[-2^63, 2^64)` and finite `float`s. A context over 1 MB, measured on the filtered context as a WASM host
sends it, is `INVALID_CONTEXT` too. Only caller misuse raises: a `flag_key` that isn't a
`str` or a `context` that isn't a dict (`TypeError`), and any call after `close()`
(`RuntimeError`).

`reason` is the core's reason, except that the core's `FALLBACK` (no variant, no value) is
reported as `DEFAULT`. A `resolve` rule's reason is passed through as is, even when spelled like
a standard one, and its metadata is merged into `flagMetadata`. Whether a result is an error
depends only on `errorCode`.

The module function `evaluate_targeting(targeting: dict, context: dict)` evaluates a JSON Logic
rule with the flagd operators and returns `{"success", "result", "error"}`.

`FlagEvaluator` answers static and disabled flags from the pre-evaluated results of
`update_state`, converts only a flag's `requiredContextKeys` from the context dict, and adds
`$flagd` itself (no default `targetingKey`; see [Context](../ARCHITECTURE.md#wasm-exports) in
ARCHITECTURE.md).

`WasmFlagEvaluator(permissive=False)` takes the configuration as JSON or YAML text, evaluates through the
binary exports (`evaluate_by_index_bin`, `binary_result_message`, with the variant table from
`load_flags`; see
[Binary Evaluation Result](../ARCHITECTURE.md#binary-evaluation-result)) and passes the current
time as the `timestamp` argument. One instance per evaluator, calls serialized by a lock;
`close()` drops the instance, the snapshots and the host-side caches. It refuses a module that has imports or lacks an export it calls.

The module is compiled once, and a replacement instance is spawned from a snapshot of the serving
instance's memory (instantiated, memory grown to the snapshot's page count, snapshot written in).
The native evaluator's `update_state` loads only the flags that changed since its configuration
(#330), by a 24-byte reuse token it keeps per flag, with the result of a whole load (changed
flags included); a change to `$evaluators` or the flag-set metadata, changed flags over half
of the configuration, or a rejection, loads the whole configuration. After an incremental load
the wrapper updates its caches (pre-evaluated results, required context keys) for the loaded
and removed flags only; finding the changed flags still hashes the whole configuration text,
so an update stays O(configuration size), only with a much smaller constant. The WASM
evaluator's `update_state` does the same (#331) with the module's `load_flags_since`: the
wrapper keeps the reuse tokens, and loads only the changed flags in an instance spawned from the
current snapshot, which holds the others, then merges its caches. In Strict mode it validates
first (see Validation modes). It loads the whole configuration (`load_flags_since` without
tokens) in a fresh instance spawned from the loader snapshot (an instance after setup that has
loaded an empty configuration, and holds no configuration) when the module refuses (the cases
above), and when the set shrank below 3/4 of the last whole load's flags or the instance's memory
grew past the last whole load's (scaled up for flags added): WASM memory never shrinks, so this
bound keeps a generation's snapshot near a whole load's size. It swaps the instance in, with its snapshot and the host caches, only on success;
evaluations go on with the serving instance while it loads. `changedFlags` is computed on the host
from each flag's 64-bit definition hash: the flags added, removed or changed since the
configuration that was serving (every flag on the first load), sorted by Unicode code point (UTF-8
byte order, the same in every wrapper). The hash is not collision-resistant; a collision would
hide a change, which assumes trusted configuration sources. An evaluation that traps returns `ERROR`/`GENERAL` and the
instance is replaced from the snapshot, as is an instance whose memory grows past twice the
snapshot.

## Stack size

The native extension validates a flag configuration (`update_state`) on the calling thread, with
PyO3 holding no thread of its own. Validation recurses: about 35 KiB of native stack per nested rule
operation, up to ~700 KiB for a rule at the maximum depth (20 levels, an array inside an array
counts as one; the worst shape, a chain of `{"!":[...]}`). Call it on a thread with at least 1 MiB of stack,
preferably 2 MiB or more. The main thread (8 MiB) and `threading` threads on Linux and macOS (8 MiB)
are fine. On Windows a thread gets 1 MiB, which is thin; set `threading.stack_size(2 << 20)` before
starting it. A smaller `threading.stack_size()` or musl's 128 KiB default thread stack overflows,
and a stack overflow aborts the interpreter (#313).

This applies to the native extension only. The WASM wrappers (Go, Java, .NET, JavaScript, and
`flagd_evaluator_wasm` here) validate on the module's own 512 KiB shadow stack, which a rule at the
limit uses 68% of, and are not affected.

## Development

```bash
cd python
uv sync --group dev                  # creates .venv with maturin, pytest, mypy
source .venv/bin/activate
maturin develop                      # build and install the extension (release-py profile, panic = unwind)
pytest tests/ -v --ignore=tests/test_wasm_evaluator.py
```

The WASM tests need `wasmtime` (`uv sync --group dev --group wasm`) and both modules next to the wrapper:

```bash
../scripts/build-wasm.sh
cp ../target/wasm32-unknown-unknown/release/flagd_evaluator.wasm \
   ../target/wasm32-unknown-unknown/release/flagd_validator.wasm flagd_evaluator_wasm/
pytest tests/test_wasm_evaluator.py tests/test_validation_mode.py tests/test_incremental.py tests/test_golden_results.py tests/test_typed_golden.py tests/test_basic.py tests/test_flag_evaluation.py -v
```

`tests/test_typed_golden.py` runs both evaluators' typed methods against the typed-evaluation
golden fixture (`tests/fixtures/typed-golden.jsonl`, see
[Typed-evaluation golden fixture](../ARCHITECTURE.md#typed-evaluation-golden-fixture)).
`tests/test_golden_results.py` compares both evaluators, the native `FlagEvaluator` and
`WasmFlagEvaluator`, with the golden results (`tests/fixtures/evaluation-golden.jsonl`, see
[Golden results](../ARCHITECTURE.md#golden-results-per-wrapper)); an evaluator that isn't built
is skipped, and without the `testbed` submodule only the edge-case fixture is compared.
`tests/test_wasm_evaluator.py` also checks the binary results behind the golden comparison and
that the module has no imports. CI (`.github/workflows/ci.yml`) runs the native and the WASM tests as separate jobs;
`python-wheels.yml` builds the wheels and the sdist.

## Benchmarks

`benchmarks/unified/` implements the cross-language comparison of
[benchmarks/shared/SPEC.md](../benchmarks/shared/SPEC.md): the PyO3 bindings, the WASM wrapper
and the published `openfeature-flagd-core`. Run it from the repository root:

```bash
benchmarks/run-python.sh [variant]             # writes benchmarks/results/python-<variant>.json
BENCH_SMOKE=1 benchmarks/run-python.sh smoke   # quick sanity run, not for published numbers
```

Results are in [BENCHMARKS.md](../BENCHMARKS.md).

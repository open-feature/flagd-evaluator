# flagd-evaluator for Python

Python bindings for [flagd-evaluator](../README.md). The package `openfeature-flagd-evaluator`
provides the module `flagd_evaluator`, a native extension built with [PyO3](https://pyo3.rs) and
[maturin](https://www.maturin.rs) (abi3, Python 3.10 or later). It calls the Rust core directly:
no WASM runtime.

The directory also holds `flagd_evaluator_wasm`, a `WasmFlagEvaluator` with the same methods,
signatures and results as `FlagEvaluator` (the tests run against both), except that there is no `get_flag_set_metadata`. It
runs the shared `flagd_evaluator.wasm` on [wasmtime-py](https://github.com/bytecodealliance/wasmtime-py).
It is not part of the package: it exists for the WASM tests and the benchmark comparison.

## Usage

```python
import json
from flagd_evaluator import FlagEvaluator

evaluator = FlagEvaluator()              # FlagEvaluator(permissive=True) accepts invalid configs
evaluator.update_state(json.dumps({
    "flags": {
        "myFlag": {
            "state": "ENABLED",
            "variants": {"on": True, "off": False},
            "defaultVariant": "on",
        }
    }
}))

evaluator.evaluate_bool("myFlag", {}, False)  # True
evaluator.evaluate("myFlag", {"targetingKey": "user-1"})
# {'value': True, 'variant': 'on', 'reason': 'STATIC', ...}
```

## API

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

`FlagEvaluator(permissive=False)`: strict validation rejects configurations that fail the flagd
schema; permissive validation accepts them.

| Method | Returns |
|--------|---------|
| `update_state(config: str)` | The `update_state` response as a dict (`success`, `error`, `changedFlags`, `preEvaluated`, `requiredContextKeys`, `flagIndices`, `flagSetMetadata`). `config` is JSON or YAML text (JSON when it starts with `{`). An invalid configuration does not raise: `success` is `False` and `error` holds the message. Only YAML that cannot be parsed raises `ValueError`. |
| `evaluate(flag_key, context: dict)` | The result dict: `value`, `reason` and, when set, `variant`, `errorCode`, `errorMessage`, `flagMetadata`. Errors (unknown flag, rule errors) are results, not exceptions. |
| `evaluate_bool` / `evaluate_string` / `evaluate_int` / `evaluate_float` `(flag_key, context, default_value)` | The value, or `default_value` when the result has an error or a value of another type. |
| `get_flag_set_metadata()` | The flag-set metadata of the last `update_state`. |

`reason` is the core's reason, except that the core's `FALLBACK` (no variant, no value) is
reported as `DEFAULT`. A `resolve` rule's reason is passed through as is, even when spelled like
a standard one, and its metadata is merged into `flagMetadata`. Whether a result is an error
depends only on `errorCode`.

The module function `evaluate_targeting(targeting: dict, context: dict)` evaluates a JSON Logic
rule with the flagd operators and returns `{"success", "result", "error"}`.

`FlagEvaluator` answers static and disabled flags from the `preEvaluated` results of
`update_state`, converts only a flag's `requiredContextKeys` from the context dict, and adds
`$flagd` and `targetingKey` itself (see [Context](../ARCHITECTURE.md#wasm-exports) in
ARCHITECTURE.md).

`WasmFlagEvaluator(permissive=False)` takes the configuration as a dict, evaluates through the
binary exports (`evaluate_by_index_bin`, `variant_table`, `binary_result_message`, see
[Binary Evaluation Result](../ARCHITECTURE.md#binary-evaluation-result)) and passes the current
time as the `timestamp` argument. One instance per evaluator, calls serialized by a lock;
`close()` drops the instance, the snapshot and the host-side caches; evaluations and updates
after it raise `RuntimeError("evaluator is closed")`. It refuses a module that has imports or lacks an export.

The module is compiled once, and a replacement instance is spawned from a snapshot of the serving
instance's memory (instantiated, memory grown to the snapshot's page count, snapshot written in).
`update_state` loads and validates a configuration in a fresh instance spawned from the snapshot
and swaps it in, with its snapshot and the host caches, only on success; evaluations go on with
the serving instance while it loads. An evaluation that traps returns `ERROR`/`GENERAL` and the
instance is replaced from the snapshot, as is an instance whose memory grows past twice the
snapshot.

## Development

```bash
cd python
uv sync --group dev                  # creates .venv with maturin, pytest, wasmtime, openfeature-flagd-core
source .venv/bin/activate
maturin develop                      # build and install the extension (release-py profile, panic = unwind)
pytest tests/ -v --ignore=tests/test_wasm_evaluator.py
```

The WASM tests need the module next to the wrapper:

```bash
../scripts/build-wasm.sh
cp ../target/wasm32-unknown-unknown/release/flagd_evaluator.wasm flagd_evaluator_wasm/
pytest tests/test_wasm_evaluator.py tests/test_golden_results.py -v
```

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

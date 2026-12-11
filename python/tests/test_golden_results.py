"""The golden results, compared with both Python evaluators: the native PyO3
binding (``FlagEvaluator``) and the WASM wrapper (``WasmFlagEvaluator``).

An evaluator that isn't available is skipped: the native binding needs
``maturin develop``, the WASM wrapper needs ``flagd_evaluator.wasm`` in
``flagd_evaluator_wasm/``.
"""

import json
from pathlib import Path

import pytest

from golden import golden_mismatches, min_checks

_WASM = Path(__file__).resolve().parents[1] / "flagd_evaluator_wasm" / "flagd_evaluator.wasm"


def _native():
    flagd_evaluator = pytest.importorskip("flagd_evaluator")
    evaluator = flagd_evaluator.FlagEvaluator(permissive=True)

    def load(path, text):
        assert evaluator.update_state(text)["success"], path

    yield load, evaluator.evaluate


def _wasm():
    pytest.importorskip("wasmtime")
    if not _WASM.exists():
        pytest.skip(f"{_WASM} is not built")
    from flagd_evaluator_wasm import WasmFlagEvaluator

    evaluator = WasmFlagEvaluator(permissive=True)

    def load(path, text):
        state = evaluator.update_state(json.loads(text))
        assert state["success"], f"{path}: {state.get('error')}"

    yield load, evaluator.evaluate
    evaluator.close()


@pytest.fixture(scope="module", params=[_native, _wasm], ids=["native", "wasm"])
def evaluator(request):
    """(load, evaluate) of one evaluator, see ``golden.golden_mismatches``."""
    yield from request.param()


def test_matches_the_golden_results(evaluator):
    mismatches, checked = golden_mismatches(*evaluator)
    assert not mismatches, (len(mismatches), mismatches[:5])
    assert checked > min_checks()


@pytest.mark.parametrize(
    "broken",
    [
        pytest.param(lambda r: r.pop("flagMetadata", None), id="drops-metadata"),
        pytest.param(lambda r: r.pop("errorMessage", None), id="drops-message"),
        pytest.param(
            lambda r: r.update(reason="DEFAULT") if r["reason"] == "TARGETING_MATCH" else None,
            id="wrong-reason",
        ),
        pytest.param(
            lambda r: r.update(value=not r["value"]) if isinstance(r.get("value"), bool) else None,
            id="wrong-value",
        ),
        pytest.param(lambda r: r.pop("variant", None), id="drops-variant"),
    ],
)
def test_comparison_catches_a_wrong_result(evaluator, broken):
    load, evaluate = evaluator

    def broken_evaluate(flag, context):
        result = evaluate(flag, context)
        broken(result)
        return result

    mismatches, _ = golden_mismatches(load, broken_evaluate)
    assert mismatches

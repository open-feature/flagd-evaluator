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

    yield load, evaluator.evaluate, evaluator


def _wasm():
    pytest.importorskip("wasmtime")
    if not _WASM.exists():
        pytest.skip(f"{_WASM} is not built")
    from flagd_evaluator_wasm import WasmFlagEvaluator

    evaluator = WasmFlagEvaluator(permissive=True)

    def load(path, text):
        state = evaluator.update_state(json.loads(text))
        assert state["success"], f"{path}: {state.get('error')}"

    yield load, evaluator.evaluate, evaluator
    evaluator.close()


@pytest.fixture(scope="module", params=[_native, _wasm], ids=["native", "wasm"])
def evaluator(request):
    """(load, evaluate, evaluator) of one evaluator, see ``golden.golden_mismatches``."""
    yield from request.param()


def test_matches_the_golden_results(evaluator):
    load, evaluate, _ = evaluator
    mismatches, checked = golden_mismatches(load, evaluate)
    assert not mismatches, (len(mismatches), mismatches[:5])
    assert checked > min_checks()


def test_typed_methods_return_the_golden_value_or_the_default(evaluator):
    """evaluate_bool/string/int/float return the golden value, and the caller's
    default for an error. They are compared with ``evaluate``, which the test
    above compares with the golden results."""
    load, evaluate, typed = evaluator
    methods = {
        bool: (typed.evaluate_bool, None),
        str: (typed.evaluate_string, "golden-default"),
        int: (typed.evaluate_int, -987654),
        float: (typed.evaluate_float, -9876.5),
    }
    # Known: the native evaluate_int returns the default for an integer beyond
    # i64, see test_native_evaluate_int_returns_an_integer_beyond_i64.
    native = type(typed).__name__ == "FlagEvaluator"
    wrong = []
    seen = set()

    def typed_evaluate(flag, context):
        result = evaluate(flag, context)
        value = result.get("value")
        if type(value) in methods:
            method, default = methods[type(value)]
            if default is None:
                default = not value
            want = default if "errorCode" in result else value
            got = method(flag, context, default)
            known = native and type(value) is int and not -(2**63) <= value < 2**63
            if (type(got), got) != (type(want), want) and not known:
                wrong.append((flag, context, got, want))
            seen.add(type(value))
        return result

    golden_mismatches(load, typed_evaluate)
    assert not wrong, (len(wrong), wrong[:5])
    assert seen == set(methods)


@pytest.mark.xfail(
    strict=True,
    reason="the native evaluate_int reads the value as i64 and returns the default "
    "for an integer beyond it (python/src/lib.rs); the WASM wrapper returns the value",
)
def test_native_evaluate_int_returns_an_integer_beyond_i64():
    native = pytest.importorskip("flagd_evaluator").FlagEvaluator(permissive=True)
    big = 12345678901234567890  # as in tests/fixtures/binary-result-edge-flags.json
    flag = {"state": "ENABLED", "variants": {"big": big}, "defaultVariant": "big"}
    native.update_state(json.dumps({"flags": {"big": flag}}))
    assert native.evaluate("big", {})["value"] == big
    assert native.evaluate_int("big", {}, 0) == big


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
    load, evaluate, _ = evaluator

    def broken_evaluate(flag, context):
        result = evaluate(flag, context)
        broken(result)
        return result

    mismatches, _ = golden_mismatches(load, broken_evaluate)
    assert mismatches

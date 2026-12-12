"""The golden results, compared with both Python evaluators: the native PyO3
binding (``FlagEvaluator``) and the WASM wrapper (``WasmFlagEvaluator``).

An evaluator that isn't available is skipped, or fails when CI requires it
(see ``conftest.py``).
"""

import json
from pathlib import Path

import pytest

from conftest import native_class, wasm_class
from golden import GOLDEN, ROOT, canonical, golden_mismatches, min_checks

def _native():
    evaluator = native_class()(permissive=True)

    def load(path, text):
        assert evaluator.update_state(text)["success"], path

    yield load, evaluator.evaluate, evaluator


def _wasm():
    evaluator = wasm_class()(permissive=True)

    def load(path, text):
        assert evaluator.update_state(text)["success"], path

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


@pytest.mark.parametrize("make", [native_class, wasm_class], ids=["native", "wasm"])
def test_disabled_flag_answered_on_the_host_is_golden(make):
    """A disabled flag is answered on the host from preEvaluated (no WASM call
    for the WASM wrapper): the cached entry and every evaluation of it are the
    golden result (DISABLED, no error code, no variant, the flag's metadata)."""
    path = "tests/fixtures/binary-result-edge-flags.json"
    expected = next(c for c in GOLDEN["configs"] if c["path"] == path)["results"]["disabled"]
    assert len(expected) == len(GOLDEN["contexts"])
    evaluator = make()(permissive=True)
    update = evaluator.update_state((ROOT / path).read_text())
    assert update["success"], update
    if hasattr(evaluator, "_pre_evaluated"):  # the WASM wrapper's host cache
        assert canonical(evaluator._pre_evaluated["disabled"]) == canonical(expected[0])

    wasm_calls = []
    if hasattr(evaluator, "_evaluate_binary"):
        assert "disabled" in evaluator._pre_evaluated
        real = evaluator._evaluate_binary
        evaluator._evaluate_binary = lambda *a: wasm_calls.append(a) or real(*a)
    try:
        for context, want in zip(GOLDEN["contexts"], expected):
            assert want["reason"] == "DISABLED"
            assert not {"errorCode", "errorMessage", "variant"} & want.keys(), want
            assert canonical(evaluator.evaluate("disabled", context or {})) == canonical(want)
        assert evaluator.evaluate_bool("disabled", {}, False) is False
    finally:
        if hasattr(evaluator, "close"):
            evaluator.close()
    assert not wasm_calls, "a disabled flag is answered on the host"

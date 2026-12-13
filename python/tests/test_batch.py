"""evaluate_all: the results of every flag of the configuration for one
context, for both Python evaluators (native PyO3 binding and WASM wrapper).

Each result must equal the golden result and what ``evaluate`` gives.
"""

import json

import pytest

from conftest import native_class, wasm_class
from golden import GOLDEN, ROOT, canonical, min_checks

CONFIG = json.dumps(
    {
        "flags": {
            "static": {"state": "ENABLED", "variants": {"on": True, "off": False}, "defaultVariant": "on"},
            "off": {"state": "DISABLED", "variants": {"on": True, "off": False}, "defaultVariant": "on"},
            "tier": {
                "state": "ENABLED",
                "variants": {"gold": "g", "none": "n"},
                "defaultVariant": "none",
                "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "gold", "none"]},
            },
            "region": {
                "state": "ENABLED",
                "variants": {"eu": "eu", "us": "us"},
                "defaultVariant": "us",
                "metadata": {"owner": "team"},
                "targeting": {"if": [{"in": [{"var": "region"}, ["de", "fr"]]}, "eu", "us"]},
            },
        }
    }
)


@pytest.fixture(params=[native_class, wasm_class], ids=["native", "wasm"])
def evaluator(request):
    evaluator = request.param()(permissive=True)
    yield evaluator
    evaluator.close()


def nested(depth):
    value = "x"
    for _ in range(depth):
        value = [value]
    return value


# A value under a key no rule reads: the full context cannot be used as a
# whole, the filtered contexts of the flags can.
BAD_UNREAD_VALUES = {
    "nan": float("nan"),
    "too-deep": nested(500),
    "oversized": "x" * (1024 * 1024 + 10),
    "not-json": object(),
}


def test_batch_matches_the_golden_results(evaluator):
    checked = 0
    for config in GOLDEN["configs"]:
        path = ROOT / config["path"]
        if not path.exists():
            continue
        assert evaluator.update_state(path.read_text())["success"], config["path"]
        for i, context in enumerate(GOLDEN["contexts"]):
            # Twice: the first call may compile, the second hits.
            for _ in range(2):
                results = evaluator.evaluate_all(context or {})
                # The golden file also holds one flag the configuration lacks.
                flags = {k: v for k, v in config["results"].items() if k != GOLDEN["missingFlag"]}
                assert set(results) == set(flags), config["path"]
                for flag, expected in flags.items():
                    want = expected[i]
                    if want["reason"] == "FALLBACK" and "variant" not in want:
                        want = {**want, "reason": "DEFAULT"}
                    assert canonical(results[flag]) == canonical(want), (config["path"], flag, context)
                    checked += 1
    assert checked > min_checks()


def test_batch_equals_per_flag_evaluation(evaluator):
    assert evaluator.update_state(CONFIG)["success"]
    for context in ({}, {"tier": "gold"}, {"tier": "x", "region": "de"}, {"region": "fr", "extra": [1, {"a": 2}]}):
        results = evaluator.evaluate_all(context)
        assert sorted(results) == ["off", "region", "static", "tier"]
        for flag, result in results.items():
            assert canonical(result) == canonical(evaluator.evaluate(flag, context))
    assert results["off"]["reason"] == "DISABLED"


@pytest.mark.parametrize("bad", BAD_UNREAD_VALUES.values(), ids=BAD_UNREAD_VALUES.keys())
def test_context_that_cannot_be_sent_whole_falls_back_to_per_flag(evaluator, bad):
    assert evaluator.update_state(CONFIG)["success"]
    context = {"tier": "gold", "region": "de", "junk": bad}
    expected = {flag: evaluator.evaluate(flag, context) for flag in ("static", "off", "tier", "region")}
    # The rules' own keys are fine: no error, whatever sits under "junk".
    assert expected["tier"]["reason"] == "TARGETING_MATCH" and "errorCode" not in expected["tier"]
    results = evaluator.evaluate_all(context)
    assert {k: canonical(v) for k, v in results.items()} == {k: canonical(v) for k, v in expected.items()}


def test_a_bad_value_under_a_read_key_is_that_flags_error_only(evaluator):
    assert evaluator.update_state(CONFIG)["success"]
    context = {"tier": float("nan"), "region": "de"}
    results = evaluator.evaluate_all(context)
    assert results["tier"]["errorCode"] == "INVALID_CONTEXT"
    assert results["region"]["variant"] == "eu"
    assert results["static"]["reason"] == "STATIC"


def test_empty_before_the_first_configuration(evaluator):
    assert evaluator.evaluate_all({}) == {}
    assert not evaluator.update_state("{not json")["success"]
    assert evaluator.evaluate_all({}) == {}


def test_results_are_the_callers_own(evaluator):
    config = {
        "flags": {
            "obj": {"state": "ENABLED", "variants": {"a": {"k": [1]}}, "defaultVariant": "a", "metadata": {"m": 1}},
            "t": {
                "state": "ENABLED",
                "variants": {"a": {"k": [1]}, "b": {"k": [2]}},
                "defaultVariant": "a",
                "targeting": {"if": [{"==": [{"var": "x"}, 1]}, "b", "a"]},
            },
        }
    }
    assert evaluator.update_state(json.dumps(config))["success"]
    first = evaluator.evaluate_all({"x": 1})
    for result in first.values():
        result["value"]["k"].append("mutated")
        result.setdefault("flagMetadata", {})["m"] = "mutated"
        result["reason"] = "mutated"
    second = evaluator.evaluate_all({"x": 1})
    assert second["obj"]["value"] == {"k": [1]} and second["obj"]["flagMetadata"] == {"m": 1}
    assert second["t"]["value"] == {"k": [2]} and second["t"]["reason"] == "TARGETING_MATCH"


def test_unknown_context_type_and_closed(evaluator):
    assert evaluator.update_state(CONFIG)["success"]
    with pytest.raises(TypeError):
        evaluator.evaluate_all("not a dict")
    evaluator.close()
    with pytest.raises(RuntimeError):
        evaluator.evaluate_all({})


def test_wasm_batch_is_one_call_and_static_flags_need_no_wasm():
    evaluator = wasm_class()(permissive=True)
    try:
        assert evaluator.update_state(CONFIG)["success"]
        counts = {"batch": 0, "single": 0}
        inst = evaluator._inst
        real_batch, real_single = inst.evaluate_by_index_batch_bin, inst.evaluate_by_index_bin
        inst.evaluate_by_index_batch_bin = lambda *a: counts.__setitem__("batch", counts["batch"] + 1) or real_batch(*a)
        inst.evaluate_by_index_bin = lambda *a: counts.__setitem__("single", counts["single"] + 1) or real_single(*a)
        evaluator.evaluate_all({"tier": "gold"})
        evaluator.evaluate_all({"tier": "gold"})
        assert counts == {"batch": 2, "single": 0}

        only_static = {"flags": {"s": json.loads(CONFIG)["flags"]["static"], "d": json.loads(CONFIG)["flags"]["off"]}}
        assert evaluator.update_state(json.dumps(only_static))["success"]
        inst = evaluator._inst
        inst.evaluate_by_index_batch_bin = lambda *a: pytest.fail("a host-answered batch needs no WASM")
        assert sorted(evaluator.evaluate_all({"a": 1})) == ["d", "s"]
    finally:
        evaluator.close()


_rule_error = json.loads(CONFIG)
_rule_error["flags"]["boom"] = {
    "state": "ENABLED",
    "variants": {"a": "a", "b": "b"},
    "defaultVariant": "a",
    "targeting": {"throw": "boom"},
}
RULE_ERROR_CONFIG = json.dumps(_rule_error)


def test_native_a_rule_error_keeps_the_batch():
    """A rule's own error (PARSE_ERROR) is that flag's result, not a rejected context."""
    evaluator = native_class()(permissive=True)
    try:
        assert evaluator.update_state(RULE_ERROR_CONFIG)["success"]
        context = {"tier": "gold", "region": "de"}
        results = evaluator.evaluate_all(context)
        assert results["boom"]["reason"] == "ERROR"
        for flag, result in results.items():
            assert canonical(result) == canonical(evaluator.evaluate(flag, context))
        assert evaluator._batch_fallbacks() == 0
        # A rejected context still redoes the batch per flag (once).
        evaluator.evaluate_all({"tier": "gold", "junk": "x" * (1024 * 1024 + 10)})
        assert evaluator._batch_fallbacks() == 1
    finally:
        evaluator.close()


@pytest.mark.parametrize("failure", ["trap", "alloc"])
def test_wasm_batch_trap_gives_general_errors_then_recovers(failure):
    """A trap in the batch call (or a failed ids alloc) fails every WASM flag with GENERAL,
    retires the instance, and the next batch works on a fresh one."""
    evaluator = wasm_class()(permissive=True)  # skips when the WASM wrapper is unavailable
    import wasmtime

    try:
        assert evaluator.update_state(CONFIG)["success"]
        inst = evaluator._inst
        if failure == "trap":
            def boom(*_):
                raise wasmtime.Trap("unreachable")
            inst.evaluate_by_index_batch_bin = boom
        else:
            inst.alloc = lambda *_: 0
        results = evaluator.evaluate_all({"tier": "gold"})
        for flag in ("tier", "region"):
            assert results[flag]["reason"] == "ERROR" and results[flag]["errorCode"] == "GENERAL"
        assert results["static"]["reason"] == "STATIC"
        assert evaluator._inst is not inst
        again = evaluator.evaluate_all({"tier": "gold", "region": "de"})
        assert again["tier"]["variant"] == "gold" and again["region"]["variant"] == "eu"
    finally:
        evaluator.close()

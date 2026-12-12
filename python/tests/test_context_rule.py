"""Both Python evaluators apply one context rule, and agree on bad data.

A context value breaks the rule, and the evaluation is ERROR/INVALID_CONTEXT
(a result, never an exception), when it isn't JSON: a container other than
dict / list / tuple, a dict key that isn't a str, NaN or Infinity, an int
outside [-2^63, 2^64), a str that isn't valid UTF-8, or nesting deeper than
128 levels (the context itself is depth 1, as in the core; a cycle hits the
limit). Checked on the filtered path (flag ``t``, which reads ``x``) and the
full path (flag ``dyn``, whose required keys are unknown).
"""

import collections
import collections.abc
import json

import pytest

CONFIG = json.dumps({
    "flags": {
        "t": {
            "state": "ENABLED",
            "variants": {"a": "A", "b": "B"},
            "defaultVariant": "a",
            # Any JSON value works with a truthiness test (== fails on arrays).
            "targeting": {"if": [{"var": "x"}, "a", "a"]},
        },
        "dyn": {
            "state": "ENABLED",
            "variants": {"a": "A", "b": "B"},
            "defaultVariant": "a",
            "targeting": {"if": [{"var": {"cat": ["x", ""]}}, "a", "a"]},
        },
    }
})


def _nested(levels: int):
    value = "leaf"
    for _ in range(levels):
        value = [value]
    return value


def _user_dict_cycle():
    cycle = collections.UserDict()
    cycle["self"] = cycle
    return cycle


class _CyclicSequence(collections.abc.Sequence):
    def __len__(self):
        return 1

    def __getitem__(self, index):
        if index:
            raise IndexError(index)
        return self


def _dict_cycle():
    cycle: dict = {}
    cycle["self"] = cycle
    return cycle


INVALID = {
    "dict-cycle": _dict_cycle,
    "user-dict-cycle": _user_dict_cycle,
    "sequence-cycle": _CyclicSequence,
    "nan": lambda: float("nan"),
    "inf": lambda: float("inf"),
    "-inf": lambda: float("-inf"),
    "nested-nan": lambda: {"y": [1.0, float("nan")]},
    "deeper-than-128": lambda: _nested(128),
    "set": lambda: {1, 2},
    "object": object,
    "bytes": lambda: b"x",
    "int-2-pow-64": lambda: 2**64,
    "int-below-i64": lambda: -(2**63) - 1,
    "lone-surrogate": lambda: "\ud800",
    "nested-int-key": lambda: {1: "a"},
}

VALID = {
    "nested-128": lambda: _nested(127),
    "int-u64-max": lambda: 2**64 - 1,
    "int-i64-min": lambda: -(2**63),
    "tuple": lambda: (1, "a", None),
    "ordered-dict": lambda: collections.OrderedDict(a=1),
    "large-float": lambda: 1e308,
    "non-ascii": lambda: "é\U0001f600",
}


@pytest.fixture
def evaluator(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(CONFIG)["success"]
    # The filtered path for t, the full path for dyn.
    if hasattr(evaluator, "_required_context_keys"):
        required = evaluator._required_context_keys
    else:
        required = evaluator._host_caches()["requiredContextKeys"]
    assert "t" in required and "dyn" not in required
    return evaluator


def _assert_invalid(result):
    assert result["reason"] == "ERROR", result
    assert result["errorCode"] == "INVALID_CONTEXT", result
    assert result["errorMessage"].startswith("Context cannot be converted to JSON: "), result


@pytest.mark.parametrize("flag", ["t", "dyn"])
@pytest.mark.parametrize("make_value", INVALID.values(), ids=INVALID.keys())
def test_value_breaking_the_rule_is_invalid_context(evaluator, flag, make_value):
    context = {"x": make_value()}
    _assert_invalid(evaluator.evaluate(flag, context))
    details = evaluator.evaluate_string(flag, context, "d")
    assert (details["value"], details["errorCode"]) == ("d", "INVALID_CONTEXT")


@pytest.mark.parametrize("flag", ["t", "dyn"])
@pytest.mark.parametrize("make_value", VALID.values(), ids=VALID.keys())
def test_value_within_the_rule_is_evaluated(evaluator, flag, make_value):
    result = evaluator.evaluate(flag, {"x": make_value()})
    assert result.get("errorCode") is None, result
    assert (result["value"], result["reason"]) == ("A", "TARGETING_MATCH")


def test_unread_values_are_not_converted_on_the_filtered_path(evaluator):
    """Only the keys a rule reads are converted: an unread bad value doesn't
    matter for t, but does for dyn, which needs the whole context."""
    context = {1: "non-str key", "other": float("nan"), "x": "ok"}
    assert evaluator.evaluate("t", context)["reason"] == "TARGETING_MATCH"
    _assert_invalid(evaluator.evaluate("dyn", context))


def test_targeting_key_breaking_the_rule_is_invalid_context(evaluator):
    """targetingKey is always a required key (fractional reads it)."""
    for flag in ("t", "dyn"):
        _assert_invalid(evaluator.evaluate(flag, {"targetingKey": object()}))


def test_flagd_prefixed_user_key_is_read(make_evaluator):
    """Only $flagd and $flagd.* are the evaluator's own; $flagdUser is a user key."""
    evaluator = make_evaluator()
    assert evaluator.update_state(json.dumps({"flags": {"f": {
        "state": "ENABLED",
        "variants": {"on": "on", "off": "off"},
        "defaultVariant": "off",
        "targeting": {"if": [{"==": [{"var": "$flagdUser"}, "u"]}, "on", "off"]},
    }}}))["success"]
    assert evaluator.evaluate("f", {"$flagdUser": "u"})["variant"] == "on"
    assert evaluator.evaluate("f", {"$flagdUser": "v"})["variant"] == "off"


def test_caller_flagd_is_ignored(evaluator):
    """$flagd is the evaluator's own: a caller's is never converted."""
    for flag in ("t", "dyn"):
        assert evaluator.evaluate(flag, {"$flagd": object()})["reason"] == "TARGETING_MATCH"


@pytest.mark.parametrize(
    "method, default",
    [
        ("evaluate_float", 3),
        ("evaluate_integer", True),
        ("evaluate_integer", 2**70),
        ("evaluate_boolean", 0),
        ("evaluate_string", None),
        ("evaluate_object", ["not", "a", "dict"]),
    ],
)
def test_default_is_returned_as_given(evaluator, method, default):
    """The caller's default comes back unchanged (the same object), in both
    evaluators; it is not converted or checked."""
    for flag in ("missing", "t"):
        details = getattr(evaluator, method)(flag, {}, default)
        if flag == "missing" or details["errorCode"]:
            assert details["value"] is default


def test_update_state_with_lone_surrogates_is_rejected_in_the_result(evaluator):
    result = evaluator.update_state('{"flags": {}}\ud800')
    assert result["success"] is False
    assert result["error"]
    assert result["changedFlags"] == []
    # The previous configuration keeps serving.
    assert evaluator.evaluate("t", {})["value"] == "A"

"""Basic tests for flagd_evaluator Python bindings."""

import json
import pytest


def test_flag_evaluator_init(make_evaluator):
    """Test FlagEvaluator initialization."""
    evaluator = make_evaluator()
    assert evaluator is not None


def test_flag_evaluator_update_state(make_evaluator):
    """Test FlagEvaluator state update."""
    evaluator = make_evaluator()
    result = evaluator.update_state(json.dumps({
        "flags": {
            "myFlag": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            }
        }
    }))
    assert result["success"] is True


def test_flag_evaluator_bool(make_evaluator):
    """Test boolean flag evaluation."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "boolFlag": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            }
        }
    }))

    result = evaluator.evaluate_boolean("boolFlag", {}, False)["value"]
    assert result is True


def test_flag_evaluator_string(make_evaluator):
    """Test string flag evaluation."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "stringFlag": {
                "state": "ENABLED",
                "variants": {"red": "color-red", "blue": "color-blue"},
                "defaultVariant": "red"
            }
        }
    }))

    result = evaluator.evaluate_string("stringFlag", {}, "default")["value"]
    assert result == "color-red"


def test_flag_evaluator_int(make_evaluator):
    """Test integer flag evaluation."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "intFlag": {
                "state": "ENABLED",
                "variants": {"small": 10, "large": 100},
                "defaultVariant": "small"
            }
        }
    }))

    result = evaluator.evaluate_integer("intFlag", {}, 0)["value"]
    assert result == 10


def test_flag_evaluator_float(make_evaluator):
    """Test float flag evaluation."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "floatFlag": {
                "state": "ENABLED",
                "variants": {"low": 1.5, "high": 9.9},
                "defaultVariant": "low"
            }
        }
    }))

    result = evaluator.evaluate_float("floatFlag", {}, 0.0)["value"]
    assert result == 1.5


def test_flag_evaluator_no_state(make_evaluator):
    """Test that evaluating without state returns the default value."""
    evaluator = make_evaluator()

    # Should return default value when no state is loaded
    result = evaluator.evaluate_boolean("myFlag", {}, False)["value"]
    assert result == False

    result2 = evaluator.evaluate_boolean("myFlag", {}, True)["value"]
    assert result2 == True


def test_flag_evaluator_flag_not_found(make_evaluator):
    """Test that evaluating non-existent flag returns the default value."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "existingFlag": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            }
        }
    }))

    # Should return default value for non-existent flag
    result = evaluator.evaluate_boolean("nonExistentFlag", {}, False)["value"]
    assert result == False

    result2 = evaluator.evaluate_string("nonExistentFlag", {}, "fallback")["value"]
    assert result2 == "fallback"


def _typed_flags(make_evaluator):
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "bool": {"state": "ENABLED", "variants": {"on": True}, "defaultVariant": "on"},
            "int": {"state": "ENABLED", "variants": {"v": 7}, "defaultVariant": "v"},
            "float": {"state": "ENABLED", "variants": {"v": 2.5}, "defaultVariant": "v"},
            "whole": {"state": "ENABLED", "variants": {"v": 3.0}, "defaultVariant": "v"},
            "str": {"state": "ENABLED", "variants": {"v": "s"}, "defaultVariant": "v"},
        }
    }))
    return evaluator


def test_default_value_keyword(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    assert evaluator.evaluate_boolean("nope", {}, default_value=True)["value"] is True
    assert evaluator.evaluate_string("nope", {}, default_value="d")["value"] == "d"
    assert evaluator.evaluate_integer("nope", {}, default_value=4)["value"] == 4
    assert evaluator.evaluate_float("nope", {}, default_value=0.5)["value"] == 0.5


def _assert_mismatch(details, default):
    assert details["value"] == default and type(details["value"]) is type(default)
    assert details["reason"] == "ERROR"
    assert details["errorCode"] == "TYPE_MISMATCH"
    assert details["errorMessage"].startswith("Flag value has incorrect type.")
    assert details["variant"] is None


def test_int_and_float_reject_bool(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    _assert_mismatch(evaluator.evaluate_integer("bool", {}, 42), 42)
    _assert_mismatch(evaluator.evaluate_float("bool", {}, 4.5), 4.5)


def test_integer_is_lossless(make_evaluator):
    """1.5 is a mismatch; 3.0 is the integer 3."""
    evaluator = _typed_flags(make_evaluator)
    _assert_mismatch(evaluator.evaluate_integer("float", {}, 42), 42)
    details = evaluator.evaluate_integer("whole", {}, 42)
    assert details["value"] == 3 and type(details["value"]) is int
    assert details["reason"] == "STATIC" and details["variant"] == "v"
    assert details["errorCode"] is None and details["errorMessage"] is None


def test_details_shape(make_evaluator):
    """All six keys, always: no variant and no error is None, no metadata is {}."""
    evaluator = _typed_flags(make_evaluator)
    keys = {"value", "variant", "reason", "errorCode", "errorMessage", "flagMetadata"}
    ok = evaluator.evaluate_string("str", {}, "d")
    assert ok == {
        "value": "s", "variant": "v", "reason": "STATIC",
        "errorCode": None, "errorMessage": None, "flagMetadata": {},
    }
    missing = evaluator.evaluate_boolean("nope", {}, True)
    assert set(missing) == keys
    assert missing["value"] is True and missing["variant"] is None
    assert missing["errorCode"] == "FLAG_NOT_FOUND"


def test_object(make_evaluator):
    evaluator = make_evaluator(permissive=True)  # an array variant is not valid schema
    assert evaluator.update_state(json.dumps({
        "flags": {
            "obj": {"state": "ENABLED", "variants": {"v": {"a": [1, 2]}}, "defaultVariant": "v",
                    "metadata": {"owner": "me"}},
            "arr": {"state": "ENABLED", "variants": {"v": [1]}, "defaultVariant": "v"},
        }
    }))["success"]
    details = evaluator.evaluate_object("obj", {}, {"d": 1})
    assert details["value"] == {"a": [1, 2]} and details["flagMetadata"] == {"owner": "me"}
    details["value"]["a"].append(3)  # a fresh copy per result
    assert evaluator.evaluate_object("obj", {}, {})["value"] == {"a": [1, 2]}
    mismatch = evaluator.evaluate_object("arr", {}, {"d": 1})
    _assert_mismatch(mismatch, {"d": 1})


def test_disabled_gives_default_without_error(make_evaluator):
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {"off": {"state": "DISABLED", "variants": {"v": True}, "defaultVariant": "v"}}
    }))
    details = evaluator.evaluate_boolean("off", {}, False)
    assert details["value"] is False and details["reason"] == "DISABLED"
    assert details["errorCode"] is None and details["variant"] is None


def test_float_of_int(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    result = evaluator.evaluate_float("int", {}, 0.0)["value"]
    assert result == 7.0 and isinstance(result, float)


def test_type_mismatch_gives_default(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    _assert_mismatch(evaluator.evaluate_boolean("str", {}, False), False)
    _assert_mismatch(evaluator.evaluate_string("int", {}, "d"), "d")


def test_update_state_rejects_invalid_config_in_the_result(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    for config in ("{not json", json.dumps({"flags": {"t": "not a flag"}})):
        result = evaluator.update_state(config)
        assert result["success"] is False
        assert result["error"]
    # The previous configuration keeps serving.
    assert evaluator.evaluate_integer("int", {}, 0)["value"] == 7


_YAML = """flags:
  f:
    state: ENABLED
    variants: {on: true, off: false}
    defaultVariant: "on"
"""


def test_update_state_accepts_yaml(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(_YAML)["success"] is True
    assert evaluator.evaluate_boolean("f", {}, False)["value"] is True


def test_update_state_invalid_yaml_is_rejected_in_the_result(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(_YAML)["success"] is True
    result = evaluator.update_state("flags: [")
    assert result["success"] is False
    assert "YAML" in result["error"]
    assert result["changedFlags"] == []
    # The previous configuration keeps serving.
    assert evaluator.evaluate_boolean("f", {}, False)["value"] is True


def test_unserializable_context_is_invalid_context(make_evaluator):
    """A context value that cannot be converted to JSON is a result, not an exception."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {"t": {"state": "ENABLED", "variants": {"a": "A", "b": "B"}, "defaultVariant": "a",
                        "targeting": {"if": [{"==": [{"var": "x"}, 1]}, "b", "a"]}}}
    }))
    cyclic: dict = {}
    cyclic["self"] = cyclic
    for context in ({"x": object()}, {"x": cyclic}):
        result = evaluator.evaluate("t", context)
        assert result["reason"] == "ERROR" and result["errorCode"] == "INVALID_CONTEXT"
        details = evaluator.evaluate_string("t", context, "d")
        assert details["value"] == "d" and details["errorCode"] == "INVALID_CONTEXT"


def test_close_is_idempotent_and_final(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    evaluator.close()
    evaluator.close()
    calls = [
        lambda: evaluator.evaluate("str", {}),
        lambda: evaluator.evaluate_boolean("bool", {}, False),
        lambda: evaluator.evaluate_string("str", {}, "d"),
        lambda: evaluator.evaluate_integer("int", {}, 0),
        lambda: evaluator.evaluate_float("float", {}, 0.0),
        lambda: evaluator.evaluate_object("str", {}, {}),
        lambda: evaluator.update_state(_YAML),
        lambda: evaluator.get_flag_set_metadata(),
    ]
    for call in calls:
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            call()


def test_caller_misuse_raises(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    with pytest.raises(TypeError):
        evaluator.evaluate_boolean(None, {}, False)
    with pytest.raises(TypeError):
        evaluator.evaluate_boolean("bool", None, False)


def test_flag_evaluator_no_state_is_flag_not_found(make_evaluator):
    """Without a configuration there are no flags: FLAG_NOT_FOUND, with the
    same message in the native binding and the WASM wrapper."""
    evaluator = make_evaluator()
    result = evaluator.evaluate("myFlag", {})
    assert result["reason"] == "ERROR"
    assert result["errorCode"] == "FLAG_NOT_FOUND"
    assert result["errorMessage"] == "Flag state not initialized. Call update_state first."
    assert result["value"] is None
    assert "variant" not in result


# The native binding gets the size limits from the core's FlagEvaluator (#251);
# the WASM wrapper checks the bytes it sends. Both measure the filtered context.
_MAX_CONTEXT_BYTES = 1024 * 1024
_MAX_CONFIG_BYTES = 100 * 1024 * 1024
_TARGETED = json.dumps({"flags": {"targeted": {
    "state": "ENABLED", "variants": {"on": True, "off": False}, "defaultVariant": "off",
    "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", "off"]},
}}})


def test_oversized_context_is_invalid_context(make_evaluator):
    evaluator = make_evaluator()
    evaluator.update_state(_TARGETED)
    big = "x" * _MAX_CONTEXT_BYTES
    result = evaluator.evaluate("targeted", {"role": big})
    assert result["reason"] == "ERROR"
    assert result["errorCode"] == "INVALID_CONTEXT"
    # Keys the rule does not read are filtered out before the size is checked.
    result = evaluator.evaluate("targeted", {"role": "admin", "other": big})
    assert result["value"] is True
    assert "errorCode" not in result
    details = evaluator.evaluate_boolean("targeted", {"role": big}, True)
    assert (details["value"], details["errorCode"]) == (True, "INVALID_CONTEXT")


def test_native_oversized_config_is_rejected():
    from conftest import native_class

    evaluator = native_class()()
    evaluator.update_state(_TARGETED)
    result = evaluator.update_state(_TARGETED + " " * _MAX_CONFIG_BYTES)
    assert result["success"] is False
    assert "exceeds the maximum" in result["error"]
    # The loaded state keeps serving.
    assert evaluator.evaluate("targeted", {"role": "admin"})["value"] is True


def test_evaluate_integer_is_lossless(make_evaluator):
    """The core's integer rule: 2.0 is 2; 1.5, out-of-range values and
    booleans are TYPE_MISMATCH with the default, never a truncation."""
    values = {"two": 2.0, "neg": -3.0, "half": 1.5, "big": 1e19, "u64": 18446744073709551615,
              "max": 9223372036854775807, "flag": True}
    evaluator = make_evaluator(permissive=True)
    evaluator.update_state(json.dumps({"flags": {
        k: {"state": "ENABLED", "variants": {"v": v}, "defaultVariant": "v"}
        for k, v in values.items()
    }}))
    for key, want in (("two", 2), ("neg", -3), ("max", 9223372036854775807)):
        value = evaluator.evaluate_integer(key, {}, 7)["value"]
        assert value == want and type(value) is int, key
    for key in ("half", "big", "u64", "flag"):
        _assert_mismatch(evaluator.evaluate_integer(key, {}, 7), 7)
    assert evaluator.evaluate_float("two", {}, 0.5)["value"] == 2.0


def test_context_limit_boundary(make_evaluator):
    """Both measure the bytes a WASM host sends: the filtered context, before
    $flagd and the default targetingKey. {"role":"…"} is 11 bytes plus the value."""
    evaluator = make_evaluator()
    evaluator.update_state(_TARGETED)
    at_limit = evaluator.evaluate("targeted", {"role": "x" * (_MAX_CONTEXT_BYTES - 11)})
    assert "errorCode" not in at_limit
    over = evaluator.evaluate("targeted", {"role": "x" * (_MAX_CONTEXT_BYTES - 10)})
    assert over["errorCode"] == "INVALID_CONTEXT"

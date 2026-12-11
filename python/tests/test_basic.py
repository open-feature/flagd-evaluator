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

    result = evaluator.evaluate_bool("boolFlag", {}, False)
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

    result = evaluator.evaluate_string("stringFlag", {}, "default")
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

    result = evaluator.evaluate_int("intFlag", {}, 0)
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

    result = evaluator.evaluate_float("floatFlag", {}, 0.0)
    assert result == 1.5


def test_flag_evaluator_no_state(make_evaluator):
    """Test that evaluating without state returns the default value."""
    evaluator = make_evaluator()

    # Should return default value when no state is loaded
    result = evaluator.evaluate_bool("myFlag", {}, False)
    assert result == False

    result2 = evaluator.evaluate_bool("myFlag", {}, True)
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
    result = evaluator.evaluate_bool("nonExistentFlag", {}, False)
    assert result == False

    result2 = evaluator.evaluate_string("nonExistentFlag", {}, "fallback")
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
    assert evaluator.evaluate_bool("nope", {}, default_value=True) is True
    assert evaluator.evaluate_string("nope", {}, default_value="d") == "d"
    assert evaluator.evaluate_int("nope", {}, default_value=4) == 4
    assert evaluator.evaluate_float("nope", {}, default_value=0.5) == 0.5


def test_int_and_float_reject_bool(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    assert evaluator.evaluate_int("bool", {}, 42) == 42
    assert evaluator.evaluate_float("bool", {}, 4.5) == 4.5


def test_int_of_float_gives_default(make_evaluator, request):
    evaluator = _typed_flags(make_evaluator)
    assert evaluator.evaluate_int("float", {}, 42) == 42
    # An integral float converts losslessly (contract coercion rule). Native
    # follows it (#251); the WASM wrapper still gives the default until #258.
    expected = 3 if request.node.callspec.id == "native" else 42
    assert evaluator.evaluate_int("whole", {}, 42) == expected


def test_float_of_int(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    result = evaluator.evaluate_float("int", {}, 0.0)
    assert result == 7.0 and isinstance(result, float)


def test_type_mismatch_gives_default(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    assert evaluator.evaluate_bool("str", {}, False) is False
    assert evaluator.evaluate_string("int", {}, "d") == "d"


def test_update_state_rejects_invalid_config_in_the_result(make_evaluator):
    evaluator = _typed_flags(make_evaluator)
    for config in ("{not json", json.dumps({"flags": {"t": "not a flag"}})):
        result = evaluator.update_state(config)
        assert result["success"] is False
        assert result["error"]
    # The previous configuration keeps serving.
    assert evaluator.evaluate_int("int", {}, 0) == 7


_YAML = """flags:
  f:
    state: ENABLED
    variants: {on: true, off: false}
    defaultVariant: "on"
"""


def test_update_state_accepts_yaml(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(_YAML)["success"] is True
    assert evaluator.evaluate_bool("f", {}, False) is True


def test_update_state_invalid_yaml_raises(make_evaluator):
    evaluator = make_evaluator()
    with pytest.raises(ValueError):
        evaluator.update_state("flags: [")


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


# The native binding gets the size limits from the core's FlagEvaluator (#251).
# The WASM wrapper's handling of an oversized context is changed in #258.
_MAX_CONTEXT_BYTES = 1024 * 1024
_MAX_CONFIG_BYTES = 100 * 1024 * 1024
_TARGETED = json.dumps({"flags": {"targeted": {
    "state": "ENABLED", "variants": {"on": True, "off": False}, "defaultVariant": "off",
    "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", "off"]},
}}})


def test_native_oversized_context_is_invalid_context():
    from conftest import native_class

    evaluator = native_class()()
    evaluator.update_state(_TARGETED)
    big = "x" * _MAX_CONTEXT_BYTES
    result = evaluator.evaluate("targeted", {"role": big})
    assert result["reason"] == "ERROR"
    assert result["errorCode"] == "INVALID_CONTEXT"
    # Keys the rule does not read are filtered out before the size is checked.
    result = evaluator.evaluate("targeted", {"role": "admin", "other": big})
    assert result["value"] is True
    assert "errorCode" not in result


def test_native_oversized_config_is_rejected():
    from conftest import native_class

    evaluator = native_class()()
    evaluator.update_state(_TARGETED)
    result = evaluator.update_state(_TARGETED + " " * _MAX_CONFIG_BYTES)
    assert result["success"] is False
    assert "exceeds the maximum" in result["error"]
    # The loaded state keeps serving.
    assert evaluator.evaluate("targeted", {"role": "admin"})["value"] is True


def test_native_evaluate_int_is_lossless():
    """Python native follows the core's integer rule: 2.0 is 2; 1.5,
    out-of-range values and booleans give the default, never a truncation."""
    from conftest import native_class

    values = {"two": 2.0, "neg": -3.0, "half": 1.5, "big": 1e19, "u64": 18446744073709551615,
              "max": 9223372036854775807, "flag": True}
    evaluator = native_class()(permissive=True)
    evaluator.update_state(json.dumps({"flags": {
        k: {"state": "ENABLED", "variants": {"v": v}, "defaultVariant": "v"}
        for k, v in values.items()
    }}))
    assert evaluator.evaluate_int("two", {}, 7) == 2
    assert evaluator.evaluate_int("neg", {}, 7) == -3
    assert evaluator.evaluate_int("max", {}, 7) == 9223372036854775807
    for key in ("half", "big", "u64", "flag"):
        assert evaluator.evaluate_int(key, {}, 7) == 7, key
    assert evaluator.evaluate_float("two", {}, 0.5) == 2.0


def test_native_context_limit_matches_wasm_boundary():
    """Measured like the bytes a WASM host sends: the filtered context, before
    $flagd and the default targetingKey. {"role":"…"} is 11 bytes plus the value."""
    from conftest import native_class

    evaluator = native_class()()
    evaluator.update_state(_TARGETED)
    at_limit = evaluator.evaluate("targeted", {"role": "x" * (_MAX_CONTEXT_BYTES - 11)})
    assert "errorCode" not in at_limit
    over = evaluator.evaluate("targeted", {"role": "x" * (_MAX_CONTEXT_BYTES - 10)})
    assert over["errorCode"] == "INVALID_CONTEXT"

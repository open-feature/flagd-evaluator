"""Tests for the WASM-based flag evaluator (wasmtime).

Mirrors test_basic.py and test_flag_evaluation.py to ensure API parity
between the PyO3 (FlagEvaluator) and WASM (WasmFlagEvaluator) implementations.
"""

import json
import time
from pathlib import Path

import pytest
import wasmtime

import flagd_evaluator_wasm
from flagd_evaluator_wasm import WasmFlagEvaluator


# ---------------------------------------------------------------------------
# Basic tests (mirrors test_basic.py)
# ---------------------------------------------------------------------------


class TestBasic:
    def test_init(self):
        evaluator = WasmFlagEvaluator()
        assert evaluator is not None
        evaluator.close()

    def test_update_state(self):
        evaluator = WasmFlagEvaluator()
        result = evaluator.update_state({
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        assert result["success"] is True
        evaluator.close()

    def test_bool_flag(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "boolFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        result = evaluator.evaluate_bool("boolFlag", {}, False)
        assert result is True
        evaluator.close()

    def test_string_flag(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "stringFlag": {
                    "state": "ENABLED",
                    "variants": {"red": "color-red", "blue": "color-blue"},
                    "defaultVariant": "red",
                }
            }
        })
        result = evaluator.evaluate_string("stringFlag", {}, "default")
        assert result == "color-red"
        evaluator.close()

    def test_int_flag(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "intFlag": {
                    "state": "ENABLED",
                    "variants": {"small": 10, "large": 100},
                    "defaultVariant": "small",
                }
            }
        })
        result = evaluator.evaluate_int("intFlag", {}, 0)
        assert result == 10
        evaluator.close()

    def test_float_flag(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "floatFlag": {
                    "state": "ENABLED",
                    "variants": {"low": 1.5, "high": 9.9},
                    "defaultVariant": "low",
                }
            }
        })
        result = evaluator.evaluate_float("floatFlag", {}, 0.0)
        assert result == 1.5
        evaluator.close()

    def test_flag_not_found(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "existingFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        # Should return default value for non-existent flag
        result = evaluator.evaluate_bool("nonExistentFlag", {}, False)
        assert result is False
        result2 = evaluator.evaluate_string("nonExistentFlag", {}, "fallback")
        assert result2 == "fallback"
        evaluator.close()

    def test_no_state(self):
        evaluator = WasmFlagEvaluator()
        result = evaluator.evaluate_bool("myFlag", {}, False)
        assert result is False
        result2 = evaluator.evaluate_bool("myFlag", {}, True)
        assert result2 is True
        evaluator.close()


# ---------------------------------------------------------------------------
# Flag evaluation tests (mirrors test_flag_evaluation.py)
# ---------------------------------------------------------------------------


class TestFlagEvaluation:
    def test_targeting_rule(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {"admin": "admin-view", "user": "user-view"},
                    "defaultVariant": "user",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "role"}, "admin"]},
                            "admin",
                            "user",
                        ]
                    },
                }
            }
        })

        result = evaluator.evaluate("targetedFlag", {"role": "admin"})
        assert result["value"] == "admin-view"
        assert result["variant"] == "admin"

        result2 = evaluator.evaluate("targetedFlag", {"role": "user"})
        assert result2["value"] == "user-view"
        assert result2["variant"] == "user"
        evaluator.close()

    def test_disabled_flag(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "disabledFlag": {
                    "state": "DISABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        result = evaluator.evaluate("disabledFlag", {})
        assert result["reason"] == "DISABLED"
        evaluator.close()

    def test_multiple_flags(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                },
                "flag2": {
                    "state": "ENABLED",
                    "variants": {"red": "color-red", "blue": "color-blue"},
                    "defaultVariant": "blue",
                },
                "flag3": {
                    "state": "ENABLED",
                    "variants": {"small": 10, "large": 100},
                    "defaultVariant": "large",
                },
            }
        })
        assert evaluator.evaluate_bool("flag1", {}, False) is True
        assert evaluator.evaluate_string("flag2", {}, "default") == "color-blue"
        assert evaluator.evaluate_int("flag3", {}, 0) == 100
        evaluator.close()

    def test_evaluate_full_result(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        result = evaluator.evaluate("testFlag", {})
        assert "value" in result
        assert "variant" in result
        assert "reason" in result
        assert result["value"] is True
        assert result["variant"] == "on"
        assert result["reason"] in ["STATIC", "TARGETING_MATCH", "DEFAULT"]
        evaluator.close()

    def test_fractional_targeting(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "abTestFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "control": {"color": "blue", "size": "medium"},
                        "treatment": {"color": "green", "size": "large"},
                    },
                    "defaultVariant": "control",
                    "targeting": {
                        "fractional": [
                            {"var": "userId"},
                            ["control", 50],
                            ["treatment", 50],
                        ]
                    },
                }
            }
        })
        result = evaluator.evaluate("abTestFlag", {"userId": "user123"})
        assert result["variant"] in ["control", "treatment"]
        evaluator.close()

    def test_context_enrichment(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "keyFlag": {
                    "state": "ENABLED",
                    "variants": {"match": "matched", "no": "nope"},
                    "defaultVariant": "no",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "targetingKey"}, "user-abc"]},
                            "match",
                            "no",
                        ]
                    },
                }
            }
        })
        result = evaluator.evaluate("keyFlag", {"targetingKey": "user-abc"})
        assert result["value"] == "matched"
        evaluator.close()

    def test_complex_targeting(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "complexFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "premium": "premium-feature",
                        "basic": "basic-feature",
                    },
                    "defaultVariant": "basic",
                    "targeting": {
                        "if": [
                            {
                                "and": [
                                    {">": [{"var": "age"}, 18]},
                                    {
                                        "starts_with": [
                                            {"var": "email"},
                                            "premium@",
                                        ]
                                    },
                                ]
                            },
                            "premium",
                            "basic",
                        ]
                    },
                }
            }
        })

        result = evaluator.evaluate(
            "complexFlag", {"age": 25, "email": "premium@example.com"}
        )
        assert result["value"] == "premium-feature"

        result2 = evaluator.evaluate(
            "complexFlag", {"age": 25, "email": "user@example.com"}
        )
        assert result2["value"] == "basic-feature"

        result3 = evaluator.evaluate(
            "complexFlag", {"age": 16, "email": "premium@example.com"}
        )
        assert result3["value"] == "basic-feature"
        evaluator.close()


# ---------------------------------------------------------------------------
# Cache / optimization tests
# ---------------------------------------------------------------------------


class TestOptimizations:
    def test_pre_evaluated_cache(self):
        """Static flags should be served from the pre-evaluated cache."""
        evaluator = WasmFlagEvaluator()
        result = evaluator.update_state({
            "flags": {
                "staticFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                }
            }
        })
        # Pre-evaluated cache should contain static flags
        assert "preEvaluated" in result
        assert "staticFlag" in result["preEvaluated"]

        # Evaluation should still return correct value
        value = evaluator.evaluate_bool("staticFlag", {}, False)
        assert value is True
        evaluator.close()

    def test_required_context_keys(self):
        """Targeting flags should have required context keys populated."""
        evaluator = WasmFlagEvaluator()
        result = evaluator.update_state({
            "flags": {
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "tier"}, "premium"]},
                            "on",
                            "off",
                        ]
                    },
                }
            }
        })
        assert "requiredContextKeys" in result
        assert "targetedFlag" in result["requiredContextKeys"]
        keys = result["requiredContextKeys"]["targetedFlag"]
        assert "tier" in keys
        evaluator.close()

    def test_flag_indices(self):
        """Flag indices should be returned by update_state."""
        evaluator = WasmFlagEvaluator()
        result = evaluator.update_state({
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                },
                "flag2": {
                    "state": "ENABLED",
                    "variants": {"a": "x", "b": "y"},
                    "defaultVariant": "a",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "role"}, "admin"]},
                            "a",
                            "b",
                        ]
                    },
                },
            }
        })
        assert "flagIndices" in result
        evaluator.close()

    def test_close(self):
        """Close should work without error."""
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "flag": {
                    "state": "ENABLED",
                    "variants": {"on": True},
                    "defaultVariant": "on",
                }
            }
        })
        evaluator.close()
        # Double-close should also be safe
        evaluator.close()


# ---------------------------------------------------------------------------
# Pre-allocated buffer bounds (see #133 / #135)
# ---------------------------------------------------------------------------

_MAX_CONTEXT = 1024 * 1024
_MAX_FLAG_KEY = 256

_BOUNDS_CONFIG = {
    "flags": {
        "targeted": {
            "state": "ENABLED",
            "variants": {"on": True, "off": False},
            "defaultVariant": "off",
            "targeting": {
                "if": [{"==": [{"var": "email"}, "admin@example.com"]}, "on", "off"]
            },
        }
    }
}


@pytest.fixture
def bounded_evaluator():
    evaluator = WasmFlagEvaluator()
    evaluator.update_state(_BOUNDS_CONFIG)
    yield evaluator
    evaluator.close()


def _assert_still_usable(evaluator):
    assert evaluator.evaluate_bool("targeted", {"email": "admin@example.com"}, False) is True
    assert evaluator.evaluate_bool("targeted", {"email": "other@example.com"}, True) is False
    assert evaluator.evaluate("missing", {"email": "x"})["errorCode"] == "FLAG_NOT_FOUND"


class TestBufferBounds:
    context_error = f"Context exceeds maximum size of {_MAX_CONTEXT} bytes"
    flag_key_error = f"Flag key exceeds maximum size of {_MAX_FLAG_KEY} bytes"

    def test_context_over_limit_ascii(self, bounded_evaluator):
        """An ASCII context over the buffer size raises instead of overrunning."""
        with pytest.raises(ValueError, match=self.context_error):
            bounded_evaluator.evaluate("targeted", {"email": "a" * (_MAX_CONTEXT + 1)})
        _assert_still_usable(bounded_evaluator)

    def test_context_over_limit_in_bytes_not_chars(self, bounded_evaluator):
        """Multi-byte UTF-8: under the limit in characters, over it in bytes."""
        value = "é" * (_MAX_CONTEXT // 2 + 1)  # 'é': 2 bytes in UTF-8
        assert len(value) < _MAX_CONTEXT
        assert len(value.encode("utf-8")) > _MAX_CONTEXT
        with pytest.raises(ValueError, match=self.context_error):
            bounded_evaluator.evaluate("targeted", {"email": value})
        _assert_still_usable(bounded_evaluator)

    def test_context_over_limit_four_byte_chars(self, bounded_evaluator):
        value = "\U0001f600" * (_MAX_CONTEXT // 4 + 1)  # 4 bytes in UTF-8
        assert len(value) < _MAX_CONTEXT
        with pytest.raises(ValueError, match=self.context_error):
            bounded_evaluator.evaluate_bool("targeted", {"email": value}, False)
        _assert_still_usable(bounded_evaluator)

    def test_context_over_limit_unfiltered_path(self, bounded_evaluator):
        """Unknown flag keys take evaluate_reusable with the full context."""
        with pytest.raises(ValueError, match=self.context_error):
            bounded_evaluator.evaluate("unknown", {"blob": "é" * (_MAX_CONTEXT // 2 + 1)})
        _assert_still_usable(bounded_evaluator)

    def test_multibyte_context_under_limit_round_trips(self, bounded_evaluator):
        """Large non-ASCII values under the limit are passed through intact."""
        config = {
            "flags": {
                "echo": {
                    "state": "ENABLED",
                    "variants": {"hit": "hit", "miss": "miss"},
                    "defaultVariant": "miss",
                    "targeting": {
                        "if": [{"==": [{"var": "name"}, "é\U0001f600" * 1000]}, "hit", "miss"]
                    },
                }
            }
        }
        bounded_evaluator.update_state(config)
        assert bounded_evaluator.evaluate_string("echo", {"name": "é\U0001f600" * 1000}, "x") == "hit"
        assert bounded_evaluator.evaluate_string("echo", {"name": "é\U0001f600" * 999}, "x") == "miss"

    def test_flag_key_over_limit(self, bounded_evaluator):
        with pytest.raises(ValueError, match=self.flag_key_error):
            bounded_evaluator.evaluate("k" * (_MAX_FLAG_KEY + 1), {"email": "x"})
        _assert_still_usable(bounded_evaluator)

    def test_flag_key_over_limit_in_bytes_not_chars(self, bounded_evaluator):
        key = "é" * (_MAX_FLAG_KEY // 2 + 1)
        assert len(key) < _MAX_FLAG_KEY
        with pytest.raises(ValueError, match=self.flag_key_error):
            bounded_evaluator.evaluate(key, {"email": "x"})
        _assert_still_usable(bounded_evaluator)

    def test_flag_key_at_limit(self, bounded_evaluator):
        result = bounded_evaluator.evaluate("k" * _MAX_FLAG_KEY, {"email": "x"})
        assert result["errorCode"] == "FLAG_NOT_FOUND"

    def test_usable_after_memory_growth(self, bounded_evaluator):
        """Results allocated after linear memory grows are still read correctly."""
        assert bounded_evaluator.evaluate_bool("targeted", {"email": "admin@example.com"}, False)
        size_before = bounded_evaluator._memory.data_len(bounded_evaluator._store)
        flags = dict(_BOUNDS_CONFIG["flags"])
        for i in range(5000):
            flags[f"bulk-{i}-" + "x" * 200] = {
                "state": "ENABLED",
                "variants": {"on": "v" * 200, "off": "w"},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "email"}, f"u{i}"]}, "on", "off"]},
            }
        assert bounded_evaluator.update_state({"flags": flags})["success"] is True
        assert bounded_evaluator._memory.data_len(bounded_evaluator._store) > size_before
        _assert_still_usable(bounded_evaluator)
        key = "bulk-4999-" + "x" * 200
        assert bounded_evaluator.evaluate_string(key, {"email": "u4999"}, "d") == "v" * 200
        big = {"email": "admin@example.com", "pad": "p" * (_MAX_CONTEXT // 2)}
        assert bounded_evaluator.evaluate("unknown", big)["errorCode"] == "FLAG_NOT_FOUND"


# ---------------------------------------------------------------------------
# Host functions (see HOST_FUNCTIONS.md)
#
# The core calls host::get_current_time_unix_seconds when it adds $flagd to
# the context itself: for an empty context, and on the evaluate_reusable path.
# ---------------------------------------------------------------------------

_HOUR = 3600


def _host_config(now: int) -> dict:
    window = {
        "and": [
            {">": [{"var": "$flagd.timestamp"}, now - _HOUR]},
            {"<": [{"var": "$flagd.timestamp"}, now + _HOUR]},
        ]
    }
    # A var path computed at evaluation time: no requiredContextKeys, so the
    # wrapper takes evaluate_reusable.
    dynamic_role = {"==": [{"var": {"cat": ["ro", "le"]}}, "admin"]}
    return {
        "flags": {
            "targeted": _BOUNDS_CONFIG["flags"]["targeted"],
            "timestamp-window": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "off",
                "targeting": {"if": [window, "on", "off"]},
            },
            "timestamp-past": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "off",
                "targeting": {
                    "if": [{"<": [{"var": "$flagd.timestamp"}, now - _HOUR]}, "on", "off"]
                },
            },
            "dynamic": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "off",
                "targeting": {"if": [dynamic_role, "on", "off"]},
            },
            "dynamic-timestamp": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "off",
                "targeting": {"if": [{"and": [dynamic_role, window]}, "on", "off"]},
            },
        }
    }


@pytest.fixture(params=[True, False], ids=["binary", "json"])
def host_evaluator(request):
    evaluator = WasmFlagEvaluator(binary_result=request.param)
    assert evaluator.update_state(_host_config(int(time.time())))["success"] is True
    yield evaluator
    evaluator.close()


def _assert_host_evaluator_usable(evaluator):
    """The instance still evaluates and accepts new state."""
    _assert_still_usable(evaluator)
    assert evaluator.update_state(_host_config(int(time.time())))["success"] is True
    _assert_still_usable(evaluator)
    assert evaluator.evaluate_bool("timestamp-window", {}, False) is True


class TestHostFunctions:
    def test_empty_context_on_a_targeting_flag(self, host_evaluator):
        """An empty context leaves $flagd enrichment to the core."""
        assert "targeted" in host_evaluator._flag_indices
        result = host_evaluator.evaluate("targeted", {})
        assert result["reason"] == "TARGETING_MATCH", result
        assert result["variant"] == "off"
        _assert_host_evaluator_usable(host_evaluator)

    def test_evaluate_reusable_path(self, host_evaluator):
        """A flag without requiredContextKeys goes through evaluate_reusable."""
        assert "dynamic" not in host_evaluator._required_context_keys
        assert host_evaluator.evaluate_bool("dynamic", {"role": "admin"}, False) is True
        assert host_evaluator.evaluate_bool("dynamic", {"role": "user"}, True) is False
        assert host_evaluator.evaluate_bool("dynamic", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_timestamp_from_the_host_on_the_index_path(self, host_evaluator):
        """$flagd.timestamp is the current time in seconds: not 0, not millis."""
        result = host_evaluator.evaluate("timestamp-window", {})
        assert result["reason"] == "TARGETING_MATCH", result
        assert result["value"] is True
        assert host_evaluator.evaluate_bool("timestamp-past", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_timestamp_from_the_host_on_the_reusable_path(self, host_evaluator):
        assert "dynamic-timestamp" not in host_evaluator._required_context_keys
        assert host_evaluator.evaluate_bool("dynamic-timestamp", {"role": "admin"}, False) is True
        assert host_evaluator.evaluate_bool("dynamic-timestamp", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_every_import_of_the_module_has_a_host_function(self):
        engine = wasmtime.Engine()
        module = wasmtime.Module.from_file(engine, str(flagd_evaluator_wasm._WASM_PATH))
        store = wasmtime.Store(engine)
        imports = [(imp.module, imp.name) for imp in module.imports]
        assert ("host", "get_current_time_unix_seconds") in imports
        for module_name, name in imports:
            assert flagd_evaluator_wasm._host_function(store, module_name, name) is not None, name

    @pytest.mark.parametrize(
        "module_name, name",
        [
            # Prefix entries get a made-up wasm-bindgen hash suffix.
            (module_name, pattern + "0123456789abcdef" if pattern.endswith("_") else pattern)
            for module_name, pattern, *_, access_caller in flagd_evaluator_wasm._HOST_FUNCTIONS
            # Those return nothing and need the caller's memory.
            if not access_caller
        ],
    )
    def test_host_function_returns_what_its_type_declares(self, module_name, name):
        """Calling through wasmtime converts the return value by the FuncType:
        a list for a single result raises TypeError (the original bug)."""
        store = wasmtime.Store()
        func = flagd_evaluator_wasm._host_function(store, module_name, name)
        func_type = func.type(store)
        result = func(store, *[0] * len(func_type.params))
        if not func_type.results:
            assert result is None
            return
        assert len(func_type.results) == 1
        kind = str(func_type.results[0])
        assert isinstance(result, float if kind == "f64" else int), (kind, result)
        now = time.time()
        if name == "get_current_time_unix_seconds":
            assert abs(result - now) < 5
        if name.startswith("__wbg_getTime_"):
            assert abs(result / 1000 - now) < 5

    def test_unknown_import_is_rejected(self):
        store = wasmtime.Store()
        assert flagd_evaluator_wasm._host_function(store, "host", "something_else") is None
        assert flagd_evaluator_wasm._host_function(store, "env", "get_current_time_unix_seconds") is None

    def test_unknown_flag_with_and_without_context(self, host_evaluator):
        for context in ({}, {"email": "x"}):
            assert host_evaluator.evaluate("no-such-flag", context)["errorCode"] == "FLAG_NOT_FOUND"
        _assert_host_evaluator_usable(host_evaluator)


# ---------------------------------------------------------------------------
# Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md)
# ---------------------------------------------------------------------------

_ROOT = Path(__file__).resolve().parents[2]


def _testbed_present() -> bool:
    return (_ROOT / "testbed" / "flags").is_dir() and any((_ROOT / "testbed" / "flags").glob("*.json"))


def _binary_configs():
    """The binary-result edge flags plus, when the flagd-testbed submodule is
    checked out, every testbed flag file, as (name, dict)."""
    files = []
    if _testbed_present():
        files += sorted((_ROOT / "testbed" / "flags").glob("*.json"))
        files.append(_ROOT / "testbed" / "evaluator" / "flags" / "testkit-flags.json")
    files.append(_ROOT / "tests" / "fixtures" / "binary-result-edge-flags.json")
    return [(str(f.relative_to(_ROOT)), json.loads(f.read_text())) for f in files]


_BINARY_CONTEXTS = json.loads(
    (_ROOT / "tests" / "fixtures" / "binary-result-contexts.json").read_text()
)


def _canonical(result: dict) -> tuple:
    """Top-level key order plus the JSON text with sorted keys.

    Metadata is compared as a dict (the core serializes it from a hash map in
    no fixed order); the JSON text tells apart values Python's == does not
    (True vs 1, 1 vs 1.0).
    """
    return list(result), json.dumps(result, sort_keys=True)


def _outcome(result: dict) -> str:
    return f"{result['reason']}/{result.get('errorCode')}/{'variant' in result}"


def _binary_parity(binary: WasmFlagEvaluator, reference: WasmFlagEvaluator):
    """Evaluate every flag of every config against every context on both
    evaluators. Returns (mismatches, number of checks, outcomes decoded from
    binary results)."""
    decoded = set()
    decode = flagd_evaluator_wasm._decode_binary_result

    def recording_decode(code, flag, read_message):
        result = decode(code, flag, read_message)
        if result is not None:
            decoded.add(_outcome(result))
        return result

    mismatches = []
    checked = 0
    original = flagd_evaluator_wasm._decode_binary_result
    flagd_evaluator_wasm._decode_binary_result = recording_decode
    try:
        for name, config in _binary_configs():
            a = binary.update_state(config)
            b = reference.update_state(config)
            assert a["success"], f"{name}: {a.get('error')}"
            assert a["flagIndices"] == b["flagIndices"], name
            for key in [*config["flags"], "no-such-flag"]:
                for context in _BINARY_CONTEXTS:
                    got = binary.evaluate(key, context)
                    want = reference.evaluate(key, context)
                    if _canonical(got) != _canonical(want):
                        mismatches.append((name, key, context, got, want))
                    checked += 1
    finally:
        flagd_evaluator_wasm._decode_binary_result = original
    return mismatches, checked, decoded


@pytest.fixture(scope="module")
def binary_pair():
    binary = WasmFlagEvaluator(permissive=True)
    reference = WasmFlagEvaluator(permissive=True, binary_result=False)
    yield binary, reference
    binary.close()
    reference.close()


class TestBinaryResult:
    def test_used_when_the_module_has_the_exports(self, binary_pair):
        binary, reference = binary_pair
        assert binary._eval_by_index_bin_fn is not None
        assert reference._eval_by_index_bin_fn is None

    def test_matches_the_json_result(self, binary_pair):
        mismatches, checked, decoded = _binary_parity(*binary_pair)
        assert not mismatches, mismatches[:5]
        # Every flag (and an unknown key) against every context: nothing skipped.
        assert checked == sum(
            (len(config["flags"]) + 1) * len(_BINARY_CONTEXTS) for _, config in _binary_configs()
        )
        assert checked > (1000 if _testbed_present() else 50)
        # Static and disabled flags are answered from preEvaluated on the host,
        # so the binary path sees the outcomes of flags with targeting.
        for expected in (
            "DEFAULT/None/True",
            "DEFAULT/None/False",
            "TARGETING_MATCH/None/True",
            "ERROR/PARSE_ERROR/False",
            "ERROR/GENERAL/False",
        ):
            assert expected in decoded, (expected, decoded)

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
        ],
    )
    def test_parity_catches_a_broken_decoder(self, binary_pair, monkeypatch, broken):
        decode = flagd_evaluator_wasm._decode_binary_result

        def broken_decode(code, flag, read_message):
            result = decode(code, flag, read_message)
            if result is not None:
                broken(result)
            return result

        monkeypatch.setattr(flagd_evaluator_wasm, "_decode_binary_result", broken_decode)
        mismatches, _, _ = _binary_parity(*binary_pair)
        assert mismatches

    def test_hands_out_fresh_values_and_metadata(self, binary_pair):
        binary, _ = binary_pair
        config = json.loads(
            (_ROOT / "tests" / "fixtures" / "binary-result-edge-flags.json").read_text()
        )
        binary.update_state(config)
        assert binary.evaluate("objects-and-metadata", {"color": "blue"})["variant"] == "neg"
        result = binary.evaluate("objects-and-metadata", {"tier": "premium"})
        assert result["value"] == [1, 2, 3]
        result["value"].append(4)
        result["flagMetadata"]["owner"] = "mutated"
        again = binary.evaluate("objects-and-metadata", {"tier": "premium"})
        assert again["value"] == [1, 2, 3]
        assert again["flagMetadata"]["owner"] == "b"
        # Nested values are copied deeply.
        flag = flagd_evaluator_wasm._BinaryFlag(
            {"key": "f", "variants": [["a", {"nested": {"list": [1, 2.5, "x", None]}}]]}
        )
        decode = flagd_evaluator_wasm._decode_binary_result
        decode(2 << 24, flag, None)["value"]["nested"]["list"].clear()
        assert decode(2 << 24, flag, None)["value"]["nested"]["list"] == [1, 2.5, "x", None]

    def test_decodes_the_documented_bit_layout(self):
        decode = flagd_evaluator_wasm._decode_binary_result
        flag = flagd_evaluator_wasm._BinaryFlag(
            {"key": "f", "variants": [["off", False], ["on", {"a": 1}]], "flagMetadata": {"team": "x"}}
        )
        message = lambda: "boom"  # noqa: E731
        assert decode(1 | (2 << 24), flag, message) == {
            "value": {"a": 1},
            "variant": "on",
            "reason": "TARGETING_MATCH",
            "flagMetadata": {"team": "x"},
        }
        assert decode(0 | (0 << 24), flag, message)["reason"] == "STATIC"
        assert decode(0xFFFFFF | (1 << 24), flag, message) == {
            "value": None,
            "reason": "DEFAULT",
            "flagMetadata": {"team": "x"},
        }
        assert decode(0xFFFFFF | (3 << 24) | (1 << 27) | (1 << 30), flag, message) == {
            "value": None,
            "reason": "DISABLED",
            "errorCode": "FLAG_NOT_FOUND",
            "errorMessage": "boom",
            "flagMetadata": {"team": "x"},
        }
        assert decode(0xFFFFFF | (4 << 24) | (2 << 27) | (1 << 30), flag, message) == {
            "value": None,
            "reason": "ERROR",
            "errorCode": "PARSE_ERROR",
            "errorMessage": "boom",
        }
        assert decode(0x07FFFFFF, flag, message) is None  # CACHE_MISS
        assert decode(5, flag, message) is None  # index past the table
        assert decode((5 << 27) | (4 << 24), flag, message) is None  # unassigned error code

    def test_falls_back_to_json_without_the_exports(self):
        evaluator = WasmFlagEvaluator(binary_result=False)
        evaluator.update_state({
            "flags": {
                "t": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "off",
                    "targeting": {"if": [{"==": [{"var": "email"}, "a"]}, "on", "off"]},
                }
            }
        })
        assert evaluator._binary_table == []
        assert evaluator.evaluate("t", {"email": "a"})["reason"] == "TARGETING_MATCH"
        evaluator.close()

"""Tests for the WASM-based flag evaluator (wasmtime).

Mirrors test_basic.py and test_flag_evaluation.py to ensure API parity
between the PyO3 (FlagEvaluator) and WASM (WasmFlagEvaluator) implementations.
"""

import json
import time
import threading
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

    def test_rejects_use_after_close(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state(_lifecycle_config("on"))
        assert evaluator.evaluate("s", {})["value"] == "on"
        evaluator.close()
        assert evaluator._inst is None and evaluator._snapshot is None
        assert evaluator._pre_evaluated == {} and evaluator._binary_table == []
        # Cached, WASM-evaluated and unknown flags alike.
        for key in ("s", "t", "missing"):
            with pytest.raises(RuntimeError, match="evaluator is closed"):
                evaluator.evaluate(key, {"x": True})
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            evaluator.evaluate_bool("s", {}, False)
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            evaluator.evaluate_string("t", {}, "x")
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            evaluator.evaluate_int("s", {}, 0)
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            evaluator.evaluate_float("s", {}, 0.0)
        with pytest.raises(RuntimeError, match="evaluator is closed"):
            evaluator.update_state(_lifecycle_config("on"))
        evaluator.close()

    def test_close_during_evaluations(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state(_lifecycle_config("on"))
        errors = []
        start = threading.Barrier(5)

        def evaluate():
            start.wait()
            for _ in range(2000):
                try:
                    result = evaluator.evaluate("t", {"x": True})
                except RuntimeError as e:
                    assert str(e) == "evaluator is closed"
                    return
                except Exception as e:  # noqa: BLE001
                    errors.append(e)
                    return
                if result.get("reason") == "ERROR":
                    errors.append(result)
                    return

        threads = [threading.Thread(target=evaluate) for _ in range(4)]
        for t in threads:
            t.start()
        start.wait()
        evaluator.close()
        for t in threads:
            t.join()
        assert errors == []

    def test_cached_results_are_fresh_per_call(self):
        evaluator = WasmFlagEvaluator()
        evaluator.update_state({
            "flags": {
                "staticObject": {
                    "state": "ENABLED",
                    "variants": {"obj": {"nested": {"list": [1, 2]}}, "other": {}},
                    "defaultVariant": "obj",
                    "metadata": {"owner": "a"},
                },
                "disabledFlag": {
                    "state": "DISABLED",
                    "variants": {"on": True, "off": False},
                    "defaultVariant": "on",
                    "metadata": {"owner": "b"},
                },
            }
        })
        assert "staticObject" in evaluator._pre_evaluated
        assert "disabledFlag" in evaluator._pre_evaluated

        first = evaluator.evaluate("staticObject", {})
        expected = json.loads(json.dumps(first))
        first["value"]["nested"]["list"].append(3)
        first["flagMetadata"]["owner"] = "mutated"
        first["reason"] = "mutated"
        assert evaluator.evaluate("staticObject", {}) == expected

        disabled = evaluator.evaluate("disabledFlag", {})
        expected = json.loads(json.dumps(disabled))
        disabled["flagMetadata"]["owner"] = "mutated"
        disabled["value"] = "mutated"
        assert evaluator.evaluate("disabledFlag", {}) == expected
        evaluator.close()


# ---------------------------------------------------------------------------
# Pre-allocated buffer bounds (see #133 / #135)
# ---------------------------------------------------------------------------

_MAX_CONTEXT = 1024 * 1024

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


def _memory_size(evaluator) -> int:
    """The serving instance's memory size in bytes."""
    inst = evaluator._inst
    return inst.memory.data_len(inst.store)


def _assert_still_usable(evaluator):
    assert evaluator.evaluate_bool("targeted", {"email": "admin@example.com"}, False) is True
    assert evaluator.evaluate_bool("targeted", {"email": "other@example.com"}, True) is False
    assert evaluator.evaluate("missing", {"email": "x"})["errorCode"] == "FLAG_NOT_FOUND"


class TestBufferBounds:
    context_error = f"Context exceeds maximum size of {_MAX_CONTEXT} bytes"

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
        """A flag without requiredContextKeys gets the full context."""
        config = _host_config(int(time.time()))
        assert bounded_evaluator.update_state(config)["success"] is True
        assert "dynamic" not in bounded_evaluator._required_context_keys
        blob = {"blob": "é" * (_MAX_CONTEXT // 2 + 1)}
        with pytest.raises(ValueError, match=self.context_error):
            bounded_evaluator.evaluate("dynamic", blob)
        # An unknown flag is answered on the host: its context is never written.
        assert bounded_evaluator.evaluate("unknown", blob)["errorCode"] == "FLAG_NOT_FOUND"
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

    @pytest.mark.parametrize("key", ["k" * 256, "k" * 10_000, "é" * 129], ids=["256", "10000", "multibyte"])
    def test_unknown_flag_key_of_any_length(self, bounded_evaluator, key):
        """Unknown flags are answered on the host: no flag key buffer, no limit."""
        assert bounded_evaluator.evaluate(key, {"email": "x"}) == {
            "value": None,
            "reason": "ERROR",
            "errorCode": "FLAG_NOT_FOUND",
            "errorMessage": f"Flag '{key}' not found in configuration",
        }
        _assert_still_usable(bounded_evaluator)

    def test_usable_after_memory_growth(self, bounded_evaluator):
        """Results allocated after linear memory grows are still read correctly."""
        assert bounded_evaluator.evaluate_bool("targeted", {"email": "admin@example.com"}, False)
        size_before = _memory_size(bounded_evaluator)
        flags = dict(_BOUNDS_CONFIG["flags"])
        for i in range(5000):
            flags[f"bulk-{i}-" + "x" * 200] = {
                "state": "ENABLED",
                "variants": {"on": "v" * 200, "off": "w"},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "email"}, f"u{i}"]}, "on", "off"]},
            }
        assert bounded_evaluator.update_state({"flags": flags})["success"] is True
        # The instance that loaded the configuration (and grew) now serves.
        assert _memory_size(bounded_evaluator) > size_before
        _assert_still_usable(bounded_evaluator)
        key = "bulk-4999-" + "x" * 200
        assert bounded_evaluator.evaluate_string(key, {"email": "u4999"}, "d") == "v" * 200
        big = {"email": "admin@example.com", "pad": "p" * (_MAX_CONTEXT // 2)}
        assert bounded_evaluator.evaluate("unknown", big)["errorCode"] == "FLAG_NOT_FOUND"


# ---------------------------------------------------------------------------
# $flagd enrichment: the module adds $flagd to every context, with the
# timestamp the wrapper passes to evaluate_by_index_bin. It imports nothing.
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
    # wrapper sends the full context.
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


@pytest.fixture
def host_evaluator():
    evaluator = WasmFlagEvaluator()
    assert evaluator.update_state(_host_config(int(time.time())))["success"] is True
    yield evaluator
    evaluator.close()


def _assert_host_evaluator_usable(evaluator):
    """The instance still evaluates and accepts new state."""
    _assert_still_usable(evaluator)
    assert evaluator.update_state(_host_config(int(time.time())))["success"] is True
    _assert_still_usable(evaluator)
    assert evaluator.evaluate_bool("timestamp-window", {}, False) is True


class TestFlagdEnrichment:
    def test_empty_context_on_a_targeting_flag(self, host_evaluator):
        """An empty context leaves $flagd enrichment to the core."""
        assert "targeted" in host_evaluator._flag_indices
        result = host_evaluator.evaluate("targeted", {})
        assert result["reason"] == "TARGETING_MATCH", result
        assert result["variant"] == "off"
        _assert_host_evaluator_usable(host_evaluator)

    def test_full_context_path(self, host_evaluator):
        """A flag without requiredContextKeys gets the full context."""
        assert "dynamic" not in host_evaluator._required_context_keys
        assert host_evaluator.evaluate_bool("dynamic", {"role": "admin"}, False) is True
        assert host_evaluator.evaluate_bool("dynamic", {"role": "user"}, True) is False
        assert host_evaluator.evaluate_bool("dynamic", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_timestamp_on_the_filtered_path(self, host_evaluator):
        """$flagd.timestamp is the current time in seconds: not 0, not millis."""
        result = host_evaluator.evaluate("timestamp-window", {})
        assert result["reason"] == "TARGETING_MATCH", result
        assert result["value"] is True
        assert host_evaluator.evaluate_bool("timestamp-past", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_timestamp_on_the_full_context_path(self, host_evaluator):
        assert "dynamic-timestamp" not in host_evaluator._required_context_keys
        assert host_evaluator.evaluate_bool("dynamic-timestamp", {"role": "admin"}, False) is True
        assert host_evaluator.evaluate_bool("dynamic-timestamp", {}, True) is False
        _assert_host_evaluator_usable(host_evaluator)

    def test_the_module_imports_nothing(self):
        engine = wasmtime.Engine()
        module = wasmtime.Module.from_file(engine, str(flagd_evaluator_wasm._WASM_PATH))
        assert list(module.imports) == []

    def test_an_invalid_validation_mode_is_rejected(self):
        engine = wasmtime.Engine()
        module = wasmtime.Module.from_file(engine, str(flagd_evaluator_wasm._WASM_PATH))
        inst = flagd_evaluator_wasm._Instance(engine, module)
        flagd_evaluator_wasm._set_validation_mode(inst, 0)
        flagd_evaluator_wasm._set_validation_mode(inst, 1)
        with pytest.raises(RuntimeError, match="invalid mode"):
            flagd_evaluator_wasm._set_validation_mode(inst, 2)

    def test_replaces_a_callers_flagd_on_the_filtered_path(self):
        evaluator = WasmFlagEvaluator()
        now = int(time.time())
        assert evaluator.update_state({"flags": {"f": {
            "state": "ENABLED",
            "variants": {"on": "on", "off": "off"},
            "defaultVariant": "off",
            "targeting": {"if": [{"and": [
                {"==": [{"var": "$flagd.flagKey"}, "f"]},
                {">": [{"var": "$flagd.timestamp"}, now - _HOUR]},
                {"==": [{"var": "targetingKey"}, ""]},
                {"==": [{"var": "$flagdUser"}, "u"]},
            ]}, "on", "off"]},
        }}})["success"] is True
        assert "f" in evaluator._required_context_keys
        spoofed = {"$flagd": {"flagKey": "spoofed", "timestamp": 1}, "$flagdUser": "u"}
        assert evaluator.evaluate("f", spoofed)["variant"] == "on"
        assert evaluator.evaluate("f", {"$flagdUser": "v"})["variant"] == "off"
        evaluator.close()

    def test_unknown_flag_with_and_without_context(self, host_evaluator):
        for context in ({}, {"email": "x"}):
            assert host_evaluator.evaluate("no-such-flag", context)["errorCode"] == "FLAG_NOT_FOUND"
        _assert_host_evaluator_usable(host_evaluator)


# ---------------------------------------------------------------------------
# Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md)
# ---------------------------------------------------------------------------

_ROOT = Path(__file__).resolve().parents[2]


def _load_golden() -> dict:
    """Read the JSON Lines golden file (a header with the contexts, then one
    result per line, in configuration order, then by flag, then by context) into
    {"contexts": [...], "configs": [{"path", "results": {flag: [result per context]}}]}."""
    header, *lines = (_ROOT / "tests" / "fixtures" / "evaluation-golden.jsonl").read_text().splitlines()
    golden = {**json.loads(header), "configs": []}
    for text in lines:
        line = json.loads(text)
        if not golden["configs"] or golden["configs"][-1]["path"] != line["path"]:
            golden["configs"].append({"path": line["path"], "results": {}})
        golden["configs"][-1]["results"].setdefault(line["flag"], []).append(line["result"])
    return golden


_GOLDEN = _load_golden()


def _canonical(result: dict) -> str:
    """The JSON text with sorted keys, an empty flagMetadata dropped.

    Metadata is compared as a dict (the core serializes it from a hash map in
    no fixed order); the JSON text tells apart values Python's == does not
    (True vs 1, 1 vs 1.0).
    """
    if result.get("flagMetadata") == {}:
        result = {k: v for k, v in result.items() if k != "flagMetadata"}
    return json.dumps(result, sort_keys=True)


_STANDARD_REASONS = frozenset(
    ("STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "ERROR", "FALLBACK")
)


def _outcome(result: dict) -> str:
    # A `resolve` rule's own reason counts as CUSTOM.
    reason = result["reason"] if result["reason"] in _STANDARD_REASONS else "CUSTOM"
    return f"{reason}/{result.get('errorCode')}/{'variant' in result}"


def _golden_mismatches(evaluator: WasmFlagEvaluator, spawned: bool = False):
    """Evaluate every flag of every golden config against every golden context
    and compare with tests/fixtures/evaluation-golden.jsonl (generated from the
    core by tests/golden_results_tests.rs). Configs of a testbed that isn't
    checked out are skipped. With ``spawned``, each config is evaluated on an
    instance spawned from the snapshot of the one that loaded it (memory
    copied, nothing parsed or validated). Returns (mismatches, number of
    checks, outcomes decoded from binary results)."""
    decoded = set()
    decode = flagd_evaluator_wasm._decode_binary_result

    def recording_decode(code, flag, read_message):
        result = decode(code, flag, read_message)
        if result is not None:
            outcome = _outcome(result)
            # A message without an error code: `resolve` extras.
            if code & flagd_evaluator_wasm._HAS_MESSAGE and not result.get("errorCode"):
                outcome += "/extras"
            decoded.add(outcome)
        return result

    mismatches = []
    checked = 0
    flagd_evaluator_wasm._decode_binary_result = recording_decode
    try:
        for config in _GOLDEN["configs"]:
            path = _ROOT / config["path"]
            if not path.exists():
                continue
            state = evaluator.update_state(json.loads(path.read_text()))
            assert state["success"], f"{config['path']}: {state.get('error')}"
            if spawned:
                loader = evaluator._inst
                with evaluator._lock:
                    evaluator._respawn()
                assert evaluator._inst is not loader
            for key, expected in config["results"].items():
                for context, want in zip(_GOLDEN["contexts"], expected):
                    # The wrapper reports the core's FALLBACK as DEFAULT. The
                    # core's own FALLBACK never has a variant; a FALLBACK with
                    # one is a `resolve` rule's reason, passed through.
                    if want["reason"] == "FALLBACK" and "variant" not in want:
                        want = {**want, "reason": "DEFAULT"}
                    got = evaluator.evaluate(key, context or {})
                    if _canonical(got) != _canonical(want):
                        mismatches.append((config["path"], key, context, got, want))
                    checked += 1
    finally:
        flagd_evaluator_wasm._decode_binary_result = decode
    return mismatches, checked, decoded


@pytest.fixture(scope="module")
def golden_evaluator():
    evaluator = WasmFlagEvaluator(permissive=True)
    yield evaluator
    evaluator.close()


class TestBinaryResult:
    @pytest.mark.parametrize("spawned", [False, True], ids=["loading-instance", "spawned-instance"])
    def test_matches_the_golden_results(self, golden_evaluator, spawned):
        mismatches, checked, decoded = _golden_mismatches(golden_evaluator, spawned)
        assert not mismatches, mismatches[:5]
        testbed = all((_ROOT / c["path"]).exists() for c in _GOLDEN["configs"])
        assert checked > (1000 if testbed else 50)
        # Static and disabled flags are answered from preEvaluated on the host,
        # so the binary path sees the outcomes of flags with targeting.
        for expected in (
            "DEFAULT/None/True",
            "DEFAULT/None/False",
            "TARGETING_MATCH/None/True",
            "ERROR/PARSE_ERROR/False",
            "ERROR/GENERAL/False",
            # `resolve` extras: rule reasons (custom, and spelled like
            # standard ones) and rule metadata, with and without a variant.
            "CUSTOM/None/True/extras",
            "CUSTOM/None/False/extras",
            "ERROR/None/True/extras",
            "TARGETING_MATCH/None/True/extras",
            "DEFAULT/None/True/extras",
            "DEFAULT/None/False/extras",
            # Only testbed flags give these rule reasons.
            *(("FALLBACK/None/True/extras", "DISABLED/None/True/extras") if testbed else ()),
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
            pytest.param(
                lambda r: r.update(reason="TARGETING_MATCH") if r["reason"] not in _STANDARD_REASONS else None,
                id="drops-rule-reason",
            ),
            pytest.param(
                lambda r: r.get("flagMetadata", {}).pop("details", None),
                id="drops-rule-metadata",
            ),
        ],
    )
    def test_golden_comparison_catches_a_broken_decoder(self, golden_evaluator, monkeypatch, broken):
        decode = flagd_evaluator_wasm._decode_binary_result

        def broken_decode(code, flag, read_message):
            result = decode(code, flag, read_message)
            if result is not None:
                broken(result)
            return result

        monkeypatch.setattr(flagd_evaluator_wasm, "_decode_binary_result", broken_decode)
        mismatches, _, _ = _golden_mismatches(golden_evaluator)
        assert mismatches

    def test_reports_fallback_as_default(self, golden_evaluator):
        """The core's FALLBACK (no variant, no value) is reported as DEFAULT,
        from the host cache and from a binary result."""
        response = golden_evaluator.update_state({
            "flags": {
                "static": {"state": "ENABLED", "variants": {"on": True}, "metadata": {"team": "a"}},
                "targeted": {
                    "state": "ENABLED",
                    "variants": {"on": True, "off": False},
                    "metadata": {"team": "b"},
                    "targeting": {"if": [{"==": [{"var": "x"}, 1]}, "on", None]},
                },
            }
        })
        assert response["preEvaluated"]["static"]["reason"] == "DEFAULT"
        assert golden_evaluator.evaluate("static", {}) == {
            "value": None, "reason": "DEFAULT", "flagMetadata": {"team": "a"},
        }
        assert golden_evaluator.evaluate("targeted", {"x": 2}) == {
            "value": None, "reason": "DEFAULT", "flagMetadata": {"team": "b"},
        }
        assert golden_evaluator.evaluate_bool("targeted", {"x": 2}, True) is True

    def test_answers_every_flag_before_the_first_update_with_the_cores_error(self):
        evaluator = WasmFlagEvaluator()
        assert evaluator.evaluate("any", {"targetingKey": "u"}) == {
            "value": None,
            "reason": "ERROR",
            "errorCode": "FLAG_NOT_FOUND",
            "errorMessage": "Flag state not initialized. Call update_state first.",
        }
        evaluator.close()

    def test_replaces_a_callers_flagd_for_flags_with_unknown_context_keys(self, golden_evaluator):
        golden_evaluator.update_state({
            "flags": {
                "whole": {
                    "state": "ENABLED",
                    "variants": {"on": "on", "off": "off"},
                    "defaultVariant": "off",
                    "targeting": {"if": [{"and": [
                        {"==": [{"var": "$flagd.flagKey"}, "whole"]},
                        {"==": [{"var": "targetingKey"}, ""]},
                        {"==": [{"var": {"cat": ["oth", "er"]}}, 1]},
                    ]}, "on", "off"]},
                }
            }
        })
        assert "whole" not in golden_evaluator._required_context_keys
        result = golden_evaluator.evaluate("whole", {"$flagd": {"flagKey": "spoofed"}, "other": 1})
        assert result["variant"] == "on", result

    def test_hands_out_fresh_values_and_metadata(self, golden_evaluator):
        binary = golden_evaluator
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
        # The core's FALLBACK is reported as DEFAULT.
        assert decode(0xFFFFFF | (5 << 24), flag, message) == {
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
        assert decode(0xFFFFFF | (6 << 24), flag, message) is None  # unassigned reason
        assert decode(5, flag, message) is None  # index past the table
        assert decode((5 << 27) | (4 << 24), flag, message) is None  # unassigned error code

    def test_decodes_resolve_extras(self):
        """A message without an error code is a `resolve` result's extras:
        the rule's reason replaces the reported one as is (a rule's FALLBACK
        stays FALLBACK), its metadata is merged over a copy of the table's."""
        decode = flagd_evaluator_wasm._decode_binary_result
        flag = flagd_evaluator_wasm._BinaryFlag({
            "key": "f",
            "variants": [["off", "off"], ["on", "on"]],
            "flagMetadata": {"team": "a", "details": "flag"},
        })
        has_message = flagd_evaluator_wasm._HAS_MESSAGE
        targeting_match = 2 << flagd_evaluator_wasm._REASON_SHIFT
        fallback = 5 << flagd_evaluator_wasm._REASON_SHIFT
        no_variant = flagd_evaluator_wasm._NO_VARIANT

        def message(text):
            return lambda: text

        result = decode(
            targeting_match | 1 | has_message,
            flag,
            message('{"reason":"FALLBACK","metadata":{"details":"rule","n":0.25}}'),
        )
        assert result == {
            "value": "on",
            "variant": "on",
            "reason": "FALLBACK",
            "flagMetadata": {"team": "a", "details": "rule", "n": 0.25},
        }
        assert flag.metadata == {"team": "a", "details": "flag"}, "the table is unchanged"

        # A null variant without a default: base FALLBACK, rule reason kept.
        result = decode(fallback | no_variant | has_message, flag, message('{"reason":"OFF"}'))
        assert result == {
            "value": None,
            "reason": "OFF",
            "flagMetadata": {"team": "a", "details": "flag"},
        }

        # Metadata only: the base reason, mapped as the wrapper reports it.
        result = decode(fallback | no_variant | has_message, flag, message('{"metadata":{"k":true}}'))
        assert result["reason"] == "DEFAULT"
        assert result["flagMetadata"] == {"team": "a", "details": "flag", "k": True}
        assert "errorMessage" not in result

        assert decode(targeting_match | 1 | has_message, flag, message("not json")) is None

    def test_a_rule_reason_never_decides_the_outcome(self, golden_evaluator):
        response = golden_evaluator.update_state({
            "flags": {
                "f": {
                    "state": "ENABLED",
                    "variants": {"true": True, "false": False},
                    "defaultVariant": "false",
                    "targeting": {"resolve": [True, {"var": "r"}, [["details", "rule"]]]},
                },
            }
        })
        assert response["success"], response
        for reason in ("ERROR", "DISABLED", "FALLBACK", "DEFAULT", "UNKNOWN"):
            result = golden_evaluator.evaluate("f", {"r": reason})
            assert result == {
                "value": True,
                "variant": "true",
                "reason": reason,
                "flagMetadata": {"details": "rule"},
            }
            assert golden_evaluator.evaluate_bool("f", {"r": reason}, False) is True

# ---------------------------------------------------------------------------
# Instance lifecycle: spawn from a snapshot, replace on update, recovery from
# a trap and recycling of a grown instance (#160)
# ---------------------------------------------------------------------------


def _lifecycle_config(on: str, off: str = "off") -> dict:
    """A targeting flag ``t`` that returns ``on`` when the context's ``x`` is
    truthy, and a static flag ``s``."""
    return {
        "flags": {
            "t": {
                "state": "ENABLED",
                "variants": {"on": on, "off": off},
                "defaultVariant": "off",
                "targeting": {"if": [{"var": "x"}, "on", "off"]},
            },
            "s": {"state": "ENABLED", "variants": {"a": on}, "defaultVariant": "a"},
        }
    }


_INVALID = {"flags": {"t": {"state": "ENABLED", "variants": {}}}}

# A context pointer beyond the instance's memory: the guest's read of the
# context is out of bounds and traps.
_OUT_OF_BOUNDS = 0xFFFF_FF00


@pytest.fixture
def lifecycle_evaluator():
    evaluator = WasmFlagEvaluator()
    assert evaluator.update_state(_lifecycle_config("v1"))["success"] is True
    yield evaluator
    evaluator.close()


def _trap_next_evaluation(inst) -> None:
    """Make the instance's next evaluation trap without changing the core:
    call the real export with a context pointer beyond its memory."""
    real = inst.evaluate_by_index_bin
    inst.evaluate_by_index_bin = lambda store, index, _ptr, length, ts: real(
        store, index, _OUT_OF_BOUNDS, max(length, 64), ts
    )


def _leb128(value: int) -> bytes:
    out = bytearray()
    while True:
        byte = value & 0x7F
        value >>= 7
        if value:
            out.append(byte | 0x80)
        else:
            out.append(byte)
            return bytes(out)


def _read_leb128(data: bytes, pos: int, signed: bool = False) -> tuple:
    result = shift = 0
    while True:
        byte = data[pos]
        pos += 1
        result |= (byte & 0x7F) << shift
        shift += 7
        if not byte & 0x80:
            break
    if signed and byte & 0x40:
        result -= 1 << shift
    return result, pos


def _sections(module: bytes):
    """(id, start, end) of each section's contents, in order."""
    pos = 8
    while pos < len(module):
        section_id = module[pos]
        size, start = _read_leb128(module, pos + 1)
        yield section_id, pos, start, start + size
        pos = start + size


def _mutable_globals(module: bytes) -> list:
    """(index, initial value) of each mutable global the module defines."""
    found = []
    for section_id, _, start, _ in _sections(module):
        if section_id != 6:
            continue
        count, pos = _read_leb128(module, start)
        for index in range(count):
            mutable = module[pos + 1]
            opcode = module[pos + 2]
            assert opcode in (0x41, 0x42), f"global {index}: not an i32/i64.const initializer"
            value, pos = _read_leb128(module, pos + 3, signed=True)
            assert module[pos] == 0x0B
            pos += 1
            if mutable:
                found.append((index, value))
    return found


def _export_global(module: bytes, index: int, name: str) -> bytes:
    """The module with one more export: global ``index`` as ``name``."""
    for section_id, header, start, end in _sections(module):
        if section_id != 7:
            continue
        count, entries = _read_leb128(module, start)
        encoded = name.encode()
        contents = (
            _leb128(count + 1)
            + module[entries:end]
            + _leb128(len(encoded)) + encoded + b"\x03" + _leb128(index)
        )
        return module[:header] + b"\x07" + _leb128(len(contents)) + contents + module[end:]
    raise AssertionError("the module has no export section")


class TestSnapshotAssumption:
    def test_the_stack_pointer_is_the_only_mutable_global_and_back_at_its_initial_value(
        self, tmp_path, monkeypatch
    ):
        """The memory is an idle instance's whole state: the module imports
        nothing, and its only mutable global (``__stack_pointer``, not
        exported) is at its initial value whenever no call runs. Checked on a
        copy of the module that exports the global."""
        module = flagd_evaluator_wasm._WASM_PATH.read_bytes()
        mutable = _mutable_globals(module)
        assert len(mutable) == 1, mutable
        index, initial = mutable[0]
        path = tmp_path / "exported-stack-pointer.wasm"
        path.write_bytes(_export_global(module, index, "__stack_pointer"))
        monkeypatch.setattr(flagd_evaluator_wasm, "_WASM_PATH", path)

        # Permissive: the edge-case fixture below has flags without a default variant.
        evaluator = WasmFlagEvaluator(permissive=True)
        instances = []
        spawn = evaluator._spawn

        def recording_spawn(snapshot):
            inst = spawn(snapshot)
            instances.append(inst)
            return inst

        evaluator._spawn = recording_spawn

        def stack_pointer(inst) -> int:
            return inst.instance.exports(inst.store)["__stack_pointer"].value(inst.store)

        def assert_idle():
            for inst in [evaluator._inst, *instances]:
                assert stack_pointer(inst) == initial

        assert_idle()  # after setup
        assert evaluator.update_state(_lifecycle_config("v1"))["success"] is True
        assert_idle()
        assert evaluator.evaluate("t", {"x": True})["value"] == "v1"
        assert evaluator.evaluate("t", {})["value"] == "off"
        # Rejected in both validation modes.
        assert evaluator.update_state({"flags": {"t": "not a flag"}})["success"] is False
        assert_idle()
        config = json.loads(
            (_ROOT / "tests" / "fixtures" / "binary-result-edge-flags.json").read_text()
        )
        assert evaluator.update_state(config)["success"] is True
        for key in config["flags"]:
            evaluator.evaluate(key, {"color": "blue", "tier": "premium"})
        assert_idle()
        evaluator.close()


class TestSpawn:
    def test_copies_the_snapshot_into_a_fresh_instance(self, lifecycle_evaluator):
        ev = lifecycle_evaluator
        loader = ev._inst
        with ev._lock:
            ev._respawn()
        assert ev._inst is not loader
        assert bytes(ev._inst.view) == ev._snapshot
        assert ev.evaluate("t", {"x": True})["value"] == "v1"


class TestUpdate:
    def test_loads_the_configuration_in_a_fresh_instance_and_serves_with_it(
        self, lifecycle_evaluator
    ):
        ev = lifecycle_evaluator
        before = (ev._inst, ev._snapshot)
        result = ev.update_state(_lifecycle_config("v2"))
        assert result["success"] is True
        assert sorted(result["changedFlags"]) == ["s", "t"]
        assert ev._inst is not before[0]
        assert ev._snapshot is not before[1]
        assert ev._recycle_above == 2 * len(ev._snapshot)
        assert ev.evaluate("t", {"x": True})["value"] == "v2"
        assert ev.evaluate("s", {})["value"] == "v2"

    def _assert_unchanged(self, ev, before):
        assert ev._inst is before["inst"]
        assert ev._snapshot is before["snapshot"]
        assert ev._pre_evaluated is before["pre"]
        assert ev._flag_indices is before["indices"]
        assert ev._binary_table is before["table"]
        assert ev.evaluate("t", {"x": True})["value"] == "v1"
        assert ev.evaluate("s", {})["value"] == "v1"
        # The next configuration's changed flags are relative to the one serving.
        following = ev.update_state(_lifecycle_config("v1", "other"))
        assert following["success"] is True
        assert following["changedFlags"] == ["t"]

    def _state(self, ev):
        return {
            "inst": ev._inst,
            "snapshot": ev._snapshot,
            "pre": ev._pre_evaluated,
            "indices": ev._flag_indices,
            "table": ev._binary_table,
        }

    def test_keeps_the_current_instance_serving_when_a_configuration_is_rejected(
        self, lifecycle_evaluator
    ):
        ev = lifecycle_evaluator
        before = self._state(ev)
        result = ev.update_state(_INVALID)
        assert result["success"] is False
        assert result["error"]
        self._assert_unchanged(ev, before)

    def test_keeps_the_current_instance_serving_when_loading_traps(self, lifecycle_evaluator):
        ev = lifecycle_evaluator
        before = self._state(ev)
        spawn = ev._spawn

        def trapping_spawn(snapshot):
            inst = spawn(snapshot)
            real = inst.update_state
            inst.update_state = lambda store, _ptr, length: real(store, _OUT_OF_BOUNDS, max(length, 64))
            return inst

        ev._spawn = trapping_spawn
        result = ev.update_state(_lifecycle_config("v2"))
        del ev._spawn
        assert result["success"] is False
        assert "out of bounds" in result["error"]
        self._assert_unchanged(ev, before)

    def test_concurrent_evaluations_see_whole_generations(self):
        """Each generation has its flags at other indices (pad flags first):
        an evaluation that mixed the host caches of one generation with the
        instance of another would return another flag's value."""
        flags = 8

        def generation(g: int) -> dict:
            config = {"flags": {}}
            for j in range(g % 4):
                config["flags"][f"_pad{j}"] = {
                    "state": "ENABLED",
                    "variants": {"on": "pad", "off": "pad"},
                    "defaultVariant": "off",
                    "targeting": {"if": [{"var": "x"}, "on", "off"]},
                }
            for k in reversed(range(flags)) if g % 2 else range(flags):
                config["flags"][f"f{k}"] = {
                    "state": "ENABLED",
                    "variants": {"on": f"{g}:f{k}", "off": "off"},
                    "defaultVariant": "off",
                    "targeting": {"if": [{"var": "x"}, "on", "off"]},
                }
            return config

        ev = WasmFlagEvaluator()
        assert ev.update_state(generation(0))["success"] is True
        done = threading.Event()
        errors = []
        seen = set()

        def evaluate(worker: int):
            last = 0
            i = worker
            try:
                while not done.is_set():
                    key = f"f{i % flags}"
                    i += 1
                    result = ev.evaluate(key, {"x": True})
                    assert result["variant"] == "on", result
                    g, flag = result["value"].split(":")
                    assert flag == key, result
                    assert int(g) >= last, (last, result)
                    last = int(g)
                    seen.add(last)
            except Exception as e:  # noqa: BLE001
                errors.append(e)

        workers = [threading.Thread(target=evaluate, args=(w,)) for w in range(4)]
        for worker in workers:
            worker.start()
        try:
            for g in range(1, 21):
                assert ev.update_state(generation(g))["success"] is True
                # Every evaluation after the update returns sees the new generation.
                assert ev.evaluate("f0", {"x": True})["value"] == f"{g}:f0"
                assert ev.update_state(_INVALID)["success"] is False
        finally:
            done.set()
            for worker in workers:
                worker.join()
        ev.close()
        assert not errors, errors[:3]
        assert len(seen) > 1, seen


class TestRecovery:
    def test_returns_an_error_for_the_call_that_trapped_then_evaluates_on_a_fresh_instance(
        self, lifecycle_evaluator
    ):
        ev = lifecycle_evaluator
        trapped = ev._inst
        _trap_next_evaluation(trapped)

        result = ev.evaluate("t", {"x": True})
        assert result["value"] is None
        assert result["reason"] == "ERROR"
        assert result["errorCode"] == "GENERAL"
        assert "out of bounds memory access" in result["errorMessage"]
        assert ev._inst is not trapped

        assert ev.evaluate("t", {"x": True}) == {
            "value": "v1",
            "variant": "on",
            "reason": "TARGETING_MATCH",
        }
        # The typed helpers return the default for a trapped call.
        _trap_next_evaluation(ev._inst)
        assert ev.evaluate_string("t", {"x": True}, "default") == "default"
        assert ev.evaluate_string("t", {"x": True}, "default") == "v1"
        # The fresh instance is a copy of the snapshot: a later update works too.
        assert ev.update_state(_lifecycle_config("v2"))["success"] is True
        assert ev.evaluate("t", {"x": True})["value"] == "v2"

    def test_retires_the_trapped_instance_whose_state_is_broken(self, lifecycle_evaluator):
        ev = lifecycle_evaluator
        trapped = ev._inst
        real = trapped.evaluate_by_index_bin
        _trap_next_evaluation(trapped)
        ev.evaluate("t", {"x": True})

        # The trapped instance still holds the core's evaluator borrowed:
        # every later call on it traps. It no longer serves.
        with pytest.raises(wasmtime.Trap) as trap:
            real(trapped.store, 0, 0, 0, 0)
        assert trap.value.trap_code == wasmtime.TrapCode.UNREACHABLE
        assert ev._inst is not trapped

    def test_keeps_the_instance_for_a_context_that_is_too_large(self, lifecycle_evaluator):
        ev = lifecycle_evaluator
        before = ev._inst
        with pytest.raises(ValueError, match="Context exceeds maximum size"):
            ev.evaluate("t", {"x": "x" * (2 * _MAX_CONTEXT)})
        assert ev._inst is before


class TestRecycle:
    def test_replaces_an_instance_whose_memory_grew_past_twice_the_snapshot(
        self, lifecycle_evaluator
    ):
        ev = lifecycle_evaluator
        before = ev._inst

        # A small evaluation keeps the instance.
        assert ev.evaluate("t", {"x": True})["value"] == "v1"
        assert ev._inst is before

        # A large context makes the guest grow its memory past the limit.
        big = {"x": [[]] * 150_000}
        result = ev.evaluate("t", big)
        assert (result["value"], result["variant"]) == ("v1", "on")
        assert before.memory.data_len(before.store) > ev._recycle_above
        assert ev._inst is not before
        assert _memory_size(ev) == len(ev._snapshot)

        assert ev.evaluate("t", {"x": True})["value"] == "v1"

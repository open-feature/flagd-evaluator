"""Parity tests for the filtered-context evaluation path.

When the required context keys of a flag are known, the binding reads only
those keys from the Python dict and converts just their values. These tests
check that this produces exactly the same results as the full-conversion path.

The full-conversion path is forced by wrapping each targeting rule in a dead
branch that references the whole context (``{"var": ""}``): required keys are
then unknown for the flag, so the binding converts the entire dict, while the
evaluation result is unchanged.
"""

import datetime
import json

import pytest

from flagd_evaluator import FlagEvaluator


def _force_full_context(rule):
    """Wraps a rule so that its required context keys are unknown."""
    return {
        "if": [
            {"==": [{"var": "__force_full_context__"}, "__never__"]},
            {"var": ""},
            rule,
        ]
    }


BOOL = {"on": True, "off": False}
STR = {"a": "val-a", "b": "val-b", "c": "val-c"}

FLAGS = {
    "static": {"state": "ENABLED", "variants": BOOL, "defaultVariant": "on"},
    "disabled": {"state": "DISABLED", "variants": BOOL, "defaultVariant": "on"},
    "equals": {
        "variants": BOOL,
        "defaultVariant": "off",
        "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", "off"]},
    },
    "nested": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {
            "if": [
                {"==": [{"var": "user.profile.tier"}, "gold"]},
                "b",
                {"if": [{"==": [{"var": "items.1"}, "x"]}, "c", "a"]},
            ]
        },
    },
    "var_default": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {"if": [{"in": [{"var": ["country", "US"]}, ["DE", "AT"]]}, "b", "c"]},
    },
    "fractional": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {"fractional": [["a", 34], ["b", 33], ["c", 33]]},
    },
    "fractional_by_email": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {
            "fractional": [
                {"cat": [{"var": "$flagd.flagKey"}, {"var": "email"}]},
                ["a", 50],
                ["b", 50],
            ]
        },
    },
    "semver": {
        "variants": BOOL,
        "defaultVariant": "off",
        "targeting": {"if": [{"sem_ver": [{"var": "version"}, ">=", "2.0.0"]}, "on", "off"]},
    },
    "string_ops": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {
            "if": [
                {"starts_with": [{"var": "email"}, "admin"]},
                "b",
                {"ends_with": [{"var": "email"}, "@example.com"]},
                "c",
                "a",
            ]
        },
    },
    "flagd_props": {
        "variants": BOOL,
        "defaultVariant": "off",
        "targeting": {
            "if": [
                {
                    "and": [
                        {"==": [{"var": "$flagd.flagKey"}, "flagd_props"]},
                        {">": [{"var": "$flagd.timestamp"}, 0]},
                    ]
                },
                "on",
                "off",
            ]
        },
    },
    "targeting_key_rule": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {
            "if": [
                {"===": [{"var": "targetingKey"}, None]},
                "c",
                {"==": [{"var": "targetingKey"}, "user-1"]},
                "b",
                "a",
            ]
        },
    },
    "int_flag": {
        "variants": {"low": 1, "high": 100},
        "defaultVariant": "low",
        "targeting": {"if": [{">": [{"var": "age"}, 18]}, "high", "low"]},
    },
    "float_flag": {
        "variants": {"low": 0.5, "high": 2.5},
        "defaultVariant": "low",
        "targeting": {"if": [{"<": [{"var": "score"}, 0.3]}, "high", "low"]},
    },
    "object_flag": {
        "variants": {"x": {"color": "red"}, "y": {"color": "blue", "size": [1, 2]}},
        "defaultVariant": "x",
        "targeting": {"if": [{"var": "flags.beta"}, "y", "x"]},
    },
    "null_result": {
        "variants": STR,
        "defaultVariant": "b",
        "targeting": {"if": [{"var": "does_not_exist"}, "a", None]},
    },
    "unknown_variant": {
        "variants": STR,
        "defaultVariant": "a",
        "targeting": {"if": [{"var": "tier"}, "no-such-variant", "a"]},
    },
    "with_metadata": {
        "variants": BOOL,
        "defaultVariant": "off",
        "metadata": {"team": "core", "version": 3},
        "targeting": {"if": [{"==": [{"var": "country"}, "DE"]}, "on", "off"]},
    },
}

for _flag in FLAGS.values():
    _flag.setdefault("state", "ENABLED")

FLAG_SET_METADATA = {"flagSetId": "parity", "owner": "tests"}


def _config(transform):
    flags = {}
    for key, flag in FLAGS.items():
        flag = dict(flag)
        if "targeting" in flag:
            flag["targeting"] = transform(flag["targeting"])
        flags[key] = flag
    return json.dumps({"flags": flags, "metadata": FLAG_SET_METADATA})


@pytest.fixture(scope="module")
def evaluators():
    filtered = FlagEvaluator(permissive=True)
    assert filtered.update_state(_config(lambda rule: rule))["success"]
    full = FlagEvaluator(permissive=True)
    assert full.update_state(_config(_force_full_context))["success"]

    # Sanity: the filtered evaluator knows required keys for every targeting
    # flag, the full evaluator knows none.
    targeting_flags = {k for k, f in FLAGS.items() if "targeting" in f}
    assert set(filtered._host_caches()["requiredContextKeys"]) == targeting_flags
    assert not full._host_caches()["requiredContextKeys"]
    return filtered, full


def _large_context():
    ctx = {
        "targetingKey": "user-1",
        "tier": "premium",
        "email": "admin@example.com",
        "country": "DE",
        "version": "2.1.0",
        "age": 42,
        "score": 0.1,
        "user": {"profile": {"tier": "gold"}, "id": 7},
        "items": ["w", "x", "y"],
        "flags": {"beta": True},
    }
    for i in range(110):
        if i % 4 == 0:
            ctx[f"attr_{i}"] = f"value-{i}"
        elif i % 4 == 1:
            ctx[f"attr_{i}"] = i
        elif i % 4 == 2:
            ctx[f"attr_{i}"] = {"nested": {"deep": [i, str(i), None, True]}}
        else:
            ctx[f"attr_{i}"] = [i * 1.5, None, False]
    assert len(ctx) > 100
    return ctx


CONTEXTS = {
    "empty": {},
    "small": {"targetingKey": "user-1", "tier": "premium", "country": "DE"},
    "no_targeting_key": {"tier": "basic", "email": "someone@example.com", "age": 18},
    "int_targeting_key": {"targetingKey": 12345, "email": "x@y.z"},
    "null_targeting_key": {"targetingKey": None},
    "empty_targeting_key": {"targetingKey": "", "version": "1.9.9"},
    "referenced_but_missing": {"targetingKey": "user-2", "unrelated": "value"},
    "null_values": {"tier": None, "email": None, "version": None, "age": None, "user": None},
    "wrong_types": {"tier": 1, "email": 2, "version": [1], "age": "old", "score": "x"},
    "nested": {
        "targetingKey": "user-3",
        "user": {"profile": {"tier": "gold", "extra": [1, {"a": None}]}},
        "items": ["a", "x"],
        "flags": {"beta": False},
    },
    "nested_partial": {"user": {"profile": {}}, "items": ["only-one"], "flags": {}},
    "dotted_literal_key": {"user.profile.tier": "gold", "items.1": "x"},
    "semver_v": {"targetingKey": "user-4", "version": "v2.0.0"},
    "flagd_key_in_context": {"$flagd": {"flagKey": "spoofed", "timestamp": -1}, "tier": "premium"},
    "unicode": {"targetingKey": "ü-ß-✓", "email": "admin@exämple.com", "country": "DE"},
    "large": _large_context(),
}

FLAG_KEYS = sorted(FLAGS) + ["missing_flag"]


@pytest.mark.parametrize("ctx_name", sorted(CONTEXTS))
@pytest.mark.parametrize("flag_key", FLAG_KEYS)
def test_evaluate_parity(evaluators, flag_key, ctx_name):
    filtered, full = evaluators
    ctx = CONTEXTS[ctx_name]
    assert filtered.evaluate(flag_key, ctx) == full.evaluate(flag_key, ctx)


@pytest.mark.parametrize("ctx_name", sorted(CONTEXTS))
@pytest.mark.parametrize("flag_key", FLAG_KEYS)
def test_typed_parity(evaluators, flag_key, ctx_name):
    filtered, full = evaluators
    ctx = CONTEXTS[ctx_name]
    # Whole details: filtering must not change the reason, variant or metadata either.
    for method, default in (
        ("evaluate_boolean", False),
        ("evaluate_string", "dflt"),
        ("evaluate_integer", -1),
        ("evaluate_float", -1.5),
        ("evaluate_object", {"d": 1}),
    ):
        assert getattr(filtered, method)(flag_key, ctx, default) == getattr(full, method)(
            flag_key, ctx, default
        ), method


def test_fractional_distribution_parity(evaluators):
    """Fractional bucketing must hash the same targetingKey on both paths."""
    filtered, full = evaluators
    seen = set()
    for i in range(200):
        ctx = {"targetingKey": f"user-{i}", "email": f"u{i}@example.com", "padding": i}
        a = filtered.evaluate("fractional", ctx)
        assert a == full.evaluate("fractional", ctx)
        assert filtered.evaluate("fractional_by_email", ctx) == full.evaluate(
            "fractional_by_email", ctx
        )
        seen.add(a["variant"])
    assert seen == {"a", "b", "c"}


def test_expected_values_on_filtered_path(evaluators):
    """Spot-check absolute values so parity is not trivially 'both wrong'."""
    filtered, _ = evaluators
    large = CONTEXTS["large"]
    assert filtered.evaluate("equals", large)["value"] is True
    assert filtered.evaluate("nested", large)["variant"] == "b"
    assert filtered.evaluate("nested", {"items": ["a", "x"]})["variant"] == "c"
    assert filtered.evaluate("var_default", {})["variant"] == "c"
    assert filtered.evaluate("var_default", large)["variant"] == "b"
    assert filtered.evaluate("semver", large)["value"] is True
    assert filtered.evaluate("string_ops", large)["variant"] == "b"
    assert filtered.evaluate("flagd_props", {})["value"] is True
    assert filtered.evaluate("flagd_props", CONTEXTS["flagd_key_in_context"])["value"] is True
    assert filtered.evaluate("targeting_key_rule", {})["variant"] == "c"
    assert filtered.evaluate("targeting_key_rule", large)["variant"] == "b"
    assert filtered.evaluate_integer("int_flag", large, 0)["value"] == 100
    assert filtered.evaluate_float("float_flag", large, 0.0)["value"] == 2.5
    assert filtered.evaluate("object_flag", large)["value"] == {"color": "blue", "size": [1, 2]}
    assert filtered.evaluate("null_result", large)["variant"] == "b"
    assert filtered.evaluate("unknown_variant", large)["errorCode"] == "GENERAL"
    result = filtered.evaluate("with_metadata", large)
    assert result["value"] is True
    assert result["flagMetadata"] == {
        "team": "core",
        "version": 3,
        "flagSetId": "parity",
        "owner": "tests",
    }


def test_context_dict_not_mutated(evaluators):
    filtered, _ = evaluators
    ctx = {"tier": "premium", "other": {"a": 1}}
    snapshot = json.dumps(ctx, sort_keys=True)
    filtered.evaluate("equals", ctx)
    filtered.evaluate("fractional", ctx)
    assert json.dumps(ctx, sort_keys=True) == snapshot


def test_unreferenced_unconvertible_values_are_ignored(evaluators):
    """Only referenced keys are converted, so values that cannot be converted
    to JSON are ignored unless the flag needs them (or required keys are unknown)."""
    filtered, full = evaluators
    ctx = {
        "tier": "premium",
        "when": datetime.datetime(2026, 1, 1),
        "blob": b"bytes",
        42: "non-string key",
    }
    assert filtered.evaluate("equals", ctx)["value"] is True
    assert filtered.evaluate("static", ctx)["value"] is True
    assert filtered.evaluate_boolean("static", ctx, False)["value"] is True

    # A value that is converted and cannot be is a result, not an exception.
    for result in (
        full.evaluate("equals", ctx),
        filtered.evaluate("equals", {"tier": datetime.datetime(2026, 1, 1)}),
    ):
        assert result["reason"] == "ERROR"
        assert result["errorCode"] == "INVALID_CONTEXT"


def test_update_state_switches_paths():
    """Replacing the state must replace cache and required keys too."""
    evaluator = FlagEvaluator(permissive=True)
    evaluator.update_state(json.dumps({"flags": {"f": FLAGS["static"]}}))
    assert evaluator.evaluate("f", {"tier": "premium"})["reason"] == "STATIC"

    evaluator.update_state(json.dumps({"flags": {"f": FLAGS["equals"]}}))
    assert evaluator.evaluate("f", {"tier": "premium"})["reason"] == "TARGETING_MATCH"
    assert evaluator.evaluate("f", {"tier": "premium"})["value"] is True

    full = dict(FLAGS["equals"], targeting=_force_full_context(FLAGS["equals"]["targeting"]))
    evaluator.update_state(json.dumps({"flags": {"f": full}}))
    assert evaluator.evaluate("f", {"tier": "premium"})["value"] is True


# --- Required-key extraction regressions (core, not the binding) ---
# extract_required_context_keys() in src/evaluator.rs once missed the keys these
# rules read, so every wrapper's filtered path dropped them.

EXTRACTION_REGRESSIONS = {
    "dynamic_var": (
        {"if": [{"==": [{"var": {"var": "which"}}, 1]}, "b", "a"]},
        {"which": "x", "x": 1},
    ),
    "missing": ({"if": [{"missing": ["x", "y"]}, "a", "b"]}, {"x": 1, "y": 2}),
    "missing_some": ({"if": [{"missing_some": [1, ["x", "y"]]}, "a", "b"]}, {"x": 1}),
}


def _filtered_and_full(rule, ctx):
    results = []
    for transform in (lambda r: r, _force_full_context):
        evaluator = FlagEvaluator(permissive=True)
        evaluator.update_state(
            json.dumps(
                {"flags": {"f": {"state": "ENABLED", "variants": STR, "defaultVariant": "a",
                                 "targeting": transform(rule)}}}
            )
        )
        results.append(evaluator.evaluate("f", ctx))
    return results


@pytest.mark.parametrize("name", sorted(EXTRACTION_REGRESSIONS))
def test_required_key_extraction_regressions(name):
    filtered, full = _filtered_and_full(*EXTRACTION_REGRESSIONS[name])
    assert filtered == full
    assert filtered["variant"] == "b"


# A rule that reads 65 keys (k00..k63 and $flagdUser) and picks its variant
# from two of them: contexts of up to 32 keys are walked instead of the
# required keys (#343).
WIDE_RULE = {
    "if": [
        {"or": [{"==": [{"var": f"k{i:02}"}, "__never__"]} for i in range(64)]},
        "never",
        {"cat": [{"var": "k05"}, {"var": "$flagdUser"}]},
    ]
}
WIDE_VARIANTS = {"never": "N", "ab": "AB", "b": "B", "a": "A", "": "EMPTY"}


class _Overriding(dict):
    """A dict subclass whose overrides the binding does not call (it reads
    the dict through the C API, on both walks)."""

    def __getitem__(self, key):
        return "zz"

    def __iter__(self):
        return iter(["k05"])


def _wide_evaluators():
    walked, full = FlagEvaluator(permissive=True), FlagEvaluator(permissive=True)
    for evaluator, rule in ((walked, WIDE_RULE), (full, _force_full_context(WIDE_RULE))):
        config = {"flags": {"wide": {"state": "ENABLED", "variants": WIDE_VARIANTS,
                                     "defaultVariant": "never", "targeting": rule}}}
        assert evaluator.update_state(json.dumps(config))["success"]
    return walked, full


@pytest.mark.parametrize(
    "ctx, value",
    [
        ({"k05": "a", "$flagdUser": "b"}, "AB"),
        # Non-str keys are skipped; the caller's $flagd and $flagd.* are not
        # the rule's (the core adds its own $flagd).
        ({"k05": "a", "$flagdUser": "b", 3: "int", ("t",): 1, "$flagd": {"flagKey": "x"},
          "$flagd.flagKey": "no"}, "AB"),
        ({"$flagdUser": "b"}, "B"),
        ({"k05": "a"}, "A"),
        (_Overriding({"k05": "a", "$flagdUser": "b"}), "AB"),
        # Larger than the gate: the required keys are walked.
        ({**{f"x{i}": i for i in range(40)}, "k05": "a", "$flagdUser": "b"}, "AB"),
    ],
)
def test_context_walk_of_a_wide_rule(ctx, value):
    """The context walk (#343) reads the same keys as the key walk and the
    full conversion: non-str keys, $flagd keys and dict subclasses."""
    walked, full = _wide_evaluators()
    result = walked.evaluate("wide", ctx)
    assert result["value"] == value, result
    # The same context padded past the gate takes the key walk.
    padded = type(ctx)()
    dict.update(padded, dict.items(ctx))
    dict.update(padded, {f"pad{i}": i for i in range(40)})
    assert result == walked.evaluate("wide", padded)
    # The full conversion agrees, but rejects a key that is not a str.
    if all(isinstance(key, str) for key in dict.keys(ctx)):
        assert result == full.evaluate("wide", ctx)


def test_context_walk_reports_an_unconvertible_value():
    walked, full = _wide_evaluators()
    ctx = {"k05": object(), "$flagdUser": "b"}
    result = walked.evaluate("wide", ctx)
    assert result["errorCode"] == "INVALID_CONTEXT", result
    assert result == full.evaluate("wide", ctx)

"""Tests for feature flag evaluation in flagd_evaluator."""

import json
import pytest


def test_flag_with_targeting(make_evaluator):
    """Test flag evaluation with targeting rules."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "targetedFlag": {
                "state": "ENABLED",
                "variants": {"admin": "admin-view", "user": "user-view"},
                "defaultVariant": "user",
                "targeting": {
                    "if": [
                        {"==": [{"var": "role"}, "admin"]},
                        "admin",
                        "user"
                    ]
                }
            }
        }
    }))

    # Admin user should get admin variant
    result = evaluator.evaluate("targetedFlag", {"role": "admin"})
    assert result["value"] == "admin-view"
    assert result["variant"] == "admin"

    # Regular user should get user variant
    result2 = evaluator.evaluate("targetedFlag", {"role": "user"})
    assert result2["value"] == "user-view"
    assert result2["variant"] == "user"


def test_disabled_flag(make_evaluator):
    """Test that disabled flags are handled correctly."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "disabledFlag": {
                "state": "DISABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            }
        }
    }))

    result = evaluator.evaluate("disabledFlag", {})
    assert result["reason"] == "DISABLED"
    assert result["value"] is None
    assert "errorCode" not in result
    assert "errorMessage" not in result
    assert "variant" not in result


def test_flag_with_metadata(make_evaluator):
    """Test flag evaluation with metadata."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "metadata": {
            "environment": "production",
            "version": "1.0"
        },
        "flags": {
            "metadataFlag": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on",
                "metadata": {
                    "description": "Test flag with metadata"
                }
            }
        }
    }))

    result = evaluator.evaluate("metadataFlag", {})
    # Check that metadata is present in the result
    assert "flagMetadata" in result or "flag_metadata" in result


def test_multiple_flags(make_evaluator):
    """Test evaluating multiple different flags."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "flag1": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            },
            "flag2": {
                "state": "ENABLED",
                "variants": {"red": "color-red", "blue": "color-blue"},
                "defaultVariant": "blue"
            },
            "flag3": {
                "state": "ENABLED",
                "variants": {"small": 10, "large": 100},
                "defaultVariant": "large"
            }
        }
    }))

    result1 = evaluator.evaluate_boolean("flag1", {}, False)["value"]
    assert result1 is True

    result2 = evaluator.evaluate_string("flag2", {}, "default")["value"]
    assert result2 == "color-blue"

    result3 = evaluator.evaluate_integer("flag3", {}, 0)["value"]
    assert result3 == 100


def test_evaluate_full_result(make_evaluator):
    """Test that evaluate method returns full result with all fields."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "testFlag": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "defaultVariant": "on"
            }
        }
    }))

    result = evaluator.evaluate("testFlag", {})

    # Check that all expected fields are present
    assert "value" in result
    assert "variant" in result
    assert "reason" in result

    # Check values
    assert result["value"] is True
    assert result["variant"] == "on"
    assert result["reason"] in ["STATIC", "TARGETING_MATCH", "DEFAULT"]


def test_flag_with_fractional_targeting(make_evaluator):
    """Test flag evaluation with fractional operator in targeting."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "abTestFlag": {
                "state": "ENABLED",
                "variants": {
                    "control": {"color": "blue", "size": "medium"},
                    "treatment": {"color": "green", "size": "large"}
                },
                "defaultVariant": "control",
                "targeting": {
                    "fractional": [
                        {"var": "userId"},
                        ["control", 50],
                        ["treatment", 50]
                    ]
                }
            }
        }
    }))

    result = evaluator.evaluate("abTestFlag", {"userId": "user123"})
    assert result["variant"] in ["control", "treatment"]
    assert result["value"] in [
        {"color": "blue", "size": "medium"},
        {"color": "green", "size": "large"}
    ]


def test_complex_targeting_rule(make_evaluator):
    """Test flag with complex targeting rule combining multiple operators."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
        "flags": {
            "complexFlag": {
                "state": "ENABLED",
                "variants": {"premium": "premium-feature", "basic": "basic-feature"},
                "defaultVariant": "basic",
                "targeting": {
                    "if": [
                        {
                            "and": [
                                {">": [{"var": "age"}, 18]},
                                {"starts_with": [{"var": "email"}, "premium@"]}
                            ]
                        },
                        "premium",
                        "basic"
                    ]
                }
            }
        }
    }))

    # Premium user
    result = evaluator.evaluate("complexFlag", {
        "age": 25,
        "email": "premium@example.com"
    })
    assert result["value"] == "premium-feature"

    # Basic user (wrong email)
    result2 = evaluator.evaluate("complexFlag", {
        "age": 25,
        "email": "user@example.com"
    })
    assert result2["value"] == "basic-feature"

    # Basic user (too young)
    result3 = evaluator.evaluate("complexFlag", {
        "age": 16,
        "email": "premium@example.com"
    })
    assert result3["value"] == "basic-feature"


def test_no_default_variant_reports_default_without_value(make_evaluator):
    """The core's FALLBACK (no variant, no value) is reported as DEFAULT;
    an unknown flag is ERROR with FLAG_NOT_FOUND."""

    evaluator = make_evaluator(permissive=True)
    response = evaluator.update_state(json.dumps({
        "flags": {
            "static": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "metadata": {"team": "a"},
            },
            "targeted": {
                "state": "ENABLED",
                "variants": {"on": True, "off": False},
                "targeting": {"if": [{"==": [{"var": "x"}, 1]}, "on", None]},
            },
        }
    }))
    assert response["success"], response
    static = evaluator.evaluate("static", {})
    assert static["reason"] == "DEFAULT"
    assert static["value"] is None
    assert "variant" not in static and "errorCode" not in static
    assert static["flagMetadata"] == {"team": "a"}
    targeted = evaluator.evaluate("targeted", {"x": 2})
    assert targeted["reason"] == "DEFAULT"
    assert targeted["value"] is None
    assert evaluator.evaluate_boolean("targeted", {"x": 2}, True)["value"] is True
    assert evaluator.evaluate("targeted", {"x": 1})["reason"] == "TARGETING_MATCH"
    missing = evaluator.evaluate("missing", {})
    assert missing["reason"] == "ERROR"
    assert missing["errorCode"] == "FLAG_NOT_FOUND"


def test_resolve_rule_reasons_and_metadata_pass_through(make_evaluator):
    """A `resolve` rule's reason is passed through as is (a rule's FALLBACK
    stays FALLBACK, only the core's own FALLBACK becomes DEFAULT) and never
    decides the outcome; its metadata is merged over the flag's."""

    evaluator = make_evaluator()
    response = evaluator.update_state(json.dumps({
        "metadata": {"flagSetId": "set", "team": "set"},
        "flags": {
            "f": {
                "state": "ENABLED",
                "variants": {"true": True, "false": False},
                "defaultVariant": "false",
                "metadata": {"owner": "flag"},
                "targeting": {"resolve": [True, {"var": "r"}, [["details", "rule"], ["owner", "rule"]]]},
            },
            "no-default": {
                "state": "ENABLED",
                "variants": {"on": True},
                "targeting": {"resolve": [None, "FALLBACK", [["details", "none"]]]},
            },
        },
    }))
    assert response["success"], response
    for reason in ("FALLBACK", "DISABLED", "ERROR", "ALLOWLIST"):
        result = evaluator.evaluate("f", {"r": reason})
        assert result["reason"] == reason
        assert result["value"] is True
        assert result["variant"] == "true"
        assert "errorCode" not in result
        assert result["flagMetadata"] == {
            "flagSetId": "set", "team": "set", "owner": "rule", "details": "rule",
        }
        assert evaluator.evaluate_boolean("f", {"r": reason}, False)["value"] is True
    assert evaluator.evaluate("f", {})["reason"] == "TARGETING_MATCH"
    result = evaluator.evaluate("no-default", {})
    assert result["reason"] == "FALLBACK"
    assert result["value"] is None
    assert "variant" not in result and "errorCode" not in result
    assert result["flagMetadata"]["details"] == "none"


def test_context_enrichment(make_evaluator):
    """The core adds $flagd.flagKey and $flagd.timestamp; targetingKey is the caller's."""
    evaluator = make_evaluator()
    evaluator.update_state(json.dumps({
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
            },
            "selfFlag": {
                "state": "ENABLED",
                "variants": {"match": "matched", "no": "nope"},
                "defaultVariant": "no",
                "targeting": {
                    "if": [
                        {"and": [
                            {"==": [{"var": "$flagd.flagKey"}, "selfFlag"]},
                            {">": [{"var": "$flagd.timestamp"}, 0]},
                        ]},
                        "match",
                        "no",
                    ]
                },
            },
        }
    }))
    assert evaluator.evaluate("keyFlag", {"targetingKey": "user-abc"})["value"] == "matched"
    assert evaluator.evaluate("keyFlag", {"targetingKey": "other"})["value"] == "nope"
    assert evaluator.evaluate("selfFlag", {})["value"] == "matched"

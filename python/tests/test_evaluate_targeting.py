"""Tests for the native-only ``evaluate_targeting`` function."""

import pytest

from conftest import unavailable


@pytest.fixture
def evaluate_targeting():
    try:
        from flagd_evaluator import evaluate_targeting
    except ImportError as e:
        unavailable("native", str(e))
    return evaluate_targeting


def test_evaluates_a_rule_against_a_context(evaluate_targeting):
    rule = {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}
    assert evaluate_targeting(rule, {"tier": "gold"}) == {"success": True, "result": "on"}
    assert evaluate_targeting(rule, {"tier": "free"}) == {"success": True, "result": "off"}


def test_supports_the_custom_operators(evaluate_targeting):
    rule = {"starts_with": [{"var": "email"}, "admin@"]}
    assert evaluate_targeting(rule, {"email": "admin@example.com"})["result"] is True
    assert evaluate_targeting(rule, {"email": "user@example.com"})["result"] is False

    rule = {"sem_ver": [{"var": "version"}, ">=", "1.2.0"]}
    assert evaluate_targeting(rule, {"version": "1.3.0"})["result"] is True
    assert evaluate_targeting(rule, {"version": "1.1.0"})["result"] is False


def test_a_rule_that_fails_reports_the_error(evaluate_targeting):
    result = evaluate_targeting({"unknown_operator": [1]}, {})
    assert result["success"] is False
    assert result["result"] is None
    assert result["error"]


def test_rejects_values_that_are_not_json(evaluate_targeting):
    with pytest.raises(ValueError):
        evaluate_targeting({"var": object()}, {})

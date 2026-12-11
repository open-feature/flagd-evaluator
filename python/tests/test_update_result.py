"""The update result contract (ARCHITECTURE.md, Update result and Flag-set
metadata getter), for the native and the WASM evaluator: the public result is
success, error and changedFlags; the module's plumbing feeds the host caches
only."""

import json

CONFIG = json.dumps({
    "metadata": {"flagSet": "set-a", "$internal": "x"},
    "flags": {
        "static": {"state": "ENABLED", "variants": {"on": True}, "defaultVariant": "on"},
        "targeted": {
            "state": "ENABLED",
            "variants": {"on": True, "off": False},
            "defaultVariant": "off",
            "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]},
        },
    },
})


def test_result_has_success_error_and_changed_flags(make_evaluator):
    evaluator = make_evaluator()
    result = evaluator.update_state(CONFIG)
    assert set(result) == {"success", "error", "changedFlags"}
    assert result["success"] is True
    assert result["error"] is None
    assert sorted(result["changedFlags"]) == ["static", "targeted"]
    assert evaluator.update_state(CONFIG)["changedFlags"] == []

    # The host short-circuit and the filtered path still work.
    assert evaluator.evaluate("static", {})["reason"] == "STATIC"
    assert evaluator.evaluate("targeted", {"tier": "gold"})["variant"] == "on"


def test_rejected_config_has_an_error_and_no_changed_flags(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(CONFIG)["success"]
    before = _host_caches(evaluator)
    result = evaluator.update_state(json.dumps({"flags": {"bad": {"state": "NOPE"}}}))
    assert set(result) == {"success", "error", "changedFlags"}
    assert result["success"] is False
    assert result["error"]
    assert result["changedFlags"] == []
    # The current configuration, its caches and its metadata keep serving.
    assert _host_caches(evaluator) == before
    assert evaluator.get_flag_set_metadata() == {"flagSet": "set-a"}
    assert evaluator.evaluate("static", {})["reason"] == "STATIC"
    assert evaluator.evaluate("targeted", {"tier": "gold"})["variant"] == "on"


def test_flag_set_metadata_getter(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.get_flag_set_metadata() == {}
    assert evaluator.update_state('{"flags": {"bad": {"state": "NOPE"}}}')["success"] is False
    assert evaluator.get_flag_set_metadata() == {}

    evaluator.update_state(CONFIG)
    md = evaluator.get_flag_set_metadata()
    assert md == {"flagSet": "set-a"}  # without $internal
    md["flagSet"] = "mallory"
    assert evaluator.get_flag_set_metadata() == {"flagSet": "set-a"}


def _host_caches(evaluator):
    """The host-side caches the fast path reads (pre-evaluated results,
    required context keys, flag indices), comparable before and after."""
    if hasattr(evaluator, "_host_caches"):  # native
        return evaluator._host_caches()
    return (  # WASM
        dict(evaluator._pre_evaluated),
        dict(evaluator._required_context_keys),
        dict(evaluator._flag_indices),
    )

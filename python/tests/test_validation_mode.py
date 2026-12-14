"""Validation modes (#341): Strict validates and rejects, Permissive loads at
once and reports schema errors from a background validation, Off does not
validate against the schema. Runs against both evaluators."""

import json
import logging
import threading

import pytest

BROKEN = {"state": "BROKEN", "variants": {"a": True}, "defaultVariant": "a"}
VALID = {"state": "ENABLED", "variants": {"a": True}, "defaultVariant": "a"}


def config(flag: dict) -> str:
    return json.dumps({"flags": {"f": flag}})


class Recorder:
    """An ``on_validation_warnings`` handler that records its calls."""

    def __init__(self):
        self.calls = []

    def __call__(self, errors):
        self.calls.append(errors)


def test_permissive_reports_schema_errors_in_the_background(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    result = evaluator.update_state(config(BROKEN))
    assert result["success"], result
    evaluator._wait_validation()
    assert len(handler.calls) == 1
    errors = handler.calls[0]
    assert errors and all(set(e) == {"path", "message"} for e in errors)
    assert any(e["path"].startswith("/flags") for e in errors), errors


def test_permissive_valid_config_reports_nothing(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    assert evaluator.update_state(config(VALID))["success"]
    evaluator._wait_validation()
    assert handler.calls == []


def test_newer_update_supersedes_the_validation(make_evaluator):
    started = threading.Event()
    release = threading.Event()
    calls = []

    def handler(errors):
        calls.append(errors)
        started.set()
        release.wait(5)

    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    # The worker blocks in the handler of the first report, so the invalid
    # update after it is still pending when the valid one replaces it.
    assert evaluator.update_state(json.dumps({"flags": {"first": BROKEN}}))["success"]
    assert started.wait(10)
    assert evaluator.update_state(json.dumps({"flags": {"second": BROKEN}}))["success"]
    assert evaluator.update_state(config(VALID))["success"]
    release.set()
    evaluator._wait_validation()
    assert len(calls) == 1
    assert all("second" not in e["path"] for e in calls[0])


def test_close_drops_pending_validation(make_evaluator):
    started = threading.Event()
    release = threading.Event()
    calls = []

    def handler(errors):
        calls.append(errors)
        started.set()
        release.wait(5)

    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    # The first report blocks in the handler; the second update stays pending.
    assert evaluator.update_state(config(BROKEN))["success"]
    assert started.wait(10)
    assert evaluator.update_state(json.dumps({"flags": {"g": BROKEN}}))["success"]
    closer = threading.Thread(target=evaluator.close)
    closer.start()
    release.set()
    closer.join(10)
    assert not closer.is_alive()
    assert len(calls) == 1
    # The WASM worker is a Python thread: it has exited.
    background = getattr(evaluator, "_background", None)
    if background is not None:
        assert not background._thread.is_alive()


def test_close_with_validation_in_flight_reports_nothing(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    for i in range(5):
        assert evaluator.update_state(json.dumps({"flags": {f"f{i}": BROKEN}}))["success"]
    evaluator.close()
    evaluator._wait_validation()
    count = len(handler.calls)
    # At most the report in flight before close; nothing afterwards.
    assert count <= 1
    with pytest.raises(RuntimeError):
        evaluator.update_state(config(BROKEN))
    assert len(handler.calls) == count


def test_handler_that_raises_is_logged(make_evaluator, caplog):
    def handler(errors):
        raise RuntimeError("boom")

    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    with caplog.at_level(logging.ERROR, logger="flagd_evaluator"):
        assert evaluator.update_state(config(BROKEN))["success"]
        evaluator._wait_validation()
        # The worker survives and validates the next update.
        assert evaluator.update_state(json.dumps({"flags": {"g": BROKEN}}))["success"]
        evaluator._wait_validation()
    failures = [r for r in caplog.records if "handler failed" in r.getMessage()]
    assert len(failures) == 2


def test_default_handler_logs_a_warning(make_evaluator, caplog):
    evaluator = make_evaluator(permissive=True)
    with caplog.at_level(logging.WARNING, logger="flagd_evaluator"):
        assert evaluator.update_state(config(BROKEN))["success"]
        evaluator._wait_validation()
    warnings = [r for r in caplog.records if r.levelno == logging.WARNING and r.name == "flagd_evaluator"]
    assert len(warnings) == 1
    assert "/flags" in warnings[0].getMessage()


def test_off_loads_without_schema_validation(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(validation_mode="off", on_validation_warnings=handler)
    assert evaluator.update_state(config(BROKEN))["success"]
    details = evaluator.evaluate_boolean("f", {}, False)
    assert (details["value"], details["variant"], details["reason"]) == (True, "a", "STATIC")
    evaluator._wait_validation()
    assert handler.calls == []


def test_strict_rejects_schema_errors(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(on_validation_warnings=handler)
    result = evaluator.update_state(config(BROKEN))
    assert not result["success"]
    assert make_evaluator(validation_mode="strict").update_state(config(BROKEN))["success"] is False
    evaluator._wait_validation()
    assert handler.calls == []


def test_permissive_alias_selects_permissive(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(permissive=True, on_validation_warnings=handler)
    assert evaluator.update_state(config(BROKEN))["success"]
    evaluator._wait_validation()
    assert len(handler.calls) == 1
    # The alias with the same explicit mode is fine.
    make_evaluator(permissive=True, validation_mode="permissive")


@pytest.mark.parametrize("mode", ["strict", "off"])
def test_alias_conflicting_with_mode_raises(make_evaluator, mode):
    with pytest.raises(ValueError):
        make_evaluator(permissive=True, validation_mode=mode)


def test_unknown_mode_and_bad_handler_raise(make_evaluator):
    with pytest.raises(ValueError):
        make_evaluator(validation_mode="lenient")
    with pytest.raises(TypeError):
        make_evaluator(validation_mode="permissive", on_validation_warnings=42)

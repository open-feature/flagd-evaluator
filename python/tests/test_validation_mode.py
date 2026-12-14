"""Validation modes (#341): Strict validates and rejects, Permissive loads at
once and reports schema errors from a background validation, Off does not
validate against the schema. Runs against both evaluators."""

import gc
import json
import logging
import os
import threading
import time
import warnings
import weakref
from pathlib import Path

import pytest
from conftest import native_class, wasm_class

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
    # Reports made before close() depend on how fast the updates ran: counted
    # from here, when no validation starts any more.
    closed = len(handler.calls)
    evaluator._wait_validation()
    count = len(handler.calls)
    # At most the report in flight at close; nothing afterwards.
    assert count <= closed + 1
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


def test_identical_update_is_not_validated_again(make_evaluator):
    handler = Recorder()
    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    invalid_a = config(BROKEN)
    for _ in range(2):
        assert evaluator.update_state(invalid_a)["success"]
        evaluator._wait_validation()
    assert len(handler.calls) == 1
    # A change in between: the same configuration is reported again.
    assert evaluator.update_state(config(VALID))["success"]
    evaluator._wait_validation()
    assert evaluator.update_state(invalid_a)["success"]
    evaluator._wait_validation()
    assert len(handler.calls) == 2


def test_second_close_also_waits_for_the_worker(make_evaluator):
    started = threading.Event()
    release = threading.Event()
    calls = []

    def handler(errors):
        calls.append(errors)
        started.set()
        release.wait(10)

    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=handler)
    assert evaluator.update_state(config(BROKEN))["success"]
    assert started.wait(10)
    closers = [threading.Thread(target=evaluator.close) for _ in range(2)]
    for closer in closers:
        closer.start()
    time.sleep(0.2)
    # Both wait while the handler runs.
    assert all(closer.is_alive() for closer in closers)
    release.set()
    for closer in closers:
        closer.join(10)
        assert not closer.is_alive()
    assert len(calls) == 1


def validator_threads() -> int:
    """The native worker threads of this process (Linux: thread names)."""
    count = 0
    for task in Path("/proc/self/task").iterdir():
        try:
            if (task / "comm").read_text().strip() == "flagd-validator":
                count += 1
        except OSError:
            pass
    return count


@pytest.fixture(params=[native_class, wasm_class], ids=["native", "wasm"])
def evaluator_class(request):
    return request.param()


def test_handler_referring_to_its_evaluator_does_not_leak(evaluator_class):
    # The native worker is a Rust thread: counted by name where /proc has it.
    native_threads = evaluator_class.__name__ == "FlagEvaluator" and Path("/proc/self/task").is_dir()

    class Owner:
        def __init__(self):
            self.calls = []
            self.evaluator = evaluator_class(validation_mode="permissive", on_validation_warnings=self.on_warnings)

        def on_warnings(self, errors):
            self.calls.append(errors)

    before = validator_threads() if native_threads else 0
    owner = Owner()
    assert owner.evaluator.update_state(config(BROKEN))["success"]
    owner.evaluator._wait_validation()
    assert len(owner.calls) == 1
    background = getattr(owner.evaluator, "_background", None)
    thread = background._thread if background is not None else None
    ref = weakref.ref(owner)
    # Never closed: the cycle owner -> evaluator -> handler -> owner is collected.
    del owner, background
    gc.collect()
    assert ref() is None
    if thread is not None:
        thread.join(5)
        assert not thread.is_alive()
    elif native_threads:
        deadline = time.monotonic() + 5
        while validator_threads() > before and time.monotonic() < deadline:
            time.sleep(0.01)
        assert validator_threads() <= before


@pytest.mark.skipif(not hasattr(os, "fork"), reason="POSIX only")
def test_forked_child_validates(make_evaluator):
    calls = []
    evaluator = make_evaluator(validation_mode="permissive", on_validation_warnings=calls.append)
    # The worker runs in the parent before the fork.
    assert evaluator.update_state(config(VALID))["success"]
    evaluator._wait_validation()
    with warnings.catch_warnings():
        warnings.simplefilter("ignore", DeprecationWarning)  # fork of a multi-threaded process
        pid = os.fork()
    if pid == 0:
        code = 1
        try:
            assert evaluator.update_state(json.dumps({"flags": {"child": BROKEN}}))["success"]
            evaluator._wait_validation()
            code = 0 if len(calls) == 1 else 2
            evaluator.close()
        except BaseException:
            code = 3
        finally:
            os._exit(code)
    deadline = time.monotonic() + 30
    while True:
        done, status = os.waitpid(pid, os.WNOHANG)
        if done:
            break
        if time.monotonic() > deadline:
            os.kill(pid, 9)
            os.waitpid(pid, 0)
            pytest.fail("the forked child hung")
        time.sleep(0.01)
    assert os.waitstatus_to_exitcode(status) == 0
    assert calls == []


class _Tracked(bytearray):
    """A configuration whose release a weak reference shows."""


def test_wasm_idle_worker_holds_no_configuration():
    cls = wasm_class()
    handler = Recorder()
    evaluator = cls(validation_mode="permissive", on_validation_warnings=handler)
    try:
        # The first update starts the worker, which compiles the validator.
        assert evaluator.update_state(config(VALID))["success"]
        evaluator._wait_validation()
        config_bytes = _Tracked(config(BROKEN).encode())
        refs = [weakref.ref(config_bytes)]
        evaluator._background.submit(config_bytes)
        del config_bytes
        evaluator._wait_validation()
        assert len(handler.calls) == 1
        gc.collect()
        assert evaluator._background._thread.is_alive()
        assert all(ref() is None for ref in refs)
    finally:
        evaluator.close()


def test_strict_rejection_is_the_validation_result_and_keeps_serving(make_evaluator):
    evaluator = make_evaluator()
    assert evaluator.update_state(config(VALID))["success"]
    result = evaluator.update_state(config(BROKEN))
    assert result["success"] is False
    assert result["changedFlags"] == []
    report = json.loads(result["error"])
    assert report["valid"] is False
    assert report["errors"] and all(set(e) == {"path", "message"} for e in report["errors"])
    assert any(e["path"].startswith("/flags") for e in report["errors"]), report
    # The previous configuration keeps serving.
    details = evaluator.evaluate_boolean("f", {}, False)
    assert (details["value"], details["reason"]) == (True, "STATIC")


def test_strict_validates_each_update_of_one_flag(make_evaluator):
    """After a valid load, one flag changed to invalid is rejected, and the
    same flag changed to another valid definition loads."""
    other = {"state": "ENABLED", "variants": {"a": "x"}, "defaultVariant": "a"}
    evaluator = make_evaluator()
    assert evaluator.update_state(json.dumps({"flags": {"f": VALID, "g": other}}))["success"]
    rejected = evaluator.update_state(json.dumps({"flags": {"f": VALID, "g": BROKEN}}))
    assert rejected["success"] is False
    assert json.loads(rejected["error"])["valid"] is False
    assert evaluator.evaluate_string("g", {}, "")["value"] == "x"
    changed = {"state": "ENABLED", "variants": {"a": "y"}, "defaultVariant": "a"}
    result = evaluator.update_state(json.dumps({"flags": {"f": VALID, "g": changed}}))
    assert result["success"], result
    assert result["changedFlags"] == ["g"]
    assert evaluator.evaluate_string("g", {}, "")["value"] == "y"


def test_wasm_strict_compiles_the_validator_at_construction():
    cls = wasm_class()
    from flagd_evaluator_wasm import _Validator

    evaluator = cls()
    try:
        assert isinstance(evaluator._validator, _Validator)
        assert evaluator._background is None
    finally:
        evaluator.close()


def test_wasm_off_never_creates_a_validator(monkeypatch, tmp_path):
    cls = wasm_class()
    import flagd_evaluator_wasm

    # Off never reads the validation module: a missing file is fine.
    monkeypatch.setattr(flagd_evaluator_wasm, "_VALIDATOR_PATH", tmp_path / "missing.wasm")
    created = []
    real = flagd_evaluator_wasm._Validator.__init__

    def recording(self, engine):
        created.append(self)
        real(self, engine)

    monkeypatch.setattr(flagd_evaluator_wasm._Validator, "__init__", recording)
    evaluator = cls(validation_mode="off")
    try:
        assert evaluator.update_state(config(BROKEN))["success"]
        assert evaluator._validator is None and evaluator._background is None
        assert created == []
    finally:
        evaluator.close()


def test_wasm_permissive_compiles_the_validator_on_the_first_job(monkeypatch, tmp_path, caplog):
    cls = wasm_class()
    import flagd_evaluator_wasm

    good = flagd_evaluator_wasm._VALIDATOR_PATH
    monkeypatch.setattr(flagd_evaluator_wasm, "_VALIDATOR_PATH", tmp_path / "missing.wasm")
    handler = Recorder()
    # Construction does not touch the validation module.
    evaluator = cls(validation_mode="permissive", on_validation_warnings=handler)
    try:
        assert evaluator._validator is None
        assert evaluator._background._validator is None
        # A validation module that cannot be compiled fails the background
        # job only: the update has loaded, the failure is logged.
        with caplog.at_level(logging.ERROR, logger="flagd_evaluator"):
            assert evaluator.update_state(config(BROKEN))["success"]
            evaluator._wait_validation()
        assert any("background validation failed" in r.getMessage() for r in caplog.records)
        assert handler.calls == []
        # The next job compiles it again, and warnings arrive.
        monkeypatch.setattr(flagd_evaluator_wasm, "_VALIDATOR_PATH", good)
        assert evaluator.update_state(json.dumps({"flags": {"g": BROKEN}}))["success"]
        evaluator._wait_validation()
        assert evaluator._background._validator is not None
        assert len(handler.calls) == 1
    finally:
        evaluator.close()


def test_wasm_strict_refuses_a_validator_module_without_its_exports(monkeypatch, tmp_path):
    cls = wasm_class()
    import flagd_evaluator_wasm

    # The evaluator module under the validator's name: no validate_flags.
    lacking = tmp_path / "flagd_validator.wasm"
    lacking.write_bytes(flagd_evaluator_wasm._WASM_PATH.read_bytes())
    monkeypatch.setattr(flagd_evaluator_wasm, "_VALIDATOR_PATH", lacking)
    with pytest.raises(RuntimeError, match=r"flagd_validator\.wasm.*lacks the export 'validate_flags'"):
        cls()
    # Off and Permissive construct without it.
    cls(validation_mode="off").close()
    cls(validation_mode="permissive").close()

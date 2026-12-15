"""Incremental updates (#330): the native evaluator loads only the flags that
changed since its configuration, and every update gives what a whole load
gives: the changed flags, every result, the host caches and the flag-set
metadata. The WASM evaluator (#331) loads them in a copy of its current
instance, with a memory bound that makes it load whole now and then."""

import json
import random

import pytest

CONTEXTS = [
    {},
    {"targetingKey": "u-1", "role": "admin", "email": "a3@x.io", "version": "1.4.0"},
    {"targetingKey": "u-2", "email": "b@x.io", "version": "1.0.1"},
]


def config(ver, removed, evaluator, flag_set):
    flags = {}
    for i, v in enumerate(ver):
        if i in removed:
            continue
        kind = i % 5
        if kind == 0:
            flag = {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": v + 1, "off": 0}}
        elif kind == 1:
            flag = {
                "state": "ENABLED", "defaultVariant": "off", "variants": {"on": True, "off": False},
                "targeting": {"if": [{"in": [{"var": "email"}, [f"a{v}@x.io", "b@x.io"]]}, "on", "off"]},
                "metadata": {"v": v},
            }
        elif kind == 2:
            flag = {
                "state": "ENABLED", "defaultVariant": "red", "variants": {"red": "#f00", "green": "#0f0"},
                "targeting": {"fractional": [
                    {"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]},
                    ["red", 10 + v], ["green", 50],
                ]},
            }
        elif kind == 3:
            flag = {
                "state": "ENABLED", "defaultVariant": "no", "variants": {"yes": "Y", "no": "N"},
                "targeting": {"if": [
                    {"$ref": "isAdmin"}, "yes",
                    {"sem_ver": [{"var": "version"}, ">=", f"1.{v}.0"]}, "yes", None,
                ]},
            }
        else:
            flag = {"state": "DISABLED", "defaultVariant": "off", "variants": {"on": v + 1, "off": 0}}
        flags[f"flag-{i}"] = flag
    return {
        "$evaluators": {"isAdmin": {"==": [{"var": "role"}, evaluator]}},
        "flags": flags,
        "metadata": {"flagSetId": flag_set},
    }


def test_incremental_updates_equal_whole_loads(make_evaluator):
    rnd = random.Random(330)
    n = 60
    ver, removed, evaluator, flag_set = [0] * n, {n - 1}, "admin", "s1"
    keys = ["missing"] + [f"flag-{i}" for i in range(n)]
    ev = make_evaluator()
    previous = None
    for step in range(24):
        if step > 0:
            for _ in range(rnd.randrange(4) + 1):
                ver[rnd.randrange(n)] += 1
            if rnd.random() < 0.33:
                removed ^= {rnd.randrange(n)}
            r = rnd.random()
            if r < 0.12:
                evaluator += "x"
            elif r < 0.24:
                flag_set += "x"
        if step == 10:
            # A rename: one flag removed and another added in the same sync.
            removed = (removed | {3}) - {n - 1}
        cfg = config(ver, removed, evaluator, flag_set)
        if step == 16:
            cfg = {"flags": {}}  # an empty flag set, and back
        text = json.dumps(cfg)
        if step % 7 == 6:
            bad = json.dumps({"flags": {"x": {"state": "ENABLED", "defaultVariant": "nope", "variants": {"a": 1}}}})
            before = ev.evaluate_all(CONTEXTS[1])
            assert ev.update_state(bad)["success"] is False
            assert ev.evaluate_all(CONTEXTS[1]) == before
        got = ev.update_state(text)
        assert got["success"], got["error"]

        # A whole load: the previous configuration in other whitespace, so
        # no flag's text matches.
        whole = make_evaluator()
        if previous is not None:
            assert whole.update_state(json.dumps(previous, indent=1))["success"]
        want = whole.update_state(text)
        assert got["changedFlags"] == want["changedFlags"], f"step {step}"
        previous = cfg

        fresh = make_evaluator()
        assert fresh.update_state(text)["success"]
        for ctx in CONTEXTS:
            for key in keys:
                assert ev.evaluate(key, ctx) == fresh.evaluate(key, ctx), f"step {step}, {key}"
            assert ev.evaluate_all(ctx) == fresh.evaluate_all(ctx)
        assert ev.get_flag_set_metadata() == fresh.get_flag_set_metadata()
        if hasattr(ev, "_host_caches"):
            assert ev._host_caches() == fresh._host_caches()
    if hasattr(ev, "_incremental_loads"):
        assert ev._incremental_loads >= 10
        assert ev._incremental_errors == 0, ev._last_incremental_error


def wasm_evaluator(make_evaluator):
    ev = make_evaluator()
    if not hasattr(ev, "_incremental_loads"):
        import pytest

        pytest.skip("WASM evaluator only")
    return ev


def test_wasm_loads_whole_past_the_memory_bound(make_evaluator):
    ev = wasm_evaluator(make_evaluator)
    ver = [0] * 50
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["success"]
    ver[7] += 1
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["changedFlags"] == ["flag-7"]
    assert ev._incremental_loads == 1
    # Pretend the last whole load was smaller than any instance.
    ev._whole_bytes = 1
    ver[10] += 1
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["changedFlags"] == ["flag-10"]
    assert ev._incremental_loads == 1
    assert ev._whole_bytes > 1
    assert ev.evaluate("flag-10", {})["value"] == 2


def test_wasm_shrinking_set_ends_at_a_whole_load(make_evaluator):
    ev = wasm_evaluator(make_evaluator)
    n = 3000
    ver = [0] * n
    removed = set()
    assert ev.update_state(json.dumps(config(ver, removed, "admin", "s1")))["success"]
    big = len(ev._snapshot)
    removed |= set(range(30))
    assert len(ev.update_state(json.dumps(config(ver, removed, "admin", "s1")))["changedFlags"]) == 30
    assert ev._incremental_loads == 1
    removed |= set(range(300, n))
    text = json.dumps(config(ver, removed, "admin", "s1"))
    assert ev.update_state(text)["success"]
    assert ev._incremental_loads == 1
    fresh = make_evaluator()
    assert fresh.update_state(text)["success"]
    assert len(ev._snapshot) < big
    assert len(ev._snapshot) <= len(fresh._snapshot)
    for ctx in CONTEXTS:
        assert ev.evaluate_all(ctx) == fresh.evaluate_all(ctx)
    assert ev._incremental_errors == 0, ev._last_incremental_error


def test_wasm_incremental_failure_falls_back_to_the_whole_load(make_evaluator, monkeypatch):
    ev = wasm_evaluator(make_evaluator)
    ver = [0] * 50
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["success"]
    served = []

    def failing_merge(result, records):
        served.append(ev.evaluate("flag-10", {})["value"])
        # Not one of the module's own errors: any exception falls back.
        raise OverflowError("injected")

    monkeypatch.setattr(ev, "_merge_load", failing_merge)
    ver[10] += 1
    got = ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))
    assert got["success"], got["error"]
    assert got["changedFlags"] == ["flag-10"]
    assert served == [1], "the current generation serves during the attempt"
    assert ev._incremental_errors == 1
    assert "injected" in ev._last_incremental_error
    assert ev._incremental_loads == 0
    assert ev.evaluate("flag-10", {})["value"] == 2

    monkeypatch.undo()
    ver[15] += 1
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["changedFlags"] == ["flag-15"]
    assert ev._incremental_loads == 1
    assert ev._incremental_errors == 1


def test_permissive_incremental_update_is_validated_in_the_background(make_evaluator):
    calls = []
    ev = make_evaluator(validation_mode="permissive", on_validation_warnings=calls.append)
    ver = [0] * 50
    cfg = config(ver, set(), "admin", "s1")
    assert ev.update_state(json.dumps(cfg))["success"]
    ev._wait_validation()
    assert calls == []
    # One flag breaks the schema: loaded at once (incrementally where the
    # evaluator can), and reported from the background validation.
    cfg["flags"]["flag-10"]["state"] = "BROKEN"
    got = ev.update_state(json.dumps(cfg))
    assert got["success"], got["error"]
    assert got["changedFlags"] == ["flag-10"]
    if hasattr(ev, "_incremental_loads"):
        assert ev._incremental_loads == 1
        assert ev._incremental_errors == 0, ev._last_incremental_error
    ev._wait_validation()
    assert len(calls) == 1
    assert any(e["path"].startswith("/flags") for e in calls[0]), calls[0]


def test_wasm_incremental_memory_error_is_not_swallowed(make_evaluator, monkeypatch):
    ev = wasm_evaluator(make_evaluator)
    ver = [0] * 50
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["success"]

    def failing_merge(result, records):
        raise MemoryError("injected")

    monkeypatch.setattr(ev, "_merge_load", failing_merge)
    ver[10] += 1
    with pytest.raises(MemoryError):
        ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))
    assert ev._incremental_errors == 0
    monkeypatch.undo()
    assert ev.evaluate("flag-10", {})["value"] == 1


class _RecordingValidator:
    """Wraps the evaluator's validator: records the bytes each Strict
    validation receives (#362)."""

    def __init__(self, inner):
        self.inner = inner
        self.validated = []

    def validate(self, config_bytes):
        self.validated.append(bytes(config_bytes))
        return self.inner.validate(config_bytes)


def test_wasm_strict_incremental_validates_only_what_it_loaded(make_evaluator, monkeypatch):
    """Strict validates what each update loaded, before publishing (#362):
    the whole configuration on the first load, only the changed flags (with
    the non-flag members, take_load_reduced) on an incremental update. An
    invalid changed flag is rejected with the validator's JSON, the old
    state keeps serving with its tokens and no whole load runs; a valid
    change then loads incrementally."""
    ev = wasm_evaluator(make_evaluator)
    recorder = _RecordingValidator(ev._validator)
    ev._validator = recorder
    ver = [0] * 50
    cfg = config(ver, set(), "admin", "s1")
    whole = json.dumps(cfg)
    assert ev.update_state(whole)["success"]
    assert recorder.validated == [whole.encode()]
    held = ev._tokens
    assert len(held) == 24 * 50

    # Record each load from here on (whole: no token records); the
    # rejection must run no whole load.
    import flagd_evaluator_wasm

    loads = []
    real_load = flagd_evaluator_wasm._Instance.load

    def load(inst, config_bytes, known=b""):
        loads.append("incremental" if known else "whole")
        return real_load(inst, config_bytes, known)

    monkeypatch.setattr(flagd_evaluator_wasm._Instance, "load", load)

    broken = json.loads(json.dumps(cfg))
    broken["flags"]["flag-10"]["state"] = "BROKEN"
    rejected = ev.update_state(json.dumps(broken))
    assert rejected["success"] is False
    assert rejected["changedFlags"] == []
    report = json.loads(rejected["error"])
    assert report["valid"] is False and report["errors"], report
    # Validated: the changed flag only.
    assert json.loads(recorder.validated[1])["flags"] == {"flag-10": broken["flags"]["flag-10"]}
    assert loads == ["incremental"]
    assert ev._incremental_errors == 0
    # The old state keeps serving, with its tokens.
    assert ev._tokens == held
    assert ev.evaluate("flag-10", {})["value"] == 1
    assert ev._incremental_loads == 0

    ver[10] += 1
    changed = config(ver, set(), "admin", "s1")
    got = ev.update_state(json.dumps(changed))
    assert got["success"], got["error"]
    assert got["changedFlags"] == ["flag-10"]
    assert len(recorder.validated) == 3
    assert loads == ["incremental", "incremental"]
    reduced = json.loads(recorder.validated[2])
    assert reduced["flags"] == {"flag-10": changed["flags"]["flag-10"]}
    assert {k: v for k, v in reduced.items() if k != "flags"} == {k: v for k, v in changed.items() if k != "flags"}
    assert ev._incremental_loads == 1
    assert ev.evaluate("flag-10", {})["value"] == 2
    assert ev._tokens != held



def test_wasm_strict_incremental_without_reduced_validates_the_whole(make_evaluator, monkeypatch):
    """An incremental load that hands over no reduced configuration
    (take_load_reduced returns nothing) is validated whole (#362): a missing
    reduced text costs a validation, never skips one."""
    ev = wasm_evaluator(make_evaluator)
    recorder = _RecordingValidator(ev._validator)
    ev._validator = recorder
    ver = [0] * 50
    assert ev.update_state(json.dumps(config(ver, set(), "admin", "s1")))["success"]

    import flagd_evaluator_wasm

    real_load = flagd_evaluator_wasm._Instance.load

    def load(inst, config_bytes, known=b""):
        result, records, _ = real_load(inst, config_bytes, known)
        return result, records, b""

    monkeypatch.setattr(flagd_evaluator_wasm._Instance, "load", load)
    ver[10] += 1
    changed = json.dumps(config(ver, set(), "admin", "s1"))
    got = ev.update_state(changed)
    assert got["success"], got["error"]
    assert ev._incremental_loads == 1
    assert recorder.validated[-1] == changed.encode()

"""Incremental updates (#330): the native evaluator loads only the flags that
changed since its configuration, and every update gives what a whole load
gives: the changed flags, every result, the host caches and the flag-set
metadata. The WASM evaluator (#331) loads them in a copy of its current
instance, with a memory bound that makes it load whole now and then."""

import json
import random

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
    ver, removed, evaluator, flag_set = [0] * n, set(), "admin", "s1"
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
        cfg = config(ver, removed, evaluator, flag_set)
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

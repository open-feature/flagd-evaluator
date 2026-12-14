"""Incremental updates (#330): the native evaluator loads only the flags that
changed since its configuration, and every update gives what a whole load
gives: the changed flags, every result, the host caches and the flag-set
metadata. (The WASM evaluator loads whole: the same contract.)"""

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

"""The two context filters over (plan keys, context keys) pairs around the
gate (#343). Every context key is a plan key (the context walk's worst case).

- wasm: the WASM evaluator's plan walk and context walk, called directly:
  the numbers behind _CONTEXT_WALK_FACTOR.
- native: an evaluation of a flag whose rule reads the plan's keys and
  matches on its first one (so the filter dominates), through the gate:
  compare it before and after a change to CONTEXT_WALK_FACTOR.

    .venv/bin/python benchmarks/context_walk.py
"""

import json
import statistics
import sys
import timeit
from pathlib import Path

# The WASM evaluator is imported from the source tree (python/), as in the tests.
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

CASES = [(9, 8), (32, 2), (32, 8), (32, 16), (64, 4), (64, 8), (64, 16), (64, 40),
         (256, 16), (256, 32), (256, 64), (256, 128), (4096, 2), (4096, 512),
         (4096, 1024), (4096, 2048)]


def per_call_ns(fn):
    timer = timeit.Timer(fn)
    n, _ = timer.autorange()
    return statistics.median(timer.repeat(repeat=5, number=n)) / n * 1e9


def case(n, m):
    keys = [f"key{i:05}" for i in range(n)]
    ctx = {keys[i * n // m]: "value" for i in range(m)}
    ctx[keys[0]] = "value"
    return keys, ctx


def wide_config(keys):
    rest = {"or": [{"==": [{"var": k}, "value"]} for k in keys[1:]]} if len(keys) > 1 else False
    rule = {"if": [{"==": [{"var": keys[0]}, "value"]}, "on", rest, "on", "off"]}
    return json.dumps({"flags": {"wide": {"state": "ENABLED", "variants": {"on": True, "off": False},
                                          "defaultVariant": "off", "targeting": rule}}})


def main():
    try:
        import flagd_evaluator_wasm as w
    except ImportError as e:
        w = None
        print(f"wasm\tskipped: {e} (uv sync --group wasm)")
    from flagd_evaluator import FlagEvaluator

    for n, m in CASES:
        keys, ctx = case(n, m)
        line = f"plan={n}\tctx={m}"
        # A plan under the walk minimum keeps no frozenset: never walked.
        if w is not None and hasattr(w, "_context_walk") and n >= getattr(w, "_MIN_WALK_PLAN", 0):
            plan = w._ContextPlan(keys)
            p = per_call_ns(lambda: w._plan_walk(ctx, plan))
            c = per_call_ns(lambda: w._context_walk(ctx, plan))
            line += f"\twasm plan {p:.0f} ns context {c:.0f} ns ratio {c / p:.2f}"
        ev = FlagEvaluator(permissive=True)
        assert ev.update_state(wide_config(keys))["success"]
        assert ev.evaluate("wide", ctx)["value"] is True
        line += f"\tnative eval {per_call_ns(lambda: ev.evaluate('wide', ctx)):.0f} ns"
        print(line, flush=True)


if __name__ == "__main__":
    main()

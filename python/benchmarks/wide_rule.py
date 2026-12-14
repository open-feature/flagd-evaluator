"""A rule that reads 4,096 context keys, evaluated with a 2-key context
(#343): filtering the context should cost the context, not the rule.
"first" matches the first branch of the if chain, "last" the last one.
Mirrors BenchmarkE14_WideRule_SmallContext in go/. Runs the native
evaluator and, when installed, the WASM one (it says when it skips it):

    .venv/bin/python benchmarks/wide_rule.py

Prints one line per evaluator and case: the median of the per-call means
over several timed rounds, in µs.
"""

import statistics
import sys
import timeit
from pathlib import Path

# The WASM evaluator is imported from the source tree (python/), as in the tests.
sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

KEYS = 4096


def wide_config(n):
    """One flag whose branch i matches when k<i> is "v" (as in #336)."""
    chain = ",".join(f'{{"==":[{{"var":"k{i}"}},"v"]}},"on"' for i in range(n))
    return (
        '{"flags":{"wide":{"state":"ENABLED","variants":{"on":true,"off":false},'
        f'"defaultVariant":"off","targeting":{{"if":[{chain},"off"]}}}}}}}}'
    )


def evaluators():
    from flagd_evaluator import FlagEvaluator

    yield "native", FlagEvaluator(permissive=True)
    try:
        from flagd_evaluator_wasm import WasmFlagEvaluator
    except ImportError as e:
        print(f"wasm\tskipped: {e} (uv sync --group wasm)")
        return
    yield "wasm", WasmFlagEvaluator(permissive=True)


def main():
    config = wide_config(KEYS)
    cases = [
        ("first", {"targetingKey": "user-1", "k0": "v"}),
        ("last", {"targetingKey": "user-1", f"k{KEYS - 1}": "v"}),
    ]
    for name, ev in evaluators():
        ev.update_state(config)
        for case, ctx in cases:
            result = ev.evaluate("wide", ctx)
            assert result["value"] is True, result
            timer = timeit.Timer(lambda: ev.evaluate("wide", ctx))
            n, _ = timer.autorange()
            rounds = timer.repeat(repeat=7, number=n)
            print(f"{name}\t{case}\t{statistics.median(rounds) / n * 1e6:.2f} µs")


if __name__ == "__main__":
    main()

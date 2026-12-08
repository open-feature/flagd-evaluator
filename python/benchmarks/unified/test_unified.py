"""Unified comparison benchmark (benchmarks/shared/SPEC.md): timing part.

pytest-benchmark measures U1-U5 (single call per iteration, auto-calibrated),
U6/U7 (pedantic rounds: N threads x K calls on a persistent ThreadPoolExecutor,
aggregate wall time) and L1 (update with 1,000 generated flags).
Bytes/op (tracemalloc) and M1 (retained memory) are measured separately by
collect.py so tracing never distorts these timings.

Run via benchmarks/run-python.sh. Set BENCH_SMOKE=1 for a quick sanity run.
"""

from __future__ import annotations

import os
import threading
from concurrent.futures import ThreadPoolExecutor

import pytest
from bench_common import (
    IMPLS,
    SCENARIOS,
    SINGLE_THREAD_IDS,
    THREADED_IDS,
    check_load,
    generate_flags_json,
    loaded,
    make_impl,
    prepare,
)

SMOKE = os.environ.get("BENCH_SMOKE") == "1"
# U6/U7: calls per thread per round, rounds, warmup rounds
THREAD_CALLS = 200 if SMOKE else 2_000
THREAD_ROUNDS = 2 if SMOKE else 10
THREAD_WARMUP = 1 if SMOKE else 2
# L1
L1_FLAGS = 1_000
L1_ROUNDS = 3 if SMOKE else 20
L1_WARMUP = 1 if SMOKE else 3


@pytest.fixture(scope="module", params=IMPLS)
def impl(request):
    return make_impl(request.param)


def _tag(benchmark, impl, scenario, threads=1, **extra):
    benchmark.group = scenario
    benchmark.extra_info.update(
        {"impl": impl.name, "scenario": scenario, "threads": threads, **extra}
    )


@pytest.mark.parametrize("sid", SINGLE_THREAD_IDS)
def test_single(benchmark, impl, sid):
    sc = SCENARIOS[sid]
    inst = loaded(impl)
    fn, args = prepare(impl, inst, sc)
    _tag(benchmark, impl, sid, calls_per_round=1)
    result = benchmark(fn, *args)
    assert sc.expected(impl.value(result))


@pytest.mark.parametrize("sid", THREADED_IDS)
def test_threaded(benchmark, impl, sid):
    sc = SCENARIOS[sid]
    n = sc.threads
    inst = loaded(impl)
    fn, args = prepare(impl, inst, sc)
    errors: list[BaseException] = []
    lock = threading.Lock()

    def worker():
        r = None
        for _ in range(THREAD_CALLS):
            r = fn(*args)
        if not sc.expected(impl.value(r)):
            with lock:
                errors.append(
                    AssertionError(f"{impl.name} {sid}: got {impl.value(r)!r}")
                )

    with ThreadPoolExecutor(max_workers=n) as pool:
        # start all workers up-front so thread creation is outside the timed rounds
        list(pool.map(lambda _: None, range(n)))

        def one_round():
            for f in [pool.submit(worker) for _ in range(n)]:
                f.result()

        _tag(benchmark, impl, sid, threads=n, calls_per_round=n * THREAD_CALLS)
        benchmark.pedantic(
            one_round, rounds=THREAD_ROUNDS, warmup_rounds=THREAD_WARMUP, iterations=1
        )
    assert not errors, errors


def test_l1(benchmark, impl):
    payload = impl.payload(generate_flags_json(L1_FLAGS))
    inst = impl.new()
    check_load(
        impl, impl.load(inst, payload)
    )  # first load outside timing; rounds measure a full re-sync
    _tag(benchmark, impl, "L1", flags=L1_FLAGS, calls_per_round=1)
    benchmark.pedantic(
        impl.load, args=(inst, payload), rounds=L1_ROUNDS, warmup_rounds=L1_WARMUP
    )

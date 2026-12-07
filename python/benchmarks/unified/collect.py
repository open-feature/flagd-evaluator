"""Unified comparison benchmark: memory metrics + result assembly.

Usage (from python/):
    python benchmarks/unified/collect.py --bench-json <pytest-benchmark.json> --out <rows.json>
    python benchmarks/unified/collect.py --m1 <impl>          # internal, one fresh process per impl

bytes/op (U1-U5): tracemalloc, measured apart from the timing runs. For each call
we record (traced peak during the call - traced memory before the call) and average
over a batch, minus the same figure for a no-op call (harness overhead). This is the
peak Python-heap footprint of one call (transient objects + the returned result).
tracemalloc only sees the Python allocator: Rust (PyO3) and wasm linear-memory
allocations are invisible, so the native/WASM numbers are lower bounds.

M1: each impl in a fresh interpreter. Build the 10,000-flag payload and an empty
instance, gc + malloc_trim, take a baseline, load, gc + malloc_trim, measure again.
mb = VmRSS delta (sees Rust/wasm memory too); tracemalloc delta goes in notes.
"""

from __future__ import annotations

import argparse
import ctypes
import gc
import json
import os
import subprocess
import sys
import tracemalloc
from pathlib import Path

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
    runtime_info,
)

SMOKE = os.environ.get("BENCH_SMOKE") == "1"
BYTES_BATCH = 200 if SMOKE else 5_000
BYTES_WARMUP = 50 if SMOKE else 1_000
M1_FLAGS = 10_000

L1_NOTES = {
    "evaluator": "JSON string in; strict JSON-schema validation (boon) on every update",
    "evaluator-wasm": "dict in (wrapper json.dumps it, json.loads the response); "
    "strict JSON-schema validation inside wasm",
    "flagd-core": "JSON string in, as InProcessResolver passes it; published 2.0.0 does NOT "
    "schema-validate (validation landed on python-sdk-contrib main after 2.0.0, #471)",
}

# ---------------------------------------------------------------------------
# bytes/op
# ---------------------------------------------------------------------------


def _peak_per_call(fn, args, n: int) -> float:
    get, reset = tracemalloc.get_traced_memory, tracemalloc.reset_peak
    total = 0
    for _ in range(n):
        before = get()[0]
        reset()
        r = fn(*args)
        total += get()[1] - before
        del r
    return total / n


def bytes_per_op() -> dict[tuple[str, str], float]:
    out: dict[tuple[str, str], float] = {}

    def noop(*_a):
        return None

    for name in IMPLS:
        impl = make_impl(name)
        inst = loaded(impl)
        for sid in SINGLE_THREAD_IDS:
            fn, args = prepare(impl, inst, SCENARIOS[sid])
            for _ in range(BYTES_WARMUP):
                fn(*args)
            gc.collect()
            gc.disable()
            tracemalloc.start()
            try:
                base = _peak_per_call(noop, args, BYTES_BATCH)
                val = _peak_per_call(fn, args, BYTES_BATCH)
            finally:
                tracemalloc.stop()
                gc.enable()
            out[(name, sid)] = max(0.0, val - base)
    return out


# ---------------------------------------------------------------------------
# M1
# ---------------------------------------------------------------------------


def _rss_bytes() -> int:
    with open("/proc/self/status") as f:
        for line in f:
            if line.startswith("VmRSS:"):
                return int(line.split()[1]) * 1024
    raise RuntimeError("VmRSS not found")


def _trim() -> None:
    gc.collect()
    try:
        ctypes.CDLL("libc.so.6").malloc_trim(0)
    except (OSError, AttributeError):
        pass


def m1_child(name: str) -> None:
    impl = make_impl(name)
    payload = impl.payload(generate_flags_json(M1_FLAGS))
    inst = impl.new()
    _trim()
    tracemalloc.start()
    t0 = tracemalloc.get_traced_memory()[0]
    rss0 = _rss_bytes()
    check_load(impl, impl.load(inst, payload))
    _trim()
    t1 = tracemalloc.get_traced_memory()[0]
    rss1 = _rss_bytes()
    tracemalloc.stop()
    json.dump({"rss_delta": rss1 - rss0, "traced_delta": t1 - t0}, sys.stdout)


def m1(name: str) -> dict:
    res = subprocess.run(
        [sys.executable, __file__, "--m1", name],
        capture_output=True,
        text=True,
        check=True,
    )
    return json.loads(res.stdout)


# ---------------------------------------------------------------------------
# Assembly
# ---------------------------------------------------------------------------


def _row(
    impl,
    scenario,
    threads=None,
    ns=None,
    ops=None,
    bpo=None,
    ms=None,
    mb=None,
    notes=None,
):
    runtime, runtime_version = runtime_info()
    return {
        "lang": "python",
        "impl": impl.name,
        "impl_version": impl.version(),
        "runtime": runtime,
        "runtime_version": runtime_version,
        "scenario": scenario,
        "threads": threads,
        "ns_per_op": ns,
        "ops_per_sec": ops,
        "bytes_per_op": bpo,
        "ms": ms,
        "mb": mb,
        "notes": notes,
    }


def assemble(bench_json: Path) -> list[dict]:
    data = json.loads(bench_json.read_text())
    timings: dict[tuple[str, str], dict] = {}
    for b in data["benchmarks"]:
        info = b["extra_info"]
        timings[(info["impl"], info["scenario"])] = {"mean": b["stats"]["mean"], **info}

    bpo = bytes_per_op()
    impls = {n: make_impl(n) for n in IMPLS}
    rows: list[dict] = []
    for name, impl in impls.items():
        for sid in SINGLE_THREAD_IDS:
            t = timings.get((name, sid))
            if t is None:
                continue
            rows.append(
                _row(
                    impl,
                    sid,
                    threads=1,
                    ns=t["mean"] * 1e9,
                    bpo=bpo.get((name, sid)),
                    notes="bytes_per_op: tracemalloc peak Python-heap bytes/call"
                    + (
                        ""
                        if name == "flagd-core"
                        else " (Rust/wasm allocations not visible)"
                    ),
                )
            )
        for sid in THREADED_IDS:
            t = timings.get((name, sid))
            if t is None:
                continue
            calls = t["calls_per_round"]
            ops = calls / t["mean"]
            base_sid = "U2" if SCENARIOS[sid].context == "SMALL" else "U3"
            base = timings.get((name, base_sid))
            scaling = (
                f"; {ops * base['mean']:.2f}x vs 1-thread {base_sid}" if base else ""
            )
            rows.append(
                _row(
                    impl,
                    sid,
                    threads=t["threads"],
                    ns=t["mean"] / calls * 1e9,
                    ops=ops,
                    notes=(
                        "ns_per_op = wall time / total ops across all threads (aggregate)"
                        f"{scaling}; {impl.gil_note()}"
                    ),
                )
            )
        t = timings.get((name, "L1"))
        if t is not None:
            rows.append(
                _row(
                    impl,
                    "L1",
                    ms=t["mean"] * 1e3,
                    notes=(
                        f"re-sync of {t['flags']} generated flags into an already-loaded "
                        f"instance; {L1_NOTES[name]}"
                    ),
                )
            )
        m = m1(name)
        rows.append(
            _row(
                impl,
                "M1",
                mb=m["rss_delta"] / 1e6,
                notes=(
                    f"VmRSS delta after loading {M1_FLAGS} flags into an empty instance "
                    f"(gc+malloc_trim before/after); tracemalloc Python-heap delta "
                    f"{m['traced_delta'] / 1e6:.2f} MB"
                ),
            )
        )
    return rows


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--m1")
    ap.add_argument("--bench-json", type=Path)
    ap.add_argument("--out", type=Path)
    a = ap.parse_args()
    if a.m1:
        m1_child(a.m1)
        return
    rows = assemble(a.bench_json)
    a.out.parent.mkdir(parents=True, exist_ok=True)
    a.out.write_text(json.dumps(rows, indent=2) + "\n")
    w = max(len(r["impl"]) for r in rows)
    for r in rows:
        print(
            f"{r['scenario']:<3} {r['impl']:<{w}} thr={r['threads'] or '-':<3} "
            + "  ".join(
                f"{k}={r[k]:,.1f}"
                for k in ("ns_per_op", "ops_per_sec", "bytes_per_op", "ms", "mb")
                if r[k] is not None
            )
        )
    print(f"wrote {a.out}")


if __name__ == "__main__":
    main()

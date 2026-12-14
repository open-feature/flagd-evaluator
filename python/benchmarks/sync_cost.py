"""What a sync costs (#330, #331): update_state of the native evaluator (or,
with SYNC_IMPL=wasm, the WASM evaluator) for n
flags with 1, 10% or 100% of them changed, alternating between two versions
of the configuration (the configurations of go/sync_cost_test.go). Run one
case per process for its peak RSS:

    SYNC_CASE=20000/10pct .venv/bin/python benchmarks/sync_cost.py
    PYTHONPATH=. SYNC_IMPL=wasm SYNC_CASE=20000/1 .venv/bin/python benchmarks/sync_cost.py

Prints one Markdown row: flags, changed, median update ms, RSS after the
syncs and the peak RSS during the syncs (VmHWM, reset after the first load),
in MiB; for the WASM evaluator also the snapshot (MiB) and the incremental
loads.
"""

import gc
import os
import time

if os.environ.get("SYNC_IMPL") == "wasm":
    from flagd_evaluator_wasm import WasmFlagEvaluator as FlagEvaluator
else:
    from flagd_evaluator import FlagEvaluator


def changed(i, every):
    """Whether flag i changes between the versions (go/sync_cost_test.go's
    syncCostChanged): all flags for every = 1, otherwise the flag at offset
    1 + j % 3 of the j-th block of every flags, which has targeting."""
    if every < 0:
        return i % -every != 0
    if every == 0:
        return False
    if every == 1:
        return True
    j = i // every
    return i - j * every == 1 + j % 3


def sync_cost_config(n, every, version):
    parts = []
    for i in range(n):
        v = version if changed(i, every) else 0
        k = i % 5
        if k == 0:
            parts.append(f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v + 1},"off":0}}}}')
        elif k == 1:
            parts.append(f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"off","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"and":[{{"==":[{{"var":"tier"}},"premium-{i}-{v}"]}},{{"in":[{{"var":"email"}},["a{i}@x.io","b@x.io"]]}}]}},"on","off"]}},"metadata":{{"team":"t{i % 7}"}}}}')
        elif k == 2:
            parts.append(f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"red","variants":{{"red":"#f00","green":"#0f0","blue":"#00f"}},"targeting":{{"fractional":[{{"cat":[{{"var":"$flagd.flagKey"}},{{"var":"targetingKey"}}]}},["red",50],["green",{30 + v}],["blue",{20 + i}]]}}}}')
        elif k == 3:
            parts.append(f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"v1","variants":{{"v1":{{"limit":10,"name":"basic"}},"v2":{{"limit":100,"name":"pro"}}}},"targeting":{{"if":[{{"sem_ver":[{{"var":"version"}},">=","2.{i}.{v}"]}},"v2",{{"starts_with":[{{"var":"email"}},"admin{i}"]}},"v2","v1"]}}}}')
        else:
            parts.append(f'"flag-{i}":{{"state":"DISABLED","defaultVariant":"off","variants":{{"on":{v + 1},"off":0}}}}')
    return '{"flags":{' + ",".join(parts) + '},"metadata":{"flagSetId":"sync-cost"}}'


def status(field):
    with open("/proc/self/status") as f:
        for line in f:
            if line.startswith(field + ":"):
                return int(line.split()[1]) * 1024
    return -1


def drift_config(ver):
    """go/sync_cost_test.go's driftConfig: rules shared (they depend on
    i % 10), ver[i] changes flag i's variants."""
    parts = []
    for i, v in enumerate(ver):
        r = i % 10
        k = i % 5
        if k == 0:
            parts.append(f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v + 1},"off":0}}}}')
        elif k == 1:
            parts.append(
                f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"off","variants":{{"on":{v + 1},"off":0}},'
                f'"targeting":{{"if":[{{"and":[{{"==":[{{"var":"tier"}},"premium-{r}"]}},'
                f'{{"in":[{{"var":"email"}},["a{r}@x.io","b@x.io"]]}}]}},"on","off"]}}}}'
            )
        elif k == 2:
            parts.append(
                f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"red","variants":{{"red":"#f00","green":"#0f0","blue":"{v}"}},'
                f'"targeting":{{"fractional":[{{"cat":[{{"var":"$flagd.flagKey"}},{{"var":"targetingKey"}}]}},'
                f'["red",50],["green",30],["blue",{20 + r}]]}}}}'
            )
        elif k == 3:
            parts.append(
                f'"flag-{i}":{{"state":"ENABLED","defaultVariant":"v1","variants":{{"v1":{{"limit":{v}}},"v2":{{"limit":100}}}},'
                f'"targeting":{{"if":[{{"sem_ver":[{{"var":"version"}},">=","2.{r}.0"]}},"v2",'
                f'{{"starts_with":[{{"var":"email"}},"admin{r}"]}},"v2","v1"]}}}}'
            )
        else:
            parts.append(f'"flag-{i}":{{"state":"DISABLED","defaultVariant":"off","variants":{{"on":{v + 1},"off":0}}}}')
    return '{"flags":{' + ",".join(parts) + '},"metadata":{"flagSetId":"drift"}}'


def main():
    n_text, change = os.environ.get("SYNC_CASE", "1000/1").split("/")
    n = int(n_text)
    mib = lambda b: f"{b / (1024 * 1024):.2f}"  # noqa: E731
    if change in ("drift", "shrink"):
        # RSS after a whole load, then after 100 and 200 syncs of 1% (drift)
        # or after a sync to 10% of the flags (shrink), and the peak.
        ev = FlagEvaluator()
        ver = [0] * n
        assert ev.update_state(drift_config(ver))["success"]
        gc.collect()
        row = [str(n), change, mib(status("VmRSS"))]
        if change == "drift":
            step = n // 100
            for s in range(1, 201):
                start = ((s - 1) % 100) * step
                for i in range(start, start + step):
                    ver[i] += 1
                r = ev.update_state(drift_config(ver))
                assert r["success"] and len(r["changedFlags"]) == step, s
                if s in (100, 200):
                    gc.collect()
                    row.append(mib(status("VmRSS")))
        else:
            r = ev.update_state(drift_config(ver[: n // 10]))
            assert r["success"] and len(r["changedFlags"]) == n - n // 10
            gc.collect()
            row.append(mib(status("VmRSS")))
        row.append(mib(status("VmHWM")))
        print("| " + " | ".join(row) + " |")
        return
    every = n if change == "1" else 100 if change == "1pct" else 10 if change == "10pct" else -10 if change == "90pct" else 1
    configs = [sync_cost_config(n, every, 0), sync_cost_config(n, every, 1)]
    want = sum(1 for i in range(n) if changed(i, every))
    ev = FlagEvaluator()
    assert ev.update_state(configs[0])["success"]
    gc.collect()
    with open("/proc/self/clear_refs", "w") as f:
        f.write("5")  # resets VmHWM
    syncs = 7 if n > 1000 else 21
    times = []
    for i in range(1, syncs + 1):
        start = time.perf_counter()
        r = ev.update_state(configs[i % 2])
        times.append((time.perf_counter() - start) * 1000)
        assert r["success"], r["error"]
        assert len(r["changedFlags"]) == want, (len(r["changedFlags"]), want)
    times.sort()
    gc.collect()
    row = f"| {n} | {change} | {times[len(times) // 2]:.1f} | {mib(status('VmRSS'))} | {mib(status('VmHWM'))} |"
    if hasattr(ev, "_snapshot"):
        row += f" {mib(len(ev._snapshot))} | {ev._incremental_loads} |"
    print(row)


if __name__ == "__main__":
    main()

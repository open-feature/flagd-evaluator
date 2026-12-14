"""What a sync costs (#330): update_state of the native evaluator for n
flags with 1, 10% or 100% of them changed, alternating between two versions
of the configuration (the configurations of go/sync_cost_test.go). Run one
case per process for its peak RSS:

    SYNC_CASE=20000/10pct .venv/bin/python benchmarks/sync_cost.py

Prints one Markdown row: flags, changed, median update ms, RSS after the
syncs and the peak RSS during the syncs (VmHWM, reset after the first load),
in MiB.
"""

import gc
import os
import time

from flagd_evaluator import FlagEvaluator


def sync_cost_config(n, every, version):
    parts = []
    for i in range(n):
        v = version if every > 0 and i % every == 0 else 0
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


def main():
    n_text, change = os.environ.get("SYNC_CASE", "1000/1").split("/")
    n = int(n_text)
    every = n if change == "1" else 10 if change == "10pct" else 1
    configs = [sync_cost_config(n, every, 0), sync_cost_config(n, every, 1)]
    want = -(-n // every)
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
    mib = lambda b: f"{b / (1024 * 1024):.2f}"  # noqa: E731
    print(f"| {n} | {change} | {times[len(times) // 2]:.1f} | {mib(status('VmRSS'))} | {mib(status('VmHWM'))} |")


if __name__ == "__main__":
    main()

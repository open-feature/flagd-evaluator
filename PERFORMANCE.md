# Performance

How the flagd-evaluator wrappers compare with the native JSON Logic implementation each flagd provider uses today: `flagd/core` (Go), `flagd-core` (Java, Python), `Flagd.Core` (.NET) and `@openfeature/flagd-core` (JS). Everything below comes from **one run on main at `0fac558`** (2026-12-13) unless a table says otherwise. The method, scenarios and how to run them are in [BENCHMARKS.md](BENCHMARKS.md) and [benchmarks/shared/SPEC.md](benchmarks/shared/SPEC.md); the raw run is posted on [issue #61](https://github.com/open-feature/flagd-evaluator/issues/61#issuecomment-7681653875).

`evaluator` is stateful mode, `evaluator-cache` is compile-cache mode (the default in Go, Java and .NET). U1–U5 are single-thread latency per evaluation, U6/U7 aggregate throughput with 4 and 16 threads, M1 the resident memory (RSS) after loading 10,000 flags with the managed or live heap in brackets, L1 the time to load 1,000 flags into a live instance. Memory is in MB (10^6 bytes).

## Summary

| Language | Evaluator vs native | Latency (U2, U3) | Throughput (U6, U7) | Allocation per U2 | Memory (M1) | Load 1k flags (L1) | Why |
|---|---|---|---|---|---|---|---|
| **Go** | wasm (wazero), stateful / cache vs flagd/core | 640 / 635 ns vs 11.5 / 62.6 µs: **18× / 99× faster** | 4.8 / 8.5 M/s vs 0.26 / 0.08 M/s: **18× / 107×** | 160 B vs 7.6 kB | 78 / 50 MB vs 61 MB | 44 / 46 ms vs 63 ms | The host answers static flags itself and sends only the context keys a rule needs; the core evaluates a compiled rule. flagd/core re-parses and boxes per call. The stateful pool costs memory; compile-cache mode is below flagd/core's heap. |
| **Java** (JDK 21, Endive 1.3.0, jffi) | wasm (Redline), stateful / cache vs flagd-core | 778 / 742 ns vs 330 ns / 2.77 µs: **2.4× slower on U2, 3.7× faster on U3** | 1.6 / 1.0 M/s vs 5.8 / 2.2 M/s: **3.6× / 2.2× slower** | 352 B vs 2.1 kB | 250 / 212 MB vs 144 MB | 55 / 69 ms vs 13 ms | flagd-core's small-context U2 is a few allocations on a JIT-compiled tree; the WASM call has a fixed cost per evaluation and a pool that waits when all instances are busy. Large contexts and fractional/semver rules favor the evaluator. |
| **.NET** (Wasmtime) | stateful / cache vs Flagd.Core | 475 / 474 ns vs 5.8 / 61 µs: **12× / 129×** | 4.0 / 3.5 M/s vs 0.43 / 0.08 M/s: **9× / 45×** | 80 B vs 10.8 kB | 107 / 62 MB vs 85 MB | 24 / 24 ms vs 375 ms | Flagd.Core is far slower per evaluation and allocates 135× more; loading it costs 1.3 GB of allocation per 1,000 flags. |
| **JS** (Node 26) | one WASM instance vs @openfeature/flagd-core | 365 / 367 ns vs 155 ns / 12.2 µs: **2.4× slower on U2, 33× faster on U3** | n/a (no shared-memory threads) | 199 B vs 461 B | 48 MB vs 50 MB | 18.5 vs 31 ms | Small contexts are cheap for the JS tree walker; the cost of crossing into WASM shows up. U5 is a tie (422 vs 416 ns). |
| **Python, native** (PyO3) | native binding vs flagd-core | 707 / 656 ns vs 4.1 / 4.4 µs: **5.8× / 6.7×** | 1.23 / 1.17 M/s vs 0.165 / 0.156 M/s: **7.5×** | 245 B vs 832 B | 23 MB vs 38 MB | 12.5 ms vs 3.1 ms | No WASM boundary and the core's compiled rules; the load cost is the strict schema validation that flagd-core skips. |
| **Python, WASM** (wasmtime-py) | WASM vs flagd-core | 30.5 / 31.2 µs vs 4.1 / 4.4 µs: **7× slower** | 0.022 / 0.009 M/s vs 0.165 / 0.156 M/s | 5.3 kB vs 832 B | 57 MB vs 38 MB | 22.5 ms vs 3.1 ms | wasmtime-py pays a Python-level call and `dict`/JSON conversion per evaluation. This is why Python uses the native bindings. |
| **Rust** (reference) | native core | 397 ns / 6.1 µs | 9.0 / 1.1 M/s | – | 11.6 MB heap | 13.2 ms | The cost of the core itself, without any host. |

Where the evaluator wins: every language with a heavy native baseline (Go, .NET, Python native) and the large-context and fractional rules in Java and JS (sem_ver is close to a tie). Where native wins: Java and JS on small contexts (U2), Java under concurrency (U6/U7), and load time in Java and Python. The evaluator is the same code, test suite and behavior in all languages; the per-language numbers decide the integration (see [README.md](README.md)).

## Go (wazero)

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | **54 ns** | **640 ns** | **635 ns** | **681 ns** | **755 ns** | **4.78 M/s** | **8.45 M/s** | 78 MB (52) | **43.9 ms** |
| *evaluator (stateful), d398ed5 (history)* | *8 ns* | *577 ns* | *577 ns* | *616 ns* | *686 ns* | *5.44 M/s* | *8.29 M/s* | *177 MB (152)* | *46.4 ms* |
| evaluator (compile-cache) | 55 ns | 683 ns | 691 ns | 749 ns | 820 ns | 4.1 M/s | 7.96 M/s | 50 MB (23) | 46.4 ms |
| *evaluator (compile-cache), d398ed5 (history)* | *8 ns* | *604 ns* | *603 ns* | *638 ns* | *712 ns* | *4.95 M/s* | *8.15 M/s* | *97 MB (71)* | *50.3 ms* |
| flagd/core | 606 ns | 11.5 µs | 62.6 µs | 12.1 µs | 10.8 µs | 0.264 M/s | 0.0791 M/s | 61 MB (43) | 62.6 ms |

Allocation per evaluation (`go test -benchmem`, 2 rounds):

| Scenario | Approach | B/op | allocs/op |
|---|---|---:|---:|
| U1 | evaluator | 160 | 2 |
| U1 | evaluator-cache | 160 | 2 |
| U1 | flagd-core | 808 | 22 |
| U2 | evaluator | 160 | 2 |
| U2 | evaluator-cache | 160 | 2 |
| U2 | flagd-core | 7,631 | 170 |
| U3 | evaluator | 160 | 2 |
| U3 | evaluator-cache | 160 | 2 |
| U3 | flagd-core | 32,249 | 736 |
| U4 | evaluator | 176 | 3 |
| U4 | evaluator-cache | 176 | 3 |
| U4 | flagd-core | 7,146 | 174 |
| U5 | evaluator | 160 | 2 |
| U5 | evaluator-cache | 160 | 2 |
| U5 | flagd-core | 7,439 | 148 |
| U6 | evaluator | 164 | 2 |
| U6 | evaluator-cache | 167 | 2 |
| U6 | flagd-core | 7,650 | 170 |
| U7 | evaluator | 163 | 2 |
| U7 | evaluator-cache | 162 | 2 |
| U7 | flagd-core | 32,356 | 736 |
| L1 | evaluator | 20,593,595 | – |
| L1 | evaluator-cache | 11,946,907 | – |
| L1 | flagd-core | 79,291,869 | – |

The evaluator's 160 B/op (96 B at `d398ed5`) is the fresh result per call that #204 introduced for pre-evaluated flags; it also explains U1 (54 ns, was 8 ns). The Go runtime's GC count is not reported per scenario by the harness.

## Java (JDK 21, Endive 1.3.0)

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | 8 ns | 778 ns | **742 ns** | **684 ns** | **869 ns** | 1.62 M/s | 1.04 M/s | 250 MB (61) | 54.6 ms |
| *evaluator (stateful), d398ed5 (history)* | *4 ns* | *690 ns* | *702 ns* | *657 ns* | *771 ns* | *1.71 M/s* | *0.57 M/s* | *348 MB (101)* | *59.9 ms* |
| evaluator (compile-cache) | **6 ns** | 764 ns | 767 ns | 712 ns | 922 ns | 1.58 M/s | 0.993 M/s | 212 MB (53) | 69.1 ms |
| *evaluator (compile-cache), d398ed5 (history)* | *5 ns* | *690 ns* | *720 ns* | *702 ns* | *795 ns* | *1.62 M/s* | *0.56 M/s* | *271 MB (52)* | *63.2 ms* |
| flagd-core | 19 ns | **330 ns** | 2.77 µs | 718 ns | 983 ns | **5.76 M/s** | **2.24 M/s** | 144 MB (12) | **12.8 ms** |

Allocation per operation (JMH `-prof gc`, `gc.alloc.rate.norm`, mean of 2 rounds; L1 is per load):

| Scenario | impl | B/op |
|---|---|---:|
| U1 | evaluator | 40 B |
| U1 | evaluator-cache | 40 B |
| U1 | flagd-core | 104 B |
| U2 | evaluator | 352 B |
| U2 | evaluator-cache | 352 B |
| U2 | flagd-core | 2,120 B |
| U3 | evaluator | 352 B |
| U3 | evaluator-cache | 352 B |
| U3 | flagd-core | 13,408 B |
| U4 | evaluator | 340 B |
| U4 | evaluator-cache | 360 B |
| U4 | flagd-core | 3,520 B |
| U5 | evaluator | 336 B |
| U5 | evaluator-cache | 336 B |
| U5 | flagd-core | 5,064 B |
| U6 | evaluator | 363 B |
| U6 | evaluator-cache | 384 B |
| U6 | flagd-core | 2,139 B |
| U7 | evaluator | 398 B |
| U7 | evaluator-cache | 358 B |
| U7 | flagd-core | 13,461 B |
| L1 | evaluator | 8.7 MB |
| L1 | evaluator-cache | 7.7 MB |
| L1 | flagd-core | 55.0 MB |

| Scenario | impl | alloc MB/s | GC count | GC time |
|---|---|---:|---:|---:|
| U6 | evaluator | 562 | 13 | 15 ms |
| U6 | evaluator-cache | 578 | 15 | 17 ms |
| U6 | flagd-core | 11736 | 260 | 124 ms |
| U7 | evaluator | 393 | 35 | 15 ms |
| U7 | evaluator-cache | 339 | 31 | 14 ms |
| U7 | flagd-core | 28740 | 318 | 222 ms |

For U6/U7 the table above shows the allocation rate and the GC count and time over the whole measurement (3 warmup × 2 s are excluded; 5 × 3 s measured). The evaluator allocates 352 B per call against flagd-core's 2.1–13.5 kB and spends about 15 ms in GC over the run against 124–222 ms.

Java uses a pool of up to the CPU count (#206); U6/U7 wait when all instances are busy, which is why flagd-core keeps the throughput scenarios. JDK 25 (Redline via Panama) was **not measured** in this run.

## .NET (Wasmtime)

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | 25 ns | **475 ns** | **474 ns** | **435 ns** | **522 ns** | **4.01 M/s** | 3.46 M/s | 107 MB (28) | **24.3 ms** |
| *evaluator (stateful), d398ed5 (history)* | *7 ns* | *443 ns* | *453 ns* | *404 ns* | *491 ns* | *4.69 M/s* | *3.69 M/s* | *196 MB (54)* | *31.1 ms* |
| evaluator (compile-cache) | **23 ns** | 488 ns | 480 ns | 447 ns | 523 ns | 3.78 M/s | **3.5 M/s** | 62 MB (15) | 24.4 ms |
| *evaluator (compile-cache), d398ed5 (history)* | *7 ns* | *440 ns* | *455 ns* | *414 ns* | *488 ns* | *4.41 M/s* | *3.67 M/s* | *85 MB (13)* | *27.7 ms* |
| Flagd.Core | 54 ns | 5.82 µs | 61.1 µs | 6.6 µs | 5.49 µs | 0.427 M/s | 0.077 M/s | 85 MB (9) | 375.3 ms |

Allocation (BenchmarkDotNet `MemoryDiagnoser`, from one extra BenchmarkDotNet run: B/op and Gen counts per 1000 operations both come from that run, so a few B/op differ slightly from the timing round's JSON):

| Scenario | Approach | B/op | Gen0 / Gen1 / Gen2 per 1000 ops |
|---|---|---:|---|
| U1 | evaluator | 80 | 0.00849 / 0 / 0 |
| U1 | evaluator-cache | 80 | 0.00849 / 0 / 0 |
| U1 | flagd-core | 168 | 0.0178 / 0 / 0 |
| U2 | evaluator | 80 | 0.00763 / 0 / 0 |
| U2 | evaluator-cache | 80 | 0.00763 / 0 / 0 |
| U2 | flagd-core | 10,804 | 1.14 / 0.00763 / 0 |
| U3 | evaluator | 80 | 0.00763 / 0 / 0 |
| U3 | evaluator-cache | 80 | 0.00763 / 0 / 0 |
| U3 | flagd-core | 55,706 | 5.92 / 0.366 / 0 |
| U4 | evaluator | 80 | 0.00811 / 0 / 0 |
| U4 | evaluator-cache | 80 | 0.00811 / 0 / 0 |
| U4 | flagd-core | 13,645 | 1.45 / 0.0153 / 0 |
| U5 | evaluator | 80 | 0.00763 / 0 / 0 |
| U5 | evaluator-cache | 80 | 0.00763 / 0 / 0 |
| U5 | flagd-core | 9,460 | 0.999 / 0.00763 / 0 |
| U6 | evaluator | 80 | 0.0083 / 0 / 0 |
| U6 | evaluator-cache | 80 | 0.0083 / 0 / 0 |
| U6 | flagd-core | 10,805 | 1.16 / 0.0664 / 0 |
| U7 | evaluator | 80 | 0.0083 / 0 / 0 |
| U7 | evaluator-cache | 80 | 0.0083 / 0 / 0 |
| U7 | flagd-core | 56,619 | 6.25 / 1.88 / 0 |
| L1 | evaluator | 5,265,394 | 375 / 344 / 219 |
| L1 | evaluator-cache | 2,634,477 | 188 / 156 / 0 |
| L1 | flagd-core | 1,281,835,912 | 136,000 / 1,000 / 0 |

## JS (Node 26)

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | **7 ns** | 365 ns | **367 ns** | **369 ns** | 422 ns | n/a | n/a | 48 MB (6) | **18.5 ms** |
| *evaluator (stateful), d398ed5 (history)* | *6 ns* | *354 ns* | *351 ns* | *354 ns* | *394 ns* | *n/a* | *n/a* | *119 MB (47)* | *23.2 ms* |
| @openfeature/flagd-core | 32 ns | **155 ns** | 12.2 µs | 598 ns | **416 ns** | n/a | n/a | 50 MB (12) | 30.8 ms |

The JS evaluator is one WASM instance (no pool). The M1 heap is V8 `heapUsed`; the WASM memory shows in the RSS. The `d398ed5` heap figure (47 MB) was measured on a different basis and is not comparable.

## Python

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (native PyO3) | **251 ns** | **707 ns** | **656 ns** | **595 ns** | **654 ns** | **1.23 M/s** | **1.17 M/s** | 23 MB | 12.5 ms |
| *evaluator (native PyO3), d398ed5 (history)* | *167 ns* | *563 ns* | *573 ns* | *531 ns* | *544 ns* | *1.23 M/s* | *1.25 M/s* | *62 MB* | *14.3 ms* |
| evaluator (WASM) | 276 ns | 30.5 µs | 31.2 µs | 29.7 µs | 30.4 µs | 0.0219 M/s | 0.00873 M/s | 57 MB | 22.5 ms |
| *evaluator (WASM), d398ed5 (history)* | *216 ns* | *21.4 µs* | *21.6 µs* | *21.7 µs* | *22.0 µs* | *0.04 M/s* | *0.03 M/s* | *123 MB* | *26.4 ms* |
| flagd-core | 743 ns | 4.09 µs | 4.41 µs | 7.9 µs | 9.29 µs | 0.165 M/s | 0.156 M/s | 38 MB | **3.1 ms** |
| *flagd-core, d398ed5 (history)* | *667 ns* | *3.39 µs* | *3.71 µs* | *6.66 µs* | *7.87 µs* | *0.20 M/s* | *0.15 M/s* | *39 MB* | *2.2 ms* |

Python's native (PyO3) evaluator is the default; the WASM evaluator is an informative extra column. Since `d398ed5`, **every Python row got slower, the native baseline included**: flagd-core U2–U5 are 18–21 % slower (3.39 → 4.09 µs on U2) and its L1 is 2.2 → 3.1 ms, the native evaluator U2–U5 are 12–26 % slower (U2 563 → 707 ns; round 1 726 ns, round 2 688 ns), and the WASM evaluator U2–U5 are 35–43 % slower (21.4 → 30.5 µs on U2). A roughly uniform slowdown that includes the code this repository does not change points at the machine or the Python 3.14.10 runtime for this run, not at a change in the PyO3 binding (such as #270 or #211). It was not re-checked on a quiet machine, so the absolute Python numbers should be read against the same-run flagd-core column.

## Rust (reference)

| Scenario | Value |
|---|---:|
| U1 | 80 ns |
| U2 / U3 / U4 / U5 | 397 ns / 6.15 µs / 443 ns / 469 ns |
| U6 / U7 | 8.97 M/s / 1.13 M/s |
| L1 | 13.2 ms |
| M1 (live heap) | 11.6 MB (43 MB at `d398ed5`) |

## Memory after loading 10,000 flags

RSS delta in MB with the heap delta in brackets, **median of 3 fresh processes** per row. `873c5ba` is main before #311 and #317 merged; `0fac558` includes #311, #317 and #319.

| Language | Approach | `d398ed5` | `873c5ba` | **`0fac558`** |
|---|---|---:|---:|---:|
| Go | evaluator (stateful) | 177 (152) | 129 (103) | **78 (52)** |
| Go | evaluator (compile-cache) | 97 (71) | 49 (22) | **50 (23)** |
| Go | flagd/core | 59 (43) | 59 (43) | **61 (43)** |
| Java 21 | evaluator (stateful) | 348 (101) | 268 (83) | **250 (61)** |
| Java 21 | evaluator (compile-cache) | 271 (52) | 219 (50) | **212 (53)** |
| Java 21 | flagd-core | 152 (12) | 165 (12) | **144 (12)** |
| .NET | evaluator (stateful) | 196 (54) | 119 (36) | **107 (28)** |
| .NET | evaluator (compile-cache) | 85 (13) | 44 (12) | **62 (15)** |
| .NET | Flagd.Core | 83 (9) | 66 (9) | **85 (9)** |
| JS | evaluator (stateful) | 119 | 81 (5) | **48 (6)** |
| JS | @openfeature/flagd-core | 51 (12) | 53 (12) | **50 (12)** |
| Python | evaluator (native PyO3) | 62 | 37 | **23** |
| Python | evaluator (WASM) | 123 | 88 | **57** |
| Python | flagd-core | 39 | 38 | **38** |

The stateful evaluator needs a copy of the flag state in each pooled instance, so its memory is the main cost against the native baselines; compile-cache mode keeps pool instances at 20 pages (a fresh instance) and compiles lazily. After #311, #317 and #319 the stateful RSS dropped by 28 % (Java) to 63 % (Python native) since `d398ed5`.

Worst case (every targeting flag compiled on every pool instance, compile-cache mode; median of 3): Java 232 MB, .NET 87 MB.

## WASM instance footprint

Go `TestFootprint` on `0fac558` (release module, pages of 64 KiB, 10,000 flags):

| Mode | Config | Load | Reload 1 | Reload 5 | RSS per instance | Validator image |
|---|---|---:|---:|---:|---:|---:|
| stateful | mixed (rules repeat) | 132 | 132 | 132 | 8.8 MiB | 51 |
| stateful | distinct rules | 298 | 298 | 298 | 19.2 MiB | 51 |
| compile-cache | mixed | 339 | 339 | 339 | 2.1 MiB | 51 |
| compile-cache | distinct | 487 | 487 | 487 | 2.1 MiB | 51 |

A fresh instance is 20 pages. The loader's memory is held once per update and not by the pool in compile-cache mode.

<details><summary>Raw <code>TestFootprint</code> output on <code>0fac558</code></summary>

`FLAGD_FOOTPRINT=1 go test -run TestFootprint -count=1 -v .` in `go/`, copied verbatim (the stateful and compile-cache table is `TestFootprint`, the reload table is `TestFootprintReloads`; "mixed" and "distinct" are the configurations described in #311):

```
mode           flags  base  load  pool  warm  rss_MiB
stateful         100    20    51    51    51     3.77
stateful        1000    20    51    51    51     3.76
stateful       10000    20   132   132   132     8.84
compile-cache    100    20    51    20    22     2.06
compile-cache   1000    20    71    20    38     2.17
compile-cache  10000    20   339    20   194     2.13

| mode | config | load | reload 1 | reload 2 | reload 5 | rss_MiB | validator |
|---|---|---:|---:|---:|---:|---:|---:|
| stateful | mixed | 132 | 132 | 132 | 132 | 8.77 | 51 |
| stateful | distinct | 298 | 298 | 298 | 298 | 19.19 | 51 |
| compile-cache | mixed | 339 | 339 | 339 | 339 | 2.12 | 51 |
| compile-cache | distinct | 487 | 487 | 487 | 487 | 2.14 | 51 |
```

</details>

## What changed over time

These numbers come from the descriptions of the pull requests, measured with the Go harness on the commit each PR was based on. They are history, not part of the `0fac558` run.

| Step | Config | First load (pages) | After reloads (pages) |
|---|---|---|---|
| before (#296 merged) | mixed (rules repeat) | 472 |  |
| before (#296 merged) | distinct rules | 475 | 767 |
| #311 load peak + shared rules | mixed (rules repeat) | 258 | 378 |
| #311 load peak + shared rules | distinct rules | 405 | 664 |
| #317 lean state + fresh loader | mixed (rules repeat) | 140 | 140 |
| #317 lean state + fresh loader | distinct rules | 306 | 306 |
| #319 512 KiB stack | mixed (rules repeat) | 132 | 132 |
| #319 512 KiB stack | distinct rules | 298 | 298 |

- **#296** (memory footprint, fresh instance 44 → 28 pages at the time; 20 pages since #319): stateful 10k flags, first load, 762 → 472 pages as measured in #296 (the 767 after reloads for distinct rules in the table above is #311's description, a different measurement); evaluation speed unchanged within noise.
- **#311** (load peak, shared compiled rules): 472 → 258 pages (mixed), 475 → 405 (distinct).
- **#317** (`load_flags`, fresh loader per update, validator image): 258 → 140 (mixed), 405 → 306 (distinct); reloads no longer ratchet (reload 1: 365 / 665 → 140 / 306 pages, reload 5: 378 / 667 → 140 / 306, mixed / distinct, from #317's description; #311's own description gives 664 for distinct before its rebase). Go update benchmarks (S1–S5) from that PR, in ms per update:

| Benchmark | Scenario | #311 (ms) | #317 (ms) |
|---|---|---|---|
| S1 | update 5 flags | 9.82 | 1.08 |
| S2 | update 50 flags | 10.59 | 1.54 |
| S3 | update 200 flags | 11.75 | 3.03 |
| S4 | update no change | 10.88 | 2.08 |
| S5 | update 1 changed | 10.76 | 2.03 |

- **#319** (512 KiB shadow stack, `MAX_RULE_DEPTH` 40 → 20): 140 → 132 and 306 → 298 pages.
- **Since `d398ed5`** (2026-12-10), the same harness shows: memory after loading 10k flags dropped in every language (table above); single-thread latency is within about ±15 % except Go and .NET U1 (#204) and every Python row (flagd-core +18–21 %, native +12–26 %, WASM +35–43 %, see the Python section); L1 is faster for the stateful evaluator and slower for Java's compile-cache mode than at `d398ed5`.

### Java with Endive 999-SNAPSHOT (side note)

Measured on #317's head (2026-12-13, JDK 21), **not re-measured on `0fac558`**: a local Endive build from the `redline-shared-code` branch (`6f4f5e0c`) that shares one native-code mapping between instances.

| Metric | Unit | Endive 1.3.0 | Endive 999-SNAPSHOT |
|---|---|---|---|
| memory stateful (RSS) | MB | 244 | 231 |
| memory compile-cache (RSS) | MB | 217 | 181 |
| memory compile-cache worst case (RSS) | MB | 241 | 220 |
| update time stateful (L1) | ms | 60.0 | 37.3 |
| update time compile-cache (L1) | ms | 73.5 | 41.0 |

## Method and conditions

- **Commit and build:** main at `0fac558`. The WASM was built with `scripts/build-wasm.sh` and is byte-identical to the committed `flagd_evaluator.wasm` and `go/flagd_evaluator.wasm` (sha256 `51a4f203…`). The Java jar was built once and run with `SKIP_BUILD=1`.
- **Hardware:** Intel Core Ultra X9 388H laptop, 16 cores, 62 GiB RAM, Arch Linux (Omarchy), kernel 7.3.6, AC power, power profile `performance`. The package reaches 100 °C within about 20 s under load in every round; that is the machine's steady state.
- **Runtimes:** Go 1.27.4 (wazero 1.12.0, flagd/core v0.19.3), Temurin 21.0.13.1 (Endive 1.3.0, flagd-core 3.0.0), Node 26.14.0 (@openfeature/flagd-core 5.0.0), .NET 8.0.34 (SDK 8.0.428, Flagd.Core 2.0.3), Python 3.14.10 (wasmtime-py 51.0.0, flagd-core 2.0.0), rustc 1.100.1.
- **Rounds:** Go 2, Java 2, Python 2, JS 1, .NET 1, Rust 1; each value is the mean of the per-round harness means. Java and Python ran a second round because their first round was more than 15 % off the earlier numbers; Java's trigger was U2 +14 % and U5 +18 % against `d398ed5` and U7 0.57 → 1.04 M/s (the pool maximum, #206); its second round agreed within about 11 % (see the spread table). M1 is the median of 3 fresh processes; allocation and Gen counts are deterministic and come from the same rounds (the .NET table, B/op and Gen counts, is from one extra BenchmarkDotNet run). JDK 25 and the Endive snapshot were not run.
- **Gate:** one language at a time; each round started after cool-down (package below 60 °C or 3 minutes) with the 1-minute load below 3 on 16 cores (the earlier runs used below 1) and no other build or benchmark running, in its own systemd scope. The CPU used outside the benchmark averaged 0.55–0.8 cores; thermals were logged for every round.
- **Harness settings:** Go `-benchtime 2s -count 5`, M1 in 3 fresh processes; JMH 3×2 s warmup, 5×3 s measurement, 1 fork; BenchmarkDotNet default job; JS `--time 2000`; Python pytest-benchmark; Rust Criterion with a 10 s measurement.
- **Spread** across rounds, (max − min) / mean:

| | U2 | U3 | U4 | U5 | U6 | U7 | U2 per round (ns) |
|---|---:|---:|---:|---:|---:|---:|---|
| go evaluator | 1.5 % | 2.5 % | 0.3 % | 0.3 % | 2.1 % | 7.9 % | 635 / 645 |
| go evaluator-cache | 1.8 % | 1.7 % | 1.0 % | 0.4 % | 11.4 % | 0.5 % | 677 / 689 |
| java21 evaluator | 2.8 % | 11.0 % | 1.2 % | 8.8 % | 6.6 % | 5.3 % | 789 / 767 |
| java21 evaluator-cache | 7.0 % | 8.4 % | 2.1 % | 0.4 % | 0.0 % | 2.1 % | 737 / 791 |
| js evaluator | – | – | – | – | – | – | 365 |
| dotnet evaluator | – | – | – | – | – | – | 475 |
| dotnet evaluator-cache | – | – | – | – | – | – | 488 |
| python evaluator | 5.4 % | 19.9 % | 14.9 % | 2.7 % | 6.5 % | 7.3 % | 726 / 688 |

- **Deterministic vs timing:** M1, B/op and GC counts are deterministic and vary by a few percent; Java and .NET RSS vary by 20–60 MB between processes (the JVM and the CLR size their own heaps). U1–U7 and L1 are timings: a single round can be off by 10 % or more, as the spread table shows.

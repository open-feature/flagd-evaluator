# Performance

How the flagd-evaluator wrappers compare with the native JSON Logic implementation each flagd provider uses today: `flagd/core` (Go), `flagd-core` (Java, Python), `Flagd.Core` (.NET) and `@openfeature/flagd-core` (JS). The Go and Java numbers come from **one sweep on main at `946eed0`** (2026-12-16, 2 rounds per measurement), after the 2026-12-16 Java batch; italic rows are the previous full run on `c4944dd` (2026-12-15). Only Java and Go changed between the two commits, so **JS, .NET, Python and Rust were not re-measured**: their sections are the `c4944dd` sweep, marked *from `c4944dd`, unchanged code*, with `0fac558` in italics as before. The method, scenarios and how to run them are in [BENCHMARKS.md](BENCHMARKS.md) and [benchmarks/shared/SPEC.md](benchmarks/shared/SPEC.md).

`evaluator` is stateful mode, `evaluator-cache` is compile-cache mode (the default in Go, Java and .NET). Java ships two artifacts with the same API since #389: **`flagd-evaluator-java-redline`** (Endive's Redline native code) and **`flagd-evaluator-java-bytecode`** (JVM bytecode only); every Java table has a row for each. U1–U5 are single-thread latency per evaluation, U6/U7 aggregate throughput with 4 and 16 threads, M1 the resident memory (RSS) after loading 10,000 flags with the managed or live heap in brackets, L1 the time to re-sync 1,000 flags into an instance that already holds them. Memory is in MB (10^6 bytes) unless a table says MiB.

> **L1 is not like for like with runs before `c4944dd`.** Two changes in the 2026-12-15 batch made L1 cheaper without making a first load cheaper:
> 1. **Validation left the timed path.** Go and Java run L1 in Permissive mode. At `0fac558` Permissive validated inside the load; since #349 it validates in the background after `UpdateState` returns, so their L1 no longer includes schema validation. .NET, JS and Python run L1 in Strict mode, which since #363 validates only what the load loaded.
> 2. **L1 reloads the identical configuration.** The incremental paths (#328, #330/#332, #333/#334, #331/#354) find no changed flag and skip almost all the work, so L1 now measures change detection more than loading.
>
> Between `c4944dd` and `946eed0` L1 is like for like (same paths in Go and the Redline artifact). For the load cost itself, use the [validation-mode tables](#updates-and-loads-by-validation-mode): Strict against Off, a whole first load against an incremental update. The Rust L1 (a whole Strict load into a fresh evaluator) is like for like with every run.

## Summary

| Language | Evaluator vs native | Latency (U2, U3) | Throughput (U6, U7) | Allocation per U2 | Memory (M1) | Why |
|---|---|---|---|---|---|---|
| **Go** | wasm (wazero), stateful / cache vs flagd/core | 679 / 688 ns vs 11.1 / 61.1 µs: **16× / 89× faster** | 4.99 / 8.28 M/s vs 0.28 / 0.088 M/s: **18× / 95×** | 160 B vs 7.6 kB | 64 / 40 MB vs 58 MB | The host answers static flags itself and sends only the context keys a rule needs; the core evaluates a compiled rule. flagd/core re-parses and boxes per call. Compile-cache mode is well below flagd/core's memory. |
| **Java, redline** (JDK 21, Endive 1.3.0, jffi) | wasm (Redline native code), stateful / cache vs flagd-core | 696 / 698 ns vs 328 ns / 2.82 µs: **2.1× slower on U2, 4.0× faster on U3** | 3.63 / 6.81 M/s vs 6.36 / 2.24 M/s: **1.8× slower on U6, 3.0× faster on U7** | 304 B vs 2.1 kB | 211 / 174 MB vs 140 MB | flagd-core's small-context U2 is a few allocations on a JIT-compiled tree; the WASM call has a fixed cost, about 10 % lower since #387 (within the 2-round spread). The lock-free pool (#323) makes the evaluator win on large contexts under concurrency. |
| **Java, bytecode** (JDK 21, Endive 1.3.0) | wasm as JVM bytecode, stateful / cache vs flagd-core | 914 / 917 ns vs 328 ns / 2.82 µs: **2.8× slower on U2, 3.1× faster on U3** | 3.59 / 7.01 M/s vs 6.36 / 2.24 M/s: **1.8× slower on U6, 3.1× faster on U7** | 1,456 B vs 2.1 kB | 281 / 314 MB vs 140 MB | No native code: 31 % slower than Redline per call, level with it at 4 and 16 threads. A fresh process loads 2–5× slower than Redline while the JIT compiles the module ([validation modes](#updates-and-loads-by-validation-mode)); M1's RSS includes 124–177 MiB of JIT compiler memory that is gone a minute later ([soak](#java-soak-10-minutes)). |
| **.NET** (Wasmtime), *from `c4944dd`, unchanged code* | stateful / cache vs Flagd.Core | 459 / 457 ns vs 5.8 / 58.5 µs: **13× / 128×** | 4.2 / 3.5 M/s vs 0.43 / 0.071 M/s: **10× / 50×** | 80 B vs 10.8 kB | 108 / 95 MB vs 79 MB | Flagd.Core is far slower per evaluation and allocates 135× more; loading costs it 1.3 GB of allocation per 1,000 flags. |
| **JS** (Node 26), *from `c4944dd`, unchanged code* | one WASM instance vs @openfeature/flagd-core | 372 / 368 ns vs 154 ns / 12.0 µs: **2.4× slower on U2, 33× faster on U3** | n/a (no shared-memory threads) | 215 B vs 487 B | 30 MB vs 50 MB | Small contexts are cheap for the JS tree walker; the cost of crossing into WASM shows up. U5 is a tie (416 vs 405 ns). |
| **Python, native** (PyO3), *from `c4944dd`, unchanged code* | native binding vs flagd-core | 610 / 598 ns vs 4.0 / 4.3 µs: **6.6× / 7.2×** | 1.27 / 1.23 M/s vs 0.167 / 0.159 M/s: **7.6× / 7.7×** | 245 B vs 832 B | 21 MB vs 38 MB | No WASM boundary and the core's compiled rules. |
| **Python, WASM** (wasmtime-py), *from `c4944dd`, unchanged code* | WASM vs flagd-core | 29.5 / 29.5 µs vs 4.0 / 4.3 µs: **7× slower** | 0.020 / 0.0088 M/s vs 0.167 / 0.159 M/s | 5.3 kB vs 832 B | 50 MB vs 38 MB | wasmtime-py pays a Python-level call and `dict`/JSON conversion per evaluation. This is why Python uses the native bindings. |
| **Rust** (reference), *from `c4944dd`, unchanged code* | native core | 175 ns / 214 ns | 17.6 / 36.7 M/s | – | 11.5 MB heap | The cost of the core itself, without any host. |

Where the evaluator wins: every language with a heavy native baseline (Go, .NET, Python native), the large-context and fractional rules in Java (both artifacts) and JS, and Java's 16-thread large-context throughput (U7). Where native wins: Java and JS on small contexts (U2), Java at 4 threads on small contexts (U6), and JS sem_ver (a near tie). The evaluator is the same code, test suite and behavior in all languages; the per-language numbers decide the integration (see [README.md](README.md)).

## What changed since `c4944dd`

Merged between the two runs: #380 (Go, #376), #382 (Go benchmark harness, #375), #383 (Java, #378), #387 (Java, #386), #389 (Java split, #388). The Rust core, both WASM modules (byte-identical, same sha256) and the JS, .NET and Python wrappers are unchanged. What moved:

- **Java Redline per-call cost (#386/#387):** U2 778 → 696 ns, U3 779 → 698 ns, U4 693 → 649 ns, U5 871 → 801 ns in stateful mode; compile-cache U2 758 → 727 ns. That is about 10 %, at the limit of the 2-round spread (U2's rounds were 735 and 658 ns, 11 % apart, U3 12 %, U5 14 %), but both U2 rounds are below `c4944dd`'s 773–783 ns. Allocation per evaluation 352 → 304 B (deterministic). The compile-cache miss is 1053 ns (hit 880 ns), mean of two rounds 10 % apart (1003 / 1103 ns); `c4944dd` measured 1241 / 1011 ns with rounds of 1102–1269 ns, so a lower miss cost is likely but not established. Stateful U6/U7 are unchanged (3.63 / 6.81 M/s); compile-cache U7 is 6.90 → 6.00 M/s with its two rounds 8.5 % apart, not isolated.
- **Java bytecode artifact (#388/#389), new:** same API, no native code. Per call it is 31 % slower than Redline (U2 914 vs 696 ns) and allocates 1,456 B against 304 B; at 16 threads it is level (U7 7.01 vs 6.81 M/s). Warm re-syncs are faster than Redline's (JMH L1 10.6 vs 29.4 ms stateful, 5.1 vs 9.9 ms cache), but a fresh process loads 2–5× slower (Strict first load 169 vs 68 ms on 100 flags, 565 vs 117 ms on 1,000 flags, 4.2 vs 1.1 s on the large configuration) while the JIT compiles the generated code. M1 RSS is 281 / 314 MB against 211 / 174 MB with a smaller heap (39 / 20 MB against 69 / 63 MB); NMT puts 124–177 MiB of it in the JIT compiler at that moment. Over 10 minutes under load, bytecode holds 632 MiB RSS against Redline's 901 MiB (fixed 512 MB heap; [soak](#java-soak-10-minutes)).
- **Java Permissive (#378/#383):** a validation is queued only after a successful update. No measurable change in the validation-mode tables (Redline small Permissive update 10.9 → 10.5 ms).
- **Go Permissive memory (#376/#380):** the large configuration's Permissive peak RSS fell from 538 to 462 MiB (rounds 422 and 502; Strict 324, Off 304 MiB): the background validation's garbage is returned to the OS.
- **Go harness (#375/#382):** the eval scenarios wait for the load's background validation before timing. Allocation per evaluation is 160 B again (166 B at `c4944dd`, which counted that validation's garbage). U1–U5 are within 0–3 % of `c4944dd`. U7 is 8–10 % lower (stateful 9.23 → 8.28 M/s, cache 7.45 → 6.84 M/s); `c4944dd`'s Go stateful U7 rounds were 21.6 % apart and these 0.9 % (cache 1.4 %), so this is within the earlier spread and was not isolated. #375's remaining single-thread gap to `0fac558` is GC pacing from the smaller live heap, accepted there.
- **Java flagd-core M1 153 → 140 MB** with the same 12 MB heap: RSS noise between JVMs.

## Between `0fac558` and `c4944dd` (history)

Merged between the two runs: #323, #325, #328, #332, #333, #334, #337, #339, #346, #347, #349, #350, #351, #354, #355, #356, #358, #359, #361, #363, #364, #366, #367, #369, #370, #372, #373. What moved, and the PR that moved it:

- **Java concurrency (#321/#323, lock-free pool fast path with per-thread affinity):** U6 1.62 → 3.56 M/s (stateful) and 1.58 → 3.32 M/s (cache); U7 1.04 → 6.83 M/s and 0.99 → 6.90 M/s. Java now beats flagd-core on U7 (6.9 vs 2.2 M/s). Single-thread latency is unchanged within noise.
- **Load and update cost:** schema validation of large rules is a fraction of what it was (#342/#350), Permissive validates in the background and Off skips it (#341/#349), validation moved into its own module (#348/#361) and Strict validates only what the load loaded (#362/#363). Prepare payloads carry the parsed rule text (#365/#366) and each required-key list once (#369). Updates are incremental in every mode and wrapper (#274/#328, #329/#333/#334, #330/#332, #331/#354). L1 fell in every language (Go 44 → 11 ms stateful, 46 → 5.4 ms cache; .NET 24 → 6.9 / 3.3 ms; JS 18.5 → 5.6 ms; Python native 12.5 → 1.3 ms), but see the note at the top: most of that is the two changes there, not a cheaper first load. Rust's whole Strict load, which is like for like, fell from 13.2 to 5.0 ms.
- **Memory after loading 10,000 flags:** Go stateful 78 → 65 MB and compile-cache 50 → 40 MB (#325, #344/#346, #326/#367), Java 250 → 214 MB and 212 → 168 MB, JS 48 → 30 MB, Python native 23 → 21 MB and WASM 57 → 50 MB. A fresh instance is 11 pages instead of 20, because the schema validator is no longer in the evaluator module (#361); see the [footprint](#wasm-instance-footprint) section.
- **Go evaluators sharing a process (#326/#367):** one runtime and decoded module per process. 6.5 MiB live heap per further evaluator (was 12.1 MiB in #367's before/after check); see [Go evaluator footprint](#go-evaluator-footprint).
- **Go large loads (#345/#355, #360/#373):** the loader reserves its memory and returns a large load's garbage. #336's configuration now loads with a 300 MiB peak in compile-cache mode; see [large rules](#very-large-rules-336).
- **Python native latency:** U2–U5 are 9–16 % faster (U2 707 → 610 ns) while flagd-core moved by 1–4 %. The native context view in the core (#337) is the likely cause; it was not isolated.
- **Go single-thread latency got slower: U2–U5 +5–9 %** in both modes (stateful U2 640 → 683 ns, U3 635 → 695 ns; flagd/core 2–3 % faster in the same rounds, spread across rounds 1–3 %). The allocation per call is 166 B (was 160 B). This was not isolated to one PR; candidates are the host-side changes of #347, #364 and #366/#369. Tracked in [#375](https://github.com/open-feature/flagd-evaluator/issues/375). U6/U7 throughput is unchanged or better (stateful U7 8.45 → 9.23 M/s).
- **.NET compile-cache M1 RSS 62 → 95 MB** with the managed heap at 14.6 → 16.0 MB. The three processes ranged 83–106 MB (0fac558: 58–69 MB), and Flagd.Core itself ranged 58–86 MB in this sweep; the CLR's resident memory varies by 20–60 MB between processes. Not isolated; the heap shows no regression.
- **Rust:** the harness changed in #337 (the context is borrowed instead of cloned per call), so U1–U7 are not comparable with `0fac558`.

## Go (wazero)

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | 57 ns | 679 ns | 688 ns | 732 ns | 791 ns | 4.99 M/s | 8.28 M/s | 64 MB (47) | 11.3 ms¹ |
| *evaluator (stateful), c4944dd* | *58 ns* | *683 ns* | *695 ns* | *743 ns* | *795 ns* | *5.09 M/s* | *9.23 M/s* | *65 MB (47)* | *11.3 ms* |
| evaluator (compile-cache) | 57 ns | 729 ns | 710 ns | 786 ns | 843 ns | 4.46 M/s | 6.84 M/s | 40 MB (19) | 5.5 ms¹ |
| *evaluator (compile-cache), c4944dd* | *58 ns* | *733 ns* | *731 ns* | *789 ns* | *859 ns* | *4.73 M/s* | *7.45 M/s* | *40 MB (19)* | *5.4 ms* |
| flagd/core | 603 ns | 11.1 µs | 61.1 µs | 11.8 µs | 10.6 µs | 0.28 M/s | 0.0876 M/s | 58 MB (43) | 62.6 ms |
| *flagd/core, c4944dd* | *603 ns* | *11.2 µs* | *61.2 µs* | *12.0 µs* | *10.5 µs* | *0.276 M/s* | *0.0864 M/s* | *60 MB (43)* | *62.2 ms* |

¹ Permissive re-sync of an identical configuration: no validation in the timed path (#349) and the incremental path skips unchanged flags. Not comparable with runs before `c4944dd`; see the note at the top.

Allocation per evaluation (`go test -benchmem`, 3 counts, medians):

| Scenario | Approach | B/op | allocs/op |
|---|---|---:|---:|
| U1 | evaluator | 160 | 2 |
| U1 | evaluator-cache | 160 | 2 |
| U1 | flagd-core | 808 | 22 |
| U2 | evaluator | 160 | 2 |
| U2 | evaluator-cache | 160 | 2 |
| U2 | flagd-core | 7,628 | 170 |
| U3 | evaluator | 160 | 2 |
| U3 | evaluator-cache | 160 | 2 |
| U3 | flagd-core | 32,229 | 736 |
| U4 | evaluator | 176 | 3 |
| U4 | evaluator-cache | 176 | 3 |
| U4 | flagd-core | 7,142 | 174 |
| U5 | evaluator | 160 | 2 |
| U5 | evaluator-cache | 160 | 2 |
| U5 | flagd-core | 7,435 | 148 |
| U6 | evaluator | 161 | 2 |
| U6 | evaluator-cache | 164 | 2 |
| U6 | flagd-core | 7,642 | 170 |
| U7 | evaluator | 161 | 2 |
| U7 | evaluator-cache | 161 | 2 |
| U7 | flagd-core | 32,319 | 736 |
| L1 | evaluator | 10,076,384 | 2,407 |
| L1 | evaluator-cache | 3,387,204 | 836 |
| L1 | flagd-core | 79,297,958 | 1,195,026 |

U2–U5 are 160–176 B in both modes (166–183 B at `c4944dd`, which counted the background validation's garbage; #382). L1 allocation was 20.6 MB (stateful) and 11.9 MB (cache) per re-sync at `0fac558`; the note at the top applies.

## Java (JDK 21, Endive 1.3.0)

Two artifacts since #389, same package and API: `flagd-evaluator-java-redline` (Redline native code via jffi) and `flagd-evaluator-java-bytecode` (Endive's generated JVM bytecode, methods split for the JIT, linear memory in a `byte[]`). `benchmarks/run-java.sh` runs both in their own JVMs (each run checks it got the expected backend); flagd-core runs once. The italic Redline rows are `c4944dd`'s single artifact, which was Redline.

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator-redline (stateful) | 8 ns | 696 ns | 698 ns | 649 ns | 801 ns | 3.63 M/s | 6.81 M/s | 211 MB (69) | 29.4 ms¹ |
| *evaluator-redline (stateful), c4944dd* | *8 ns* | *778 ns* | *779 ns* | *693 ns* | *871 ns* | *3.56 M/s* | *6.83 M/s* | *214 MB (69)* | *29.8 ms* |
| evaluator-redline (compile-cache) | 6 ns | 727 ns | 755 ns | 731 ns | 883 ns | 3.40 M/s | 6.00 M/s | 174 MB (63) | 9.9 ms¹ |
| *evaluator-redline (compile-cache), c4944dd* | *6 ns* | *758 ns* | *781 ns* | *758 ns* | *926 ns* | *3.32 M/s* | *6.90 M/s* | *168 MB (63)* | *10.0 ms* |
| evaluator-bytecode (stateful) | 8 ns | 914 ns | 917 ns | 918 ns | 1.07 µs | 3.59 M/s | 7.01 M/s | 281 MB (39) | 10.6 ms¹ |
| evaluator-bytecode (compile-cache) | 6 ns | 980 ns | 976 ns | 973 ns | 1.16 µs | 3.15 M/s | 6.68 M/s | 314 MB (20) | 5.1 ms¹ |
| flagd-core | 20 ns | 328 ns | 2.82 µs | 696 ns | 969 ns | 6.36 M/s | 2.24 M/s | 140 MB (12) | 12.5 ms |
| *flagd-core, c4944dd* | *20 ns* | *336 ns* | *2.78 µs* | *714 ns* | *968 ns* | *5.95 M/s* | *2.19 M/s* | *153 MB (12)* | *12.6 ms* |

¹ Permissive re-sync of an identical configuration; see the note at the top.

Allocation per operation (JMH `-prof gc`, `gc.alloc.rate.norm`, mean of 2 rounds; L1 is per re-sync):

| Scenario | evaluator-redline | evaluator-redline-cache | evaluator-bytecode | evaluator-bytecode-cache | flagd-core |
|---|---:|---:|---:|---:|---:|
| U1 | 40 B | 40 B | 40 B | 40 B | 104 B |
| U2 | 304 B | 304 B | 1,456 B | 1,456 B | 2,120 B |
| U3 | 304 B | 304 B | 1,456 B | 1,456 B | 13.4 kB |
| U4 | 272 B | 272 B | 600 B | 600 B | 3,564 B |
| U5 | 288 B | 288 B | 648 B | 648 B | 5,080 B |
| U6 | 304 B | 304 B | 1,456 B | 1,456 B | 2,138 B |
| U7 | 304 B | 304 B | 1,456 B | 1,456 B | 13.5 kB |
| L1 | 3.5 MB | 635.9 kB | 6.7 MB | 1.6 MB | 55.0 MB |

| Scenario | impl | alloc MB/s | GC count | GC time |
|---|---|---:|---:|---:|
| U6 | evaluator-redline | 1056 | 27 | 20 ms |
| U6 | evaluator-redline-cache | 987 | 23 | 18 ms |
| U6 | evaluator-bytecode | 4984 | 139 | 64 ms |
| U6 | evaluator-bytecode-cache | 4370 | 150 | 66 ms |
| U6 | flagd-core | 12967 | 266 | 124 ms |
| U7 | evaluator-redline | 1985 | 85 | 58 ms |
| U7 | evaluator-redline-cache | 1742 | 74 | 46 ms |
| U7 | evaluator-bytecode | 9777 | 158 | 98 ms |
| U7 | evaluator-bytecode-cache | 9309 | 166 | 105 ms |
| U7 | flagd-core | 28983 | 298 | 250 ms |

U6/U7 GC count and time are over the whole measurement (3 warmup × 2 s excluded; 5 × 3 s measured). Redline's U2 allocation fell from 352 to 304 B (#387). The bytecode artifact allocates 1,456 B per targeting evaluation, 4.8× Redline but below flagd-core's 2.1–13.5 kB, and runs 2–6× more GC cycles than Redline at U6/U7 (5–6× at U6, about 2× at U7).

Compile-cache miss (`CompileCacheMiss`, a targeting flag's first evaluation on an instance, best of 15 rounds within a run, mean of the 2 runs): Redline 1053 ns (hit 880 ns; the runs were 1003 and 1103 ns), bytecode 1468 ns (hit 1289 ns). `c4944dd` measured 1241 / 1011 ns for its single (Redline) artifact, with runs of 1102–1269 ns, so the difference is within run-to-run noise.

Java uses a pool of up to the CPU count; a thread takes an idle instance without a lock and keeps an affinity to it (#323). JDK 25 was **not measured** in this run.

## .NET (Wasmtime)

**From `c4944dd`, unchanged code:** nothing in this wrapper, its runtime or the core WASM module changed between `c4944dd` and `946eed0` (`git diff c4944dd 946eed0`), so it was not re-measured; the numbers below are the `c4944dd` sweep's, with `0fac558` in italics.

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | **23 ns** | **459 ns** | **457 ns** | **419 ns** | **508 ns** | **4.17 M/s** | **3.53 M/s** | 108 MB (26) | 6.9 ms¹ |
| *evaluator (stateful), 0fac558* | *25 ns* | *475 ns* | *474 ns* | *435 ns* | *522 ns* | *4.01 M/s* | *3.46 M/s* | *107 MB (28)* | *24.3 ms* |
| evaluator (compile-cache) | 23 ns | 459 ns | 463 ns | 434 ns | 544 ns | 3.86 M/s | 3.5 M/s | 95 MB (16) | **3.3 ms¹** |
| *evaluator (compile-cache), 0fac558* | *23 ns* | *488 ns* | *480 ns* | *447 ns* | *523 ns* | *3.78 M/s* | *3.5 M/s* | *62 MB (15)* | *24.4 ms* |
| Flagd.Core | 45 ns | 5.76 µs | 58.5 µs | 6.67 µs | 5.47 µs | 0.431 M/s | 0.0712 M/s | 79 MB (9) | 377.1 ms |

¹ Strict re-sync of an identical configuration: since #363 Strict validates only what the load loaded, and the incremental path loads almost nothing. See the note at the top.

Allocation (BenchmarkDotNet `MemoryDiagnoser`, one extra BenchmarkDotNet run):

| Scenario | Approach | B/op | Gen0 / Gen1 / Gen2 per 1000 ops |
|---|---|---:|---|
| U1 | evaluator | 80 | 0.00849 / 0 / 0 |
| U1 | evaluator-cache | 80 | 0.00849 / 0 / 0 |
| U1 | flagd-core | 168 | 0.0178 / 0 / 0 |
| U2 | evaluator | 80 | 0.00811 / 0 / 0 |
| U2 | evaluator-cache | 80 | 0.00811 / 0 / 0 |
| U2 | flagd-core | 10,804 | 1.14 / 0.00763 / 0 |
| U3 | evaluator | 80 | 0.00811 / 0 / 0 |
| U3 | evaluator-cache | 80 | 0.00811 / 0 / 0 |
| U3 | flagd-core | 55,762 | 5.92 / 0.366 / 0 |
| U4 | evaluator | 80 | 0.00811 / 0 / 0 |
| U4 | evaluator-cache | 80 | 0.00811 / 0 / 0 |
| U4 | flagd-core | 13,645 | 1.45 / 0.0153 / 0 |
| U5 | evaluator | 80 | 0.00763 / 0 / 0 |
| U5 | evaluator-cache | 80 | 0.00763 / 0 / 0 |
| U5 | flagd-core | 9,524 | 1.01 / 0.0153 / 0 |
| U6 | evaluator | 80 | 0.0083 / 0 / 0 |
| U6 | evaluator-cache | 80 | 0.0083 / 0 / 0 |
| U6 | flagd-core | 10,740 | 1.15 / 0.0664 / 0 |
| U7 | evaluator | 80 | 0.0083 / 0 / 0 |
| U7 | evaluator-cache | 80 | 0.0083 / 0 / 0 |
| U7 | flagd-core | 56,733 | 6.31 / 1.88 / 0 |
| L1 | evaluator | 1,868,671 | 234 / 227 / 219 |
| L1 | evaluator-cache | 216,066 | 11.7 / 7.81 / 7.81 |
| L1 | flagd-core | 1,281,835,912 | 136,000 / 1,000 / 0 |

L1 allocation was 5.3 MB (stateful) and 2.6 MB (cache) per re-sync at `0fac558`; the note at the top applies.

## JS (Node 26)

**From `c4944dd`, unchanged code:** nothing in this wrapper, its runtime or the core WASM module changed between `c4944dd` and `946eed0` (`git diff c4944dd 946eed0`), so it was not re-measured; the numbers below are the `c4944dd` sweep's, with `0fac558` in italics.

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (stateful) | **7 ns** | 372 ns | **368 ns** | **362 ns** | 416 ns | n/a | n/a | **30 MB (5)** | **5.6 ms¹** |
| *evaluator (stateful), 0fac558* | *7 ns* | *365 ns* | *367 ns* | *369 ns* | *422 ns* | *n/a* | *n/a* | *48 MB (6)* | *18.5 ms* |
| @openfeature/flagd-core | 31 ns | **154 ns** | 12.0 µs | 589 ns | **405 ns** | n/a | n/a | 50 MB (12) | 31.3 ms |

¹ Strict re-sync of an identical configuration; see the note at the top.

The JS evaluator is one WASM instance (no pool). The M1 heap is V8 `heapUsed`; the WASM memory shows in the RSS.

## Python

**From `c4944dd`, unchanged code:** nothing in this wrapper, its runtime or the core WASM module changed between `c4944dd` and `946eed0` (`git diff c4944dd 946eed0`), so it was not re-measured; the numbers below are the `c4944dd` sweep's, with `0fac558` in italics.

| Approach | U1 | U2 | U3 | U4 | U5 | U6 | U7 | M1 | L1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| evaluator (native PyO3) | **235 ns** | **610 ns** | **598 ns** | **498 ns** | **584 ns** | **1.27 M/s** | **1.23 M/s** | **21 MB** | **1.3 ms¹** |
| *evaluator (native PyO3), 0fac558* | *251 ns* | *707 ns* | *656 ns* | *595 ns* | *654 ns* | *1.23 M/s* | *1.17 M/s* | *23 MB* | *12.5 ms* |
| evaluator (WASM) | 267 ns | 29.5 µs | 29.5 µs | 29.6 µs | 30.3 µs | 0.0202 M/s | 0.00884 M/s | 50 MB | 7.6 ms¹ |
| *evaluator (WASM), 0fac558* | *276 ns* | *30.5 µs* | *31.2 µs* | *29.7 µs* | *30.4 µs* | *0.0219 M/s* | *0.00873 M/s* | *57 MB* | *22.5 ms* |
| flagd-core | 724 ns | 4.0 µs | 4.28 µs | 7.71 µs | 9.02 µs | 0.167 M/s | 0.159 M/s | 38 MB | 2.3 ms |
| *flagd-core, 0fac558* | *743 ns* | *4.09 µs* | *4.41 µs* | *7.9 µs* | *9.29 µs* | *0.165 M/s* | *0.156 M/s* | *38 MB* | *3.1 ms* |

¹ Strict re-sync of an identical configuration; see the note at the top. flagd-core 2.0.0 does not validate against the schema.

Python's native (PyO3) evaluator is the default; the WASM evaluator is an informative extra column. flagd-core moved by 1–4 % on U1–U7 between the runs, so the native evaluator's 9–16 % on U2–U5 is the code, not the machine. The uniform Python slowdown that `0fac558` reported against `d398ed5` did not grow.

## Rust (reference)

**From `c4944dd`, unchanged code:** the core did not change between `c4944dd` and `946eed0`, so it was not re-measured.

| Scenario | Value | 0fac558 |
|---|---:|---:|
| U1 | 44 ns | 80 ns |
| U2 / U3 / U4 / U5 | 175 ns / 214 ns / 179 ns / 188 ns | 397 ns / 6.15 µs / 443 ns / 469 ns |
| U6 / U7 | 17.6 M/s / 36.7 M/s | 8.97 M/s / 1.13 M/s |
| L1 (whole Strict load, fresh evaluator) | 5.0 ms | 13.2 ms |
| M1 (live heap) | 11.5 MB | 11.6 MB |

The U columns are not comparable: at `0fac558` every operation cloned the pre-built context (`evaluate_flag(key, ctx.clone())`), and U3's 100-attribute clone dominated it. Since #337 the harness borrows the context, as a native host would, and the core views only the keys the rule reads. L1 is unchanged in method (a fresh evaluator, Strict), so 13.2 → 5.0 ms is the batch's validation and load work (#342/#350, #365/#366).

## Memory after loading 10,000 flags

RSS delta in MB with the heap delta in brackets; Go and Java: **median of 2 fresh processes** per row (3 before `946eed0`). Before `946eed0` the Java rows are the single artifact, which was Redline.

| Language | Approach | `d398ed5` | `873c5ba` | `0fac558` | `c4944dd` | **`946eed0`** |
|---|---|---:|---:|---:|---:|---:|
| Go | evaluator (stateful) | 177 (152) | 129 (103) | 78 (52) | 65 (47) | **64 (47)** |
| Go | evaluator (compile-cache) | 97 (71) | 49 (22) | 50 (23) | 40 (19) | **40 (19)** |
| Go | flagd/core | 59 (43) | 59 (43) | 61 (43) | 60 (43) | **58 (43)** |
| Java 21 | evaluator-redline (stateful) | 348 (101) | 268 (83) | 250 (61) | 214 (69) | **211 (69)** |
| Java 21 | evaluator-redline (compile-cache) | 271 (52) | 219 (50) | 212 (53) | 168 (63) | **174 (63)** |
| Java 21 | evaluator-bytecode (stateful) | – | – | – | – | **281 (39)** |
| Java 21 | evaluator-bytecode (compile-cache) | – | – | – | – | **314 (20)** |
| Java 21 | flagd-core | 152 (12) | 165 (12) | 144 (12) | 153 (12) | **140 (12)** |
| .NET | evaluator (stateful) | 196 (54) | 119 (36) | 107 (28) | 108 (26) | 108 (26)³ |
| .NET | evaluator (compile-cache) | 85 (13) | 44 (12) | 62 (15) | 95 (16) | 95 (16)³ |
| .NET | Flagd.Core | 83 (9) | 66 (9) | 85 (9) | 79 (9) | 79 (9)³ |
| JS | evaluator (stateful) | 119 | 81 (5) | 48 (6) | 30 (5) | 30 (5)³ |
| JS | @openfeature/flagd-core | 51 (12) | 53 (12) | 50 (12) | 50 (12) | 50 (12)³ |
| Python | evaluator (native PyO3) | 62 | 37 | 23 | 21 | 21³ |
| Python | evaluator (WASM) | 123 | 88 | 57 | 50 | 50³ |
| Python | flagd-core | 39 | 38 | 38 | 38 | 38³ |

³ From `c4944dd`, unchanged code (not re-measured).

Worst case (every targeting flag compiled on every pool instance, compile-cache mode): Java Redline 196 MB (240 at `c4944dd`; the two processes were 188 and 204 MB), Java bytecode 330 MB, .NET 94 MB (`c4944dd`). The bytecode artifact's RSS is higher with a smaller heap: one NMT run per row, taken at M1's measurement point, shows 124 MiB (stateful) and 177 MiB (cache) committed by the JIT compiler (Redline 29 / 19 MiB, flagd-core 37 MiB) and 23–26 MiB of generated code; the 10-minute [soak](#java-soak-10-minutes) shows that compiler memory released after the first minute. Java and .NET RSS vary by 20–60 MB between processes (the JVM and the CLR size their own heaps).

## Updates and loads by validation mode

The cost of an update in each validation mode, per wrapper, measured with one harness per wrapper against the same generated configurations (the harnesses are not in the repository; the method is in [BENCHMARKS.md](BENCHMARKS.md#updates-by-validation-mode)). Every run is a fresh process with the wrapper's defaults (compile-cache mode in Go, Java and .NET; JS one instance; Python native). **First load** is the first `UpdateState` of a new evaluator (whole load, includes the process's warm-up); **update** is the median of the following updates (30, or 8 for the large configuration); **peak RSS** is the process's high-water mark over the whole run, Strict / Permissive / Off. Go and Java: medians of 2 rounds on `946eed0`, modes alternating, both Java artifacts with the same harness; min–max when the spread is over 10 %, peak RSS included. Rows marked ³ are from `c4944dd` (3 rounds), unchanged code.

Strict validates before it publishes; Permissive publishes and validates afterwards in the background; Off never validates. **The Permissive update time does not include its validation.** In Go, Java, .NET and Python the validation runs on another thread while the next updates run. Go's Permissive peak RSS on the large configuration is 462 MiB against 324 Strict and 304 Off (538 MiB at `c4944dd`): the live heap is the same in every mode, and since #380 the runtime returns the background validation's garbage to the OS after a large validation. What remains above Strict is heap that was free at the time of the peak; this harness reads RSS without calling `debug.FreeOSMemory`. In JS the validation is deferred to the event loop, which this synchronous loop never yields to, so JS Permissive here is effectively Off.

**small**: 100 flags with targeting, every flag changed by each update.

| Wrapper | Strict load | Strict update | Permissive load | Permissive update | Off load | Off update | peak RSS (MiB) S / P / O |
|---|---:|---:|---:|---:|---:|---:|---|
| Go | 26.9 | 6.44 | 4.65 (4.00–5.30) | 4.33 | 4.65 (4.10–5.20) | 4.31 | 121 / 115 / 114 |
| Java 21 redline | 67.7 | 17.3 | 67.7 | 10.5 | 65.3 | 10.2 | 494 / 585 / 466 |
| Java 21 bytecode | 169 | 29.3 (26.4–32.1) | 116 | 24.4 (21.9–26.9) | 124 | 13.5 | 520 / 479 / 335 |
| .NET³ | 50.8 | 5.37 | 39.8 | 4.10 | 36.5 | 3.59 | 289 / 253 / 257 |
| JS³ | 12.6 | 3.96 | 11.3 (9.2–11.3) | 2.04 | 10.3 | 1.95 | 171 / 125 / 122 |
| Python native³ | 5.60 | 1.22 | 0.80 | 0.89 | 0.70 | 0.86 | 17 / 18 / 14 |
| Python WASM³ | 5.60 (5.40–6.40) | 5.02 (4.96–5.47) | 3.70 (3.50–4.50) | 3.85 (3.82–4.68) | 3.30 (3.20–4.90) | 3.01 | 276 / 238 / 231 |

**incr1**: 1,000 flags with targeting; each update changes 10 of them (1 %), so it takes the incremental path.

| Wrapper | Strict load | Strict update | Permissive load | Permissive update | Off load | Off update | peak RSS (MiB) S / P / O |
|---|---:|---:|---:|---:|---:|---:|---|
| Go | 58.2 (52.8–63.6) | 6.88 (5.65–8.12) | 37.8 (35.4–40.3) | 6.50 (5.77–7.24) | 39.7 | 7.08 | 124 / 122 / 120 |
| Java 21 redline | 117 | 18.2 | 115 | 12.4 | 112 | 11.8 | 555 / 609 / 529 |
| Java 21 bytecode | 565 | 24.9 | 405 | 27.8 (25.5–30.2) | 401 | 22.0 | 492 / 508 / 364 |
| .NET³ | 84.7 (75.0–85.6) | 5.17 | 66.0 | 4.58 | 61.8 | 3.81 | 316 / 304 / 277 |
| JS³ | 34.4 | 8.31 | 25.7 | 7.09 | 23.3 | 6.35 | 248 / 191 / 185 |
| Python native³ | 14.3 | 1.78 | 6.80 | 1.84 | 6.60 | 1.81 | 26 / 28 / 24 |
| Python WASM³ | 19.5 | 10.2 | 13.3 (13.0–18.2) | 9.20 (8.88–10.34) | 13.2 (12.6–18.8) | 8.41 | 301 / 250 / 241 |

**large**: #336's generated configuration (64 flags × 4,096-branch rules, 13.5 MiB); each update changes one flag.

| Wrapper | Strict load | Strict update | Permissive load | Permissive update | Off load | Off update | peak RSS (MiB) S / P / O |
|---|---:|---:|---:|---:|---:|---:|---|
| Go | 994 | 210 | 775 | 199 | 793 | 182 | 324 / 462 (422–502) / 304 |
| Java 21 redline | 1145 | 246 | 1004 | 226 | 1008 | 218 | 949 / 819 / 809 (756–861) |
| Java 21 bytecode | 4181 | 481 | 3533 (3316–3751) | 457 (432–481) | 3519 (3308–3730) | 403 | 1105 (1039–1170) / 1226 / 906 |
| .NET³ | 1094 (1092–1216) | 155 | 1109 (987–1135) | 150 | 992 | 143 | 612 / 730 / 557 |
| JS³ | 501 | 242 | 397 | 268 | 366 | 231 | 559 / 482 / 429 |
| Python native³ | 266 | 82.8 | 208 | 81.2 | 201 | 74.8 | 82 / 109 / 80 |
| Python WASM³ | 499 | 293 | 378 | 289 | 379 | 279 | 473 / 476 / 423 |

How to read it: Strict against Off is what validation costs on the serving path. On a whole first load it is, in Go, 22 ms (100 flags), 19 ms (1,000 flags) and 201 ms (large); on an incremental update it is small, because Strict validates only the changed flags (#363). Java Redline's Strict update costs 6–7 ms more than Off on the small and incremental cases (28 ms on large); most of that is the throwaway validator instance per Strict update that #363 accepted.

**Java bytecode in a fresh process:** every run here is a new JVM, so the first load and the first updates run while the JIT is still compiling the generated bytecode. The bytecode artifact's first load is 2–5× Redline's (Strict 169 vs 68 ms, 565 vs 117 ms, 4.2 vs 1.1 s) and its updates 1.3–2× (Off 13.5 vs 10.2 ms small, 22.0 vs 11.8 ms incr1, 403 vs 218 ms large). Once warm it re-syncs faster than Redline: JMH L1 10.6 vs 29.4 ms stateful, 5.1 vs 9.9 ms cache. Its peak RSS is mostly below Redline's on the small and incremental cases and above it on the large configuration.

## Java soak (10 minutes)

One JVM per artifact and one for flagd-core, JDK 21, `-Xms512m -Xmx512m`, Native Memory Tracking on: one stateful evaluator (flagd-core: `FlagdCore`) with the unified flags loaded, then 10 minutes of alternating 10 s windows of U2 (1 thread, small context) and U7 (16 threads, large context) on `targeted-access`; RSS and NMT every 30 s; then 60 s idle and one `jcmd System.trim_native_heap`. No periodic trim. One run each.

Throughput (ns/op per thread, mean of the 10 s windows in each minute; U2 1 thread, U7 16 threads)

| minute | redline U2 | redline U7 | bytecode U2 | bytecode U7 | core U2 | core U7 |
|---|---|---|---|---|---|---|
| 0–1 | 711 | 2341 | 956 | 1791 | 341 | 6017 |
| 1–2 | 821 | 2544 | 1012 | 1952 | 347 | 6681 |
| 2–3 | 813 | 2527 | 1023 | 1948 | 347 | 6599 |
| 3–4 | 858 | 2252 | 1028 | 1957 | 356 | 6617 |
| 4–5 | 814 | 2219 | 1057 | 1989 | 352 | 6648 |
| 5–6 | 812 | 2232 | 1029 | 1959 | 347 | 6713 |
| 6–7 | 858 | 2212 | 1035 | 1954 | 344 | 6669 |
| 7–8 | 820 | 2215 | 1035 | 1981 | 344 | 6640 |
| 8–9 | 817 | 2215 | 1045 | 1964 | 340 | 6678 |
| 9–10 | 834 | 2211 | 1037 | 1968 | 342 | 6621 |

RSS and NMT (MiB) every 60 s; last rows: after 60 s idle, after System.trim_native_heap

| t (s) | redline RSS | redline Arena/Compiler/Code | bytecode RSS | bytecode Arena/Compiler/Code | core RSS | core Arena/Compiler/Code |
|---|---|---|---|---|---|---|
| 0 | 319 | 28/0/14 | 204 | 31/92/18 | 181 | 12/43/15 |
| 60 | 865 | 1/0/14 | 630 | 0/0/24 | 500 | 0/0/15 |
| 120 | 887 | 4/0/14 | 630 | 5/0/24 | 503 | 0/0/15 |
| 180 | 900 | 0/0/14 | 631 | 0/0/24 | 505 | 1/0/15 |
| 240 | 901 | 2/0/15 | 631 | 1/0/24 | 517 | 0/0/15 |
| 300 | 894 | 0/0/15 | 631 | 0/0/24 | 520 | 0/0/15 |
| 360 | 898 | 1/0/15 | 632 | 0/0/24 | 521 | 0/0/15 |
| 420 | 901 | 0/0/15 | 632 | 0/0/24 | 521 | 0/0/15 |
| 480 | 901 | 0/0/15 | 632 | 0/0/24 | 521 | 0/0/16 |
| 540 | 901 | 0/0/15 | 632 | 0/0/24 | 521 | 0/0/16 |
| 600 | 901 | 0/0/15 | 632 | 0/0/24 | 522 | 0/0/16 |
| end | 901 | 0/0/15 | 632 | 0/0/24 | 522 | 0/0/16 |
| idle 60 s | 901 | 0/0/15 | 632 | 0/0/24 | 522 | 0/0/16 |
| after trim | 807 | 0/0/15 | 518 | 0/0/24 | 467 | 0/0/16 |

C2/C1 compilations per minute (jit+compilation log)

| minute | redline | bytecode | core |
|---|---|---|---|
| 0 | 4538 | 4757 | 4686 |
| 1 | 44 | 34 | 34 |
| 2 | 65 | 39 | 26 |
| 3 | 33 | 43 | 44 |
| 4 | 35 | 26 | 33 |
| 5 | 62 | 54 | 59 |
| 6 | 9 | 12 | 11 |
| 7 | 36 | 27 | 28 |
| 8 | 17 | 6 | 10 |
| 9 | 13 | 9 | 15 |
| 10 | 1 | 2 | 7 |
| 11 | 10 | 8 | 12 |

Throughput is flat after the first minute in all three (Redline U2 settles at 810–860 ns, bytecode at 1.01–1.06 µs, flagd-core at 340–356 ns; U7 per-thread time 2.2–2.5 µs, 1.95–1.99 µs and 6.6–6.7 µs). Nothing grows over the 10 minutes: RSS is flat from minute 2 (Redline 887–901 MiB, bytecode 630–632 MiB, flagd-core 503–522 MiB), the JIT compiler's memory drops to under 1 MiB after the first minute (bytecode starts at 92 MiB), and the JIT's compilations per minute fall from about 4,600 in the first minute to under 70. Redline holds the most RSS, most of the difference outside what NMT tracks (memory the Redline runtime maps itself); the trim returns 94 MiB (Redline), 114 MiB (bytecode) and 54 MiB (flagd-core) of free native heap. The soak's per-thread times are higher than JMH's (Redline U2 696 ns) because both scenarios share one 16-thread executor and alternate every 10 s; compare the artifacts with each other within the soak, not with the JMH tables.

## Very large rules (#336)

**From `c4944dd`, not re-run** (the Go wrapper's load path and the core are unchanged since; #380 changes only Permissive's background validation). #336's generated configuration (64 × 4,096, 13.5 MiB), Strict, one fresh process per round: the first load, one flag changed (incremental), a second whole load (the flag-set metadata changed), then a GC (Go: `runtime.GC` + `debug.FreeOSMemory`; Python: `gc.collect`). Medians of 3 rounds (the time spread is at most 6.4 %, the few-millisecond GC phase aside); MiB, peak = the process's high-water mark during the phase.

| Wrapper | Phase | ms | RSS after | peak | Go heap allocated |
|---|---|---:|---:|---:|---:|
| Go compile-cache | first load | 967 | 123 | 300 | 302 |
| | one flag changed | 213 | 199 | 199 | 112 |
| | second whole load | 1125 | 371 | 371 | 302 |
| | after GC | 18 | 86 | – | – |
| Go stateful | first load | 697 | 186 | 243 | 200 |
| | one flag changed | 391 | 373 | 373 | 190 |
| | second whole load | 842 | 399 | 399 | 236 |
| | after GC | 7 | 171 | – | – |
| Python native (PyO3) | first load | 268 | 82 | 82 | – |
| | one flag changed | 83 | 89 | 89 | – |
| | second whole load | 345 | 113 | 113 | – |

#373's own before/after (pinned to 4 cores, `GOMAXPROCS=4`, so not the same conditions) measured the second whole load in compile-cache mode at 1393 ms with a 451 MiB lifetime peak; here, on 16 cores, it is 1125 ms with 371 MiB. Stateful mode's incremental update is slower than compile-cache mode's (391 vs 213 ms) and holds more memory afterwards (373 MiB), because a stateful update builds a new generation image that every pool instance is spawned from.

The native core's phase breakdown (`cargo run --release --example large_rules -- 64 4096 5`, medians of 5): depth check 10.5 ms, schema validation 57.8 ms, parse 128.5 ms; `update_state` Strict 250 ms and Permissive 194 ms into a fresh evaluator; the same configuration again (stateful re-sync) 66 ms; `prepare_flags` Strict 265 ms and Permissive 208 ms. With no two rules the same (`distinct`), Strict takes 946 ms. Native evaluation: 0.3 µs for a static or first-branch hit, 41 µs for the last of 4,096 branches.

## WASM instance footprint

**From `c4944dd`, unchanged code** (the WASM module is byte-identical). Go `TestFootprint` / `TestFootprintReloads` on `c4944dd` (release module, pages of 64 KiB, 10,000 flags; RSS per instance in MiB):

| Mode | Config | Load | Reload 1 | Reload 5 | RSS per instance | Loader image |
|---|---|---:|---:|---:|---:|---:|
| stateful | mixed (rules repeat) | 124 | 124 | 124 | 7.7 | 11 |
| stateful | distinct rules | 277 | 277 | 277 | 17.2 | 11 |
| compile-cache | mixed | 303 | 303 | 303 | 0.93 | 11 |
| compile-cache | distinct | 450 | 450 | 450 | 0.94 | 11 |

A fresh instance is **11 pages** (20 at `0fac558`): since #361 the schema and its validator live in `flagd_validator.wasm`, so the evaluator module, its instances and the loader image they are spawned from no longer carry the compiled schema (the old 51-page validator image is gone). At `0fac558` the same rows were 132 / 298 / 339 / 487 pages and 8.8 / 19.2 / 2.1 / 2.1 MiB per instance.

<details><summary>Raw <code>TestFootprint</code> output on <code>c4944dd</code></summary>

`FLAGD_FOOTPRINT=1 go test -run 'TestFootprint$|TestFootprintReloads' -count=1 -v .` in `go/`:

```
mode           flags  base  load  pool  warm  rss_MiB
stateful         100    11    12    12    12     1.14
stateful        1000    11    22    22    22     1.78
stateful       10000    11   124   124   124     8.12
compile-cache    100    11    14    11    12     0.92
compile-cache   1000    11    41    11    16     0.93
compile-cache  10000    11   303    11    46     1.04

| mode | config | load | reload 1 | reload 2 | reload 5 | rss_MiB | loader |
|---|---|---:|---:|---:|---:|---:|---:|
| stateful | mixed | 124 | 124 | 124 | 124 | 7.70 | 11 |
| stateful | distinct | 277 | 277 | 277 | 277 | 17.20 | 11 |
| compile-cache | mixed | 303 | 303 | 303 | 303 | 0.93 | 11 |
| compile-cache | distinct | 450 | 450 | 450 | 450 | 0.94 | 11 |
```

</details>

## Go evaluator footprint

**From `c4944dd`, not re-run** (spawn and footprint paths unchanged).

**Evaluators per process (#326/#367).** N Permissive evaluators on the shared compilation cache, each with a small configuration loaded and its background validation finished, after `runtime.GC()` + `debug.FreeOSMemory()`; the live heap was identical in all 3 rounds, RSS is the median (spread under 1 MiB):

| N | live heap | RSS | per further evaluator (heap) |
|---:|---:|---:|---:|
| 1 | 12.7 MiB | 49.6 MiB | – |
| 8 | 58.4 MiB | 95.2 MiB | 6.5 MiB |
| 16 | 110.7 MiB | 150.7 MiB | 6.5 MiB |

Before #367 every evaluator had its own runtime and decoded module: 18.2 MiB for one and 12.1 MiB per further evaluator (#367's check on `b24b7eb`).

**Spawn contention (#367).** One wazero runtime per process means one store lock. N evaluators, one goroutine each doing 300 spawns from its image (instantiate, copy the image, close); medians of 3 rounds:

| N | result |
|---:|---:|
| 1 | 245 µs per spawn (231–246) |
| 8 | 14.3k spawns/s (14.1k–14.9k) |
| 16 | 16.9k spawns/s (16.9k–17.1k) |

#367 measured 245 µs, 12.0k/s and 15.3k/s for its branch. Spawns happen on pool growth and once per update, never per evaluation.

**Idle footprint (`TestIdleFootprint`, #325).** One evaluator as the relay builds it (Permissive, default pool, shared cache, `GOMAXPROCS=4`): 34.0 MiB RSS when ready with 10 or 10,000 flags unprepared (#367 measured 34.2), 35.2 MiB after preparing and evaluating all 10,000 flags and releasing memory, and 53.1 MiB after a whole `UpdateState` of 10,000 flags and its background validation, after `FreeOSMemory`. The first evaluator of a process peaks at 110 MiB while the module compiles.

## Go update benchmarks (S1–S5)

**From `c4944dd`, not re-run.** `go test -bench 'S[1-5]_' -benchmem -count 3` in `go/`, ms per update, medians. They run Permissive, and S1–S3 re-sync the identical configuration on every iteration, so the note at the top applies: validation is not in the timed path and unchanged flags are skipped.

| Benchmark | Scenario | #311 | #317 | **c4944dd** |
|---|---|---:|---:|---:|
| S1 | update 5 flags | 9.82 | 1.08 | **0.23** |
| S2 | update 50 flags | 10.59 | 1.54 | **0.29** |
| S3 | update 200 flags | 11.75 | 3.03 | **0.53** |
| S4 | update no change | 10.88 | 2.08 | **0.39** |
| S5 | update 1 changed² | 10.76 | 2.03 | **0.58** |

² S5's changed configuration gives one flag a string and a boolean variant, which fails the schema's `oneOf`. In Permissive every S5 update loads it and starts a background validation that finds errors and logs a warning, so S5 also measures that validation's allocation (3.2 MB/op against 1.7 MB/op for S4) and is not the same path as S1–S4.

## What changed over time

These numbers come from the descriptions of the pull requests, measured with the Go harness on the commit each PR was based on. They are history, not part of a sweep (the `c4944dd` row is the footprint table above).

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
| `c4944dd` (validator module #361, and the batch) | mixed (rules repeat) | 124 | 124 |
| `c4944dd` (validator module #361, and the batch) | distinct rules | 277 | 277 |

- **#296** (memory footprint, fresh instance 44 → 28 pages at the time): stateful 10k flags, first load, 762 → 472 pages.
- **#311** (load peak, shared compiled rules): 472 → 258 pages (mixed), 475 → 405 (distinct).
- **#317** (`load_flags`, fresh loader per update, validator image): 258 → 140 (mixed), 405 → 306 (distinct); reloads no longer ratchet.
- **#319** (512 KiB shadow stack, `MAX_RULE_DEPTH` 40 → 20): 140 → 132 and 306 → 298 pages.
- **#361** (schema validation in `flagd_validator.wasm`): a fresh instance 20 → 11 pages; with the rest of the batch, 132 → 124 and 298 → 277.

### Java with Endive 999-SNAPSHOT (side note)

Measured on #317's head (2026-12-13, JDK 21), **not re-measured since**: a local Endive build from the `redline-shared-code` branch (`6f4f5e0c`) that shares one native-code mapping between instances.

| Metric | Unit | Endive 1.3.0 | Endive 999-SNAPSHOT |
|---|---|---|---|
| memory stateful (RSS) | MB | 244 | 231 |
| memory compile-cache (RSS) | MB | 217 | 181 |
| memory compile-cache worst case (RSS) | MB | 241 | 220 |
| update time stateful (L1) | ms | 60.0 | 37.3 |
| update time compile-cache (L1) | ms | 73.5 | 41.0 |

## Method and conditions

- **Commit and build:** main at `946eed0`. Both WASM modules were built with `scripts/build-wasm.sh` and are byte-identical to the committed `flagd_evaluator.wasm`, `flagd_validator.wasm` and their `go/` copies (sha256 `2265b5d0…` evaluator, `a1b1d785…` validator, unchanged since `c4944dd`). Both Java benchmark jars (`java/redline`, `java/bytecode`) were built once and run with `SKIP_BUILD=1`; Endive 1.3.0 (release) only.
- **Scope:** only the code that changed since `c4944dd` was re-measured: the unified suite, M1, allocation and the validation modes in Go and Java (both artifacts), plus the Java soak. JS, .NET, Python, Rust, the large-rules, footprint, spawn and S1–S5 tables are carried over from `c4944dd` and marked.
- **Hardware:** Intel Core Ultra X9 388H, 16 cores, Arch Linux, kernel 7.3.6.
- **Runtimes (unchanged since `0fac558`):** Go 1.27.4 (wazero 1.12.0, flagd/core v0.19.3), Temurin 21.0.13.1 (Endive 1.3.0, flagd-core 3.0.0), Node 26.14.0 (@openfeature/flagd-core 5.0.0), .NET 8.0.34 (SDK 8.0.428, Flagd.Core 2.0.3), Python 3.14 (wasmtime-py 51.0.0, flagd-core 2.0.0), rustc 1.100.1.
- **Rounds:** **2 rounds** for Go and Java in the unified suite (3 at `c4944dd`); each value is the mean of the per-round harness means. M1 is the median of 2 fresh processes. Go allocation is a separate `-benchmem` run (3 counts); Java allocation and GC come from the rounds' `-prof gc`. The validation modes ran 2 rounds in fresh processes, modes alternating. The Java soak is one 10-minute run per artifact and for flagd-core.
- **Gate:** one language and one measurement at a time; each round started after cool-down (package below 60 °C or 3 minutes) with the 1-minute load below 3 on 16 cores and no other build or benchmark running, in its own systemd scope. The CPU used outside the benchmark averaged 0.57–0.60 cores; thermals were logged for every round (the package reached 100 °C during the multi-threaded scenarios, as at `c4944dd`).
- **Harness settings:** Go `-benchtime 2s -count 5`; JMH 3×2 s warmup, 5×3 s measurement, 1 fork, per artifact; BenchmarkDotNet default job; JS `--time 2000`; Python pytest-benchmark; Rust Criterion with a 10 s measurement.
- **Spread** across the two rounds, (max − min) / mean; U2–U5 of the per-call ns/op, U6/U7 of the aggregate ops/s:

| | U2 | U3 | U4 | U5 | U6 | U7 | U2 per round (ns) |
|---|---:|---:|---:|---:|---:|---:|---|
| go evaluator | 0.2 % | 2.1 % | 2.1 % | 2.8 % | 3.1 % | 0.9 % | 680 / 678 |
| go evaluator-cache | 0.9 % | 0.1 % | 0.8 % | 0.2 % | 1.5 % | 1.4 % | 732 / 726 |
| java21 evaluator-redline | 11.0 % | 11.9 % | 0.9 % | 13.5 % | 6.6 % | 8.4 % | 735 / 658 |
| java21 evaluator-redline-cache | 8.2 % | 0.4 % | 0.2 % | 0.7 % | 6.5 % | 8.5 % | 697 / 757 |
| java21 evaluator-bytecode | 0.7 % | 2.1 % | 2.3 % | 0.0 % | 1.0 % | 1.8 % | 911 / 917 |
| java21 evaluator-bytecode-cache | 2.1 % | 0.4 % | 1.1 % | 0.7 % | 2.2 % | 2.4 % | 990 / 970 |

- **Deterministic vs timing:** M1, B/op and GC counts are deterministic and vary by a few percent; Java and .NET RSS vary by 20–60 MB between processes (the JVM and the CLR size their own heaps). U1–U7, L1 and the update times are timings: a single round can be off by 10 % or more, as the spread table shows. With 2 rounds, a difference under about 10 % between runs is not a finding on its own.


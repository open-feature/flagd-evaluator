# Benchmarks

Results: [PERFORMANCE.md](PERFORMANCE.md). This file: scenarios, method and how to run.

There are two kinds of benchmarks:

- **Unified cross-language suite** ([benchmarks/shared/SPEC.md](benchmarks/shared/SPEC.md)): the
  same flags, contexts and scenarios (U1–U7, L1, M1) in Rust, Go, Java, .NET, Python and JS,
  comparing each wrapper with the published flagd-core of that language. Go, Java and .NET are
  measured in both modes: `evaluator` is stateful mode, `evaluator-cache` the default
  compile-cache mode. Java is measured once per artifact, so its rows name the Endive backend:
  `evaluator-redline[-cache]` (`flagd-evaluator-java-redline`, Redline native code) and
  `evaluator-bytecode[-cache]` (`flagd-evaluator-java-bytecode`, JVM bytecode only). Run with
  `benchmarks/run-<lang>.sh`.
- **Language-specific suites**: Criterion (Rust), JMH (Java), BenchmarkDotNet (.NET) and
  `go test -bench` (Go), following the matrix below. Python has only the unified suite.

## Results

The results (per language, evaluator against the native JSON Logic implementation) are in
[PERFORMANCE.md](PERFORMANCE.md), with the hardware, commit and run conditions of the run. The raw
unified-suite runs are posted on
[issue #61](https://github.com/open-feature/flagd-evaluator/issues/61). This file keeps the scenarios,
the method and how to run the benchmarks.

## Evaluation Scenarios

Every language implementation should benchmark the following scenarios. The combination of **targeting complexity** and **context size** isolates where time is spent (serialization vs rule evaluation).

### Core Evaluation Matrix

| ID | Scenario | Targeting | Context Size | What it measures |
|----|----------|-----------|--------------|------------------|
| E1 | Simple flag, empty context | None (STATIC) | 0 attrs | Baseline: flag lookup + result serialization |
| E2 | Simple flag, small context | None (STATIC) | 5 attrs | Serialization overhead for typical call |
| E3 | Simple flag, large context | None (STATIC) | 100+ attrs | Serialization cost dominance |
| E4 | Simple targeting, small context | Single `==` condition | 5 attrs | Minimal rule evaluation cost |
| E5 | Simple targeting, large context | Single `==` condition | 100+ attrs | Serialization + simple rule |
| E6 | Complex targeting, small context | Nested `and`/`or`, 3+ conditions | 5 attrs | Rule evaluation cost dominance |
| E7 | Complex targeting, large context | Nested `and`/`or`, 3+ conditions | 100+ attrs | Worst case: heavy serialization + complex rules |
| E8 | Targeting match | Rule that matches | 5 attrs | Match code path |
| E9 | Targeting no-match | Rule that doesn't match (default) | 5 attrs | Default/fallback code path |
| E10 | Disabled flag | `state: DISABLED` | 0 attrs | Early exit performance |
| E11 | Missing flag | Non-existent key | 0 attrs | Error path performance |

### Custom Operator Benchmarks

| ID | Scenario | What it measures |
|----|----------|------------------|
| O1 | Fractional (2 buckets) | Typical A/B test bucketing |
| O2 | Fractional (8 buckets) | Multi-variant experiment |
| O3 | Semver equality (`=`) | Version string parsing + comparison |
| O4 | Semver range (`^`, `~`) | Range matching logic |
| O5 | `starts_with` | String prefix matching |
| O6 | `ends_with` | String suffix matching |

### State Management Benchmarks

| ID | Scenario | What it measures |
|----|----------|------------------|
| S1 | Update state (5 flags) | Small config parse + validate |
| S2 | Update state (50 flags) | Medium config scaling |
| S3 | Update state (200 flags) | Large config scaling |
| S4 | Update state (no change) | Change detection overhead |
| S5 | Update state (1 flag changed in 100) | Incremental update efficiency |
| S6 | Update state (1,000 flags) | Large-scale config parse + validate |
| S7 | Update state (10,000 flags) | Very large config scaling |
| S8 | Update state (100,000 flags) | Stress-test config scaling |
| S9 | Update state (1,000,000 flags) | Maximum-scale config load (**not implemented**) |
| S10 | Evaluate from 10K-flag store (static) | Lookup performance at scale |
| S11 | Evaluate from 10K-flag store (targeting) | Targeting evaluation at scale |

`benches/scale.rs` implements S6-S8, S10 and S11. S9 and evaluation from a 1M-flag store are not
implemented; the 1M rows in the targets below are unmeasured.

### Memory Profiling Benchmarks

These IDs are `MEM1`-`MEM6` so they do not clash with `M1` of the unified suite (retained heap
after loading 10,000 flags, roughly `MEM2`).

| ID | Scenario | What it measures |
|----|----------|------------------|
| MEM1 | Heap after loading 1,000 flags | Baseline memory footprint |
| MEM2 | Heap after loading 10,000 flags | Memory scaling at medium scale |
| MEM3 | Heap after loading 100,000 flags | Memory scaling at large scale |
| MEM4 | Heap after loading 1,000,000 flags | Maximum-scale memory consumption |
| MEM5 | Per-evaluate memory overhead | Transient allocations per evaluation call |
| MEM6 | Leak check (10K evaluations) | Memory stability over sustained use |

#### WASM instance footprint (Go harness)

Two opt-in tests in `go/footprint_test.go` measure what one WASM instance holds, at 100, 1k and
10k flags in stateful and compile-cache mode (#277, #309):

```bash
cd go
# Pages and resident memory per instance, with the embedded module.
FLAGD_FOOTPRINT=1 go test -run '^TestFootprint$' -v

# Where a load's memory goes, with a module built with the alloc-stats feature (counting
# allocator, phase marks and the alloc_stats exports; never in a release build).
../scripts/build-wasm.sh --features alloc-stats --target-dir target/alloc-stats
FLAGD_FOOTPRINT_STATS=1 \
  FLAGD_WASM=$PWD/../target/alloc-stats/wasm32-unknown-unknown/release/flagd_evaluator.wasm \
  go test -run '^TestFootprintStats$' -v
```

`TestFootprintStats` prints the live bytes against the pages after a load, the phases of a
10k-flag load (live bytes, peak, live allocations and pages after each), the retained bytes per
flag by component, the pages after reloads, and a permissive load with an invalid flag. Its
`distinct` configuration has no two equal targeting rules, the `mixed` one repeats them.
`FLAGD_FOOTPRINT=1 go test -run '^TestFootprintReloads$' -v` prints the pages after a load and
reloads (each changing flags), the resident memory per spawned instance and the validator
image's pages.

Stateful mode, 10,000 flags, release module (Go, wazero; #309). Before: #311 (full state in the
instance, loaders spawned from the current generation). After: the lean `load_flags` state and
loaders spawned from the validator image.

| config | | load (pages) | reload 1 | reload 5 | RSS per instance |
|---|---|---:|---:|---:|---:|
| mixed | before | 260 | 365 | 378 | 24.4 MiB |
| mixed | after | 140 | 140 | 140 | 9.4 MiB |
| distinct | before | 407 | 665 | 667 | 42.2 MiB |
| distinct | after | 306 | 306 | 306 | 19.6 MiB |

Every update loads in an instance spawned from the **loader image**: an instance after setup that
has loaded an empty configuration. Since #348/#361 the schema is not in the evaluator module:
validation runs in throwaway instances of `flagd_validator.wasm`, spawned from the validator
module's own warm image, so the loader image, a fresh instance and every compile-cache pool
instance are **11 pages** (20 before #361, 51 for the old validator image that also held the
compiled schema). The loader image is made on the first update and kept for the evaluator's
lifetime; `TestFootprintReloads` reports it in its `loader` column. The table above predates
#361 and the 512 KiB shadow stack (#318); the current numbers (10k mixed: 124 pages, distinct:
277) are in [PERFORMANCE.md](PERFORMANCE.md#wasm-instance-footprint).

### Concurrency Benchmarks

| ID | Scenario | Threads | What it measures |
|----|----------|---------|------------------|
| C1 | Simple flag, single thread | 1 | Baseline (no contention) |
| C2 | Simple flag, 4 threads | 4 | Standard concurrent load |
| C3 | Simple flag, 8 threads | 8 | High contention |
| C4 | Targeting flag, 4 threads | 4 | Concurrent rule evaluation |
| C5 | Mixed workload, 4 threads | 4 | Realistic production mix |
| C6 | Read/write contention | 4 | `evaluate` concurrent with `update_state` |
| C7 | Simple flag, 16 threads | 16 | Throughput saturation point |
| C8 | Targeting flag, 16 threads | 16 | Heavy concurrent rule evaluation |
| C9 | Mixed workload, 16 threads | 16 | Realistic high-load production mix |
| C10 | Read/write contention, 16 threads | 16 | Contention under heavy parallel load |

### Comparison Benchmarks

Comparisons with each language's existing implementation use the unified suite, which runs the
published flagd-core (Java `flagd-core`, Go `flagd/core`, .NET `OpenFeature.Providers.Flagd.Core`,
Python `openfeature-flagd-core`, JS `@openfeature/flagd-core`) through its public API. No
flagd-core exists for Rust; the Rust column shows the native evaluator.

## Context Definitions

To ensure comparability, use these standard context shapes:

### Empty Context
```json
{}
```

### Small Context (5 attributes)
```json
{
  "targetingKey": "user-123",
  "tier": "premium",
  "role": "admin",
  "region": "us-east",
  "score": 85
}
```

### Large Context (100+ attributes)
```json
{
  "targetingKey": "user-123",
  "tier": "premium",
  "role": "admin",
  "region": "us-east",
  "score": 85,
  "attr_0": "value-0",
  "attr_1": 42,
  "attr_2": true,
  ...
  "attr_99": "value-99"
}
```

Use deterministic generation (seeded random) so results are reproducible.

## Flag Definitions

### Simple Boolean Flag (no targeting)
```json
{
  "state": "ENABLED",
  "defaultVariant": "on",
  "variants": { "on": true, "off": false }
}
```

### Simple Targeting Flag
```json
{
  "state": "ENABLED",
  "defaultVariant": "off",
  "variants": { "on": true, "off": false },
  "targeting": {
    "if": [{ "==": [{ "var": "tier" }, "premium"] }, "on", "off"]
  }
}
```

### Complex Targeting Flag
```json
{
  "state": "ENABLED",
  "defaultVariant": "basic",
  "variants": { "premium": "premium-tier", "standard": "standard-tier", "basic": "basic-tier" },
  "targeting": {
    "if": [
      { "and": [
        { "==": [{ "var": "tier" }, "premium"] },
        { ">": [{ "var": "score" }, 90] }
      ]},
      "premium",
      { "if": [
        { "or": [
          { "==": [{ "var": "tier" }, "standard"] },
          { ">": [{ "var": "score" }, 50] }
        ]},
        "standard",
        "basic"
      ]}
    ]
  }
}
```

### Updates by validation mode

Measured per wrapper (Go, Java, .NET, JS, Python native, Python WASM) in the end-of-batch sweep
(results in [PERFORMANCE.md](PERFORMANCE.md#updates-and-loads-by-validation-mode)). The harness is
one small program per wrapper, outside the repository; to repeat it:

- Generate the configurations once and feed the same files to every wrapper: `small` (100 flags
  with targeting, 31 versions, every flag changed in each), `incr1` (1,000 flags, 31 versions,
  10 flags changed in each, so updates take the incremental path) and `large` (#336's shape,
  `examples/large_rules.rs` / the Go generator: 64 flags × 4,096-branch rules, 13.5 MiB, and a
  copy with one flag changed).
- Per process: one mode (`strict`, `permissive`, `off`) and one case, the wrapper's defaults
  otherwise. Time the constructor, the first `UpdateState` (a whole load) and each following
  update (30; 8 for `large`, alternating the two files); report the median update and the
  process's `VmHWM`.
- The Java harness is compiled once against the API and run with each artifact's
  `benchmarks.jar` on the classpath, so `java-redline` and `java-bytecode` are separate rows.
  Every run is a fresh JVM, so these numbers include JIT warm-up: they favour Redline, whose
  module is native code from the start, while JMH's warmed-up L1 favours bytecode. Read both
  before comparing the artifacts' load cost.
- Fresh process per run, modes alternating, 2 rounds (3 before `946eed0`). Permissive's update time excludes its
  background validation; in JS that validation waits for the event loop, so a synchronous
  update loop measures it as Off.

### Java soak

A 10-minute run per Java artifact and for flagd-core (a small program outside the repository), to see whether throughput or memory drifts
(results in [PERFORMANCE.md](PERFORMANCE.md#java-soak-10-minutes)). One JVM each, JDK 21, a fixed
heap (`-Xms512m -Xmx512m`), `-XX:NativeMemoryTracking=summary` and
`-Xlog:jit+compilation=debug`, with the artifact's `benchmarks.jar` on the classpath and
`-Dflagd.expectBackend=redline-native|bytecode`:

- One stateful evaluator (`UnifiedFixtures.create`) with the unified flags loaded; for flagd-core,
  `FlagdCore`.
- Alternating 10 s windows: U2 (`targeted-access`, small context, 1 thread) and U7 (large context,
  16 threads), ops/s per window.
- Every 30 s: `VmRSS` and `jcmd VM.native_memory summary` (Java Heap, GC, Code, Compiler, Arena
  Chunk). After 10 minutes: 60 s idle, one sample, one `jcmd System.trim_native_heap`, one sample.
  No periodic trim (`-XX:TrimNativeHeapInterval` unset).

### Which languages a sweep re-measures

An end-of-batch sweep re-measures the wrappers whose code (or the core's) changed since the
previous full run (`git diff <previous> <target>`); the others are carried over in PERFORMANCE.md
and marked *from `<previous>`, unchanged code*. `946eed0` re-measured Go and Java only, with
2 rounds per measurement.

### Large rules (#336)

```bash
cargo run --release --example large_rules -- 64 4096 5    # native core, phase breakdown
```

The Go and Python native numbers in PERFORMANCE.md use the same generated configuration in a
fresh process: first load, one flag changed (incremental), a second whole load (the flag-set
metadata changed), then a GC, recording time, `VmRSS`, `VmHWM` (reset per phase through
`/proc/self/clear_refs`) and, in Go, `/gc/heap/allocs:bytes`. Never use a production
configuration for this; the generator is enough.

### Go evaluator footprint and spawn contention

- `FLAGD_IDLE_FOOTPRINT=1 go test -run 'TestIdleFootprint$' -v` in `go/`: one evaluator built as
  the relay builds it, per phase (#325).
- Evaluators per process (#367): N Permissive evaluators on the shared cache, each with a small
  configuration loaded and its background validation finished, then `runtime.GC()` +
  `debug.FreeOSMemory()`; read `/memory/classes/heap/objects:bytes` and `VmRSS`.
- Spawn contention (#367): N evaluators, one goroutine each spawning and closing 300 instances
  from its image (an in-package test, as in #367's description).

## Running Benchmarks

### Unified suite (all languages)
```bash
benchmarks/run-rust.sh [variant]     # also: run-go.sh, run-java.sh, run-dotnet.sh, run-python.sh, run-js.sh
```

Each script writes `benchmarks/results/<lang>-<variant>.json` (gitignored); its header documents
the smoke-run options.

### Rust
```bash
cargo bench                          # all suites
cargo bench --bench evaluation       # evaluation only
cargo bench -- --quick               # quick run
# HTML reports: target/criterion/

# Unified cross-language scenarios (benchmarks/shared/SPEC.md)
benchmarks/run-rust.sh [variant]      # -> benchmarks/results/rust-<variant>.json
benchmarks/run-rust.sh smoke --quick  # fast sanity run
```

`benches/unified.rs` covers U1-U7, L1 and M1 for the native `FlagEvaluator` (no flagd-core
exists for Rust). Each op is `evaluate_flag(key, &ctx)`: the context is borrowed, and the core
views only the keys the flag's rule reads in its evaluation arena, so a large context (U3) costs
about what a small one does (#335). U6/U7 build one evaluator per thread, as a multi-threaded
native host would, and report per-thread ns/op plus aggregate ops/s. bytes/op and M1 (retained
live heap after loading 10k flags) come from a counting global allocator in the bench binary
that is only active outside the timed loops.

### Java
Each artifact has its own JMH jar (`java/<artifact>/target/benchmarks.jar`, artifact `redline` or
`bytecode`), with the same benchmarks; `run-java.sh` runs both (`JAVA_ARTIFACTS` selects).
```bash
cd java
./mvnw -DskipTests package                                   # both jars
java -jar redline/target/benchmarks.jar                      # all benchmarks, Redline
java -jar bytecode/target/benchmarks.jar ConcurrencyBenchmark  # concurrent only, bytecode
java -jar redline/target/benchmarks.jar -prof gc             # with GC profiling
```

### Go
```bash
cd go && make bench
```

Construction cost (`NewFlagEvaluator`) is measured by `BenchmarkNewFlagEvaluator`
(`go test -run '^$' -bench NewFlagEvaluator`): with the shared compilation cache warm it is
about 28 ms; the first evaluator in a process compiles the module in about 1 s. See
[go/README.md](go/README.md#startup).

### .NET
```bash
cd dotnet && make bench
```

### Python
Python has no language-specific suite: run the unified suite with `benchmarks/run-python.sh`
(see above and [python/README.md](python/README.md#benchmarks)).

## Reporting Results

When reporting benchmark results, always include:

1. **Hardware**: CPU model, core count, RAM
2. **OS**: Distribution and kernel version
3. **Runtime versions**: `rustc --version`, `java --version`, `python --version`
4. **Metrics per scenario**:
   - Throughput (ops/sec)
   - Latency (mean, p50, p99)
   - Allocation rate (if available)
5. **Comparison table** when measuring old vs new

Also record the commit measured and the date. Post unified-suite results on
[issue #61](https://github.com/open-feature/flagd-evaluator/issues/61), not in this repository.

## Performance Expectations

The following are targets, not measurements: they define acceptable performance at each scale. Implementations that regress beyond the thresholds below should be investigated before merging.

### Throughput Targets (ops/sec)

| Scale | Static flag | Simple targeting | Complex targeting |
|-------|-------------|------------------|-------------------|
| 100 flags | > 500,000 | > 200,000 | > 100,000 |
| 1,000 flags | > 500,000 | > 200,000 | > 100,000 |
| 10,000 flags | > 400,000 | > 150,000 | > 80,000 |
| 100,000 flags | > 300,000 | > 100,000 | > 50,000 |
| 1,000,000 flags | > 200,000 | > 80,000 | > 30,000 |

Throughput should remain O(1) for evaluation; degradation at scale reflects store lookup overhead, not rule evaluation cost.

### Store Update Time Targets

| Scale | Target (wall clock) | Notes |
|-------|---------------------|-------|
| 100 flags | < 5 ms | Baseline |
| 1,000 flags | < 50 ms | Typical large deployment |
| 10,000 flags | < 500 ms | Stress test |
| 100,000 flags | < 5 s | Extreme scale |
| 1,000,000 flags | < 60 s | Maximum scale (offline acceptable) |

### Memory Consumption Targets

| Scale | Heap (RSS) | Per-flag overhead |
|-------|------------|-------------------|
| 1,000 flags | < 50 MB | ~50 KB |
| 10,000 flags | < 200 MB | ~20 KB |
| 100,000 flags | < 1 GB | ~10 KB |
| 1,000,000 flags | < 5 GB | ~5 KB |

Per-flag overhead should decrease at scale due to amortized data structure costs.

### Regression Gates

- **> 15% throughput degradation** vs previous release on any scenario = investigation required
- **> 25% memory increase** vs previous release at the same flag count = investigation required
- Regressions should be reported with full hardware/OS context (see [Reporting Results](#reporting-results))

## Scale Test Flag Generation

For benchmarks at 1K+ scale, generate flags programmatically using a seeded RNG for reproducibility. The distribution should approximate production workloads. This is the recommended shape for new generators; `benches/scale.rs` is simpler: a deterministic `i % 20` split of 70% static, 25% simple targeting and 5% disabled flags, with no complex targeting and no RNG.

| Category | Proportion | Description |
|----------|------------|-------------|
| Static flags | 60% | `state: ENABLED`, no targeting, boolean/string variants |
| Simple targeting | 25% | Single `==` or `in` condition on 1 context attribute |
| Complex targeting | 15% | Nested `and`/`or` with 3-5 conditions, `fractional`, or `sem_ver` |

### Generation Recipe (pseudocode)

```
seed = 42
rng = SeededRandom(seed)

for i in 0..N:
    roll = rng.float()
    if roll < 0.60:
        flag = static_flag(i, rng)       # random bool/string/int variants
    elif roll < 0.85:
        flag = simple_targeting_flag(i, rng)  # single == on attr_{rng.int(100)}
    else:
        flag = complex_targeting_flag(i, rng) # nested and/or, 3-5 conditions
    flags[f"flag_{i}"] = flag
```

Each language benchmark suite should provide a shared generator function that produces identical flag sets given the same seed and count. This ensures cross-language comparability at scale.

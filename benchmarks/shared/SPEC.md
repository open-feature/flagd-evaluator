# Unified cross-language comparison benchmark (flagd-evaluator vs published flagd-core)

Goal: one table in issue #61 comparing every language. Every language MUST implement exactly these
scenarios, with exactly this flag config and these contexts, so numbers are comparable.

## Implementations compared (per language)
- `evaluator` — this repo's flagd-evaluator wrapper for that language in stateful mode (production
  API path, i.e. the way a flagd provider would call it: pre-evaluated results, context-key
  filtering, binary results). Go, Java and .NET select it explicitly (Go `WithCompileCache(false)`,
  .NET `UseCompileCache = false`, Java `FlagEvaluator.builder().compileCache(false)`); JS and Python
  have only this mode.
- `evaluator-cache` — the same wrapper in compile-cache mode, the default in Go, Java and .NET.
- Java has two artifacts, one per Endive backend, so its rows name the artifact:
  `evaluator-redline`, `evaluator-redline-cache` (flagd-evaluator-java-redline) and
  `evaluator-bytecode`, `evaluator-bytecode-cache` (flagd-evaluator-java-bytecode).
- `flagd-core` — the PUBLISHED flagd-core library for that language, latest release, used through its
  public API exactly as the flagd in-process provider uses it:
  - Java:   dev.openfeature.contrib.tools:flagd-core (3.0.0)          [repo: ../java-sdk-contrib/tools/flagd-core]
  - Go:     github.com/open-feature/flagd/core (v0.19.3)               [repo: ../flagd/core; usage: ../go-sdk-contrib/providers/flagd/pkg/service/in_process]
  - Python: openfeature-flagd-core (2.0.0, PyPI)                       [repo: ../python-sdk-contrib/tools/openfeature-flagd-core]
  - .NET:   OpenFeature.Providers.Flagd.Core (2.0.3, NuGet)            [repo: ../dotnet-sdk-contrib/src/OpenFeature.Providers.Flagd.Core]
  - JS:     @openfeature/flagd-core (5.0.0, npm)                       [repo: ../js-sdk-contrib/libs/shared/flagd-core]
  - Rust:   no flagd-core library exists; Rust column shows the native evaluator only.
  (Repo paths assume sibling checkouts of the open-feature repositories next to this one. Use the latest
  released version from the registry and report it.)

## Flag config
`benchmarks/shared/flags.json` (copy byte-for-byte from the spec dir). Load it once per trial.

## Contexts
- API-level attrs (always present, as a provider would merge them): environment="production", service="checkout"
- EMPTY: only API attrs, no targetingKey
- SMALL: API attrs + targetingKey="user-123" + tier="premium", role="admin", region="us-east", score=85 (int)
- LARGE: SMALL + 100 extra attrs attr_0..attr_99 where i%4==0 -> string "value-i", 1 -> int i*7,
  2 -> bool (i%2==0), 3 -> float i*1.5
Build contexts once in setup (not inside the timed loop), in the language's natural context type
(e.g. Java LayeredEvaluationContext(api, client=EMPTY, invocation, txn=EMPTY)).

## Scenarios (IDs are fixed; use them in benchmark names)
| ID  | Flag            | Context | Expected value |
|-----|-----------------|---------|----------------|
| U1  | simple-bool     | EMPTY   | true           |
| U2  | targeted-access | SMALL   | true (granted) |
| U3  | targeted-access | LARGE   | true (granted) |
| U4  | ab-test         | SMALL   | control or treatment (deterministic) |
| U5  | semver-gate     | SMALL + appVersion="2.4.1" | true |
| U6  | targeted-access | SMALL, run with 4 threads/goroutines concurrently  | true |
| U7  | targeted-access | LARGE, run with 16 threads/goroutines concurrently | true |
| L1  | load/update state with 1,000 generated flags  | — | — |
| M1  | retained memory after loading 10,000 generated flags (heap/RSS delta) | — | — |

Assert the expected value once in setup (fail loudly if an implementation returns something else —
that is a correctness difference worth reporting, not hiding).
U6/U7: skip where the runtime has no shared-memory threads (JS: mark "n/a"). Python: use threads
(report whether the impl releases the GIL).

Generated flags for L1/M1: flag `flag-<i>` for i in 0..N-1; even i = copy of simple-bool,
odd i = copy of targeted-access. Same generator in every language.

## Metrics
- ns/op (mean) for U1–U7, and ops/s for U6/U7 aggregate.
- bytes allocated per op where the runtime can measure it (Java -prof gc gc.alloc.rate.norm,
  Go -benchmem, .NET MemoryDiagnoser, Python tracemalloc per call, JS: n/a unless cheap).
- L1: ms per load. M1: MB retained.

## Output
Each language gets `benchmarks/run-<lang>.sh` that runs the full unified suite with production settings
(enough warmup/iterations for stable numbers — e.g. JMH 3x2s warmup / 5x3s measure, 1 fork; Go -count=5
-benchtime=2s; BenchmarkDotNet default job; pytest-benchmark default; tinybench >= 2s per task)
and writes `benchmarks/results/<lang>-<variant>.json`, an array of rows:
{"lang","impl","impl_version","runtime","runtime_version","scenario","threads","ns_per_op","ops_per_sec","bytes_per_op","ms","mb","notes"}
(null where not applicable). Variant name passed as arg 1 (default "current").
Add `benchmarks/results/` to .gitignore. Do NOT commit result files.

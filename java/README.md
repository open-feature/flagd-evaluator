# flagd-evaluator-java

Java library for [flagd-evaluator](https://github.com/open-feature/flagd-evaluator): the WASM module
and the [Endive](https://github.com/bytecodealliance/endive) runtime in one artifact.
`FlagEvaluator` implements the flagd-api `Evaluator` interface, so the flagd Java provider can use
it directly.

## Installation

```xml
<dependency>
    <groupId>dev.openfeature</groupId>
    <artifactId>flagd-evaluator-java</artifactId>
    <version>0.1.0-SNAPSHOT</version>
</dependency>
```

Runtime dependencies (versions in [`pom.xml`](pom.xml)): the OpenFeature SDK, `flagd-api`, Jackson,
Endive (`run.endive:runtime`, `wasm`) and the experimental Endive Redline runners with jffi. The
jar bundles the WASM module, compiled at build time to JVM bytecode and to native code for Linux,
macOS and Windows on x86_64 and aarch64.

### Native code (Endive Redline)

The evaluator runs on native code when it can, and otherwise on the JVM bytecode generated from the
same module, with the same results. `WasmRuntime.backend()` says which one is in use. Redline loads
through Panama (FFM) on Java 25+ and jffi on Java 11–24; the bytecode is used on other platforms or
when no runner loads. On Java 24+ the JVM warns about restricted native access on first use; start
it with `--enable-native-access=ALL-UNNAMED` to silence that. WASM linear memory lives off-heap, so
size containers by RSS, not just `-Xmx`. As native memory grows, Redline requests garbage
collections with `System.gc()` (tune with `-Dendive.redline.gcThreshold=<bytes>`;
`-XX:+DisableExplicitGC` turns them off).

## Usage

```java
import dev.openfeature.flagd.evaluator.EvaluationResult;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.UpdateStateResult;
import dev.openfeature.sdk.MutableContext;

try (FlagEvaluator evaluator = new FlagEvaluator()) {
    UpdateStateResult update = evaluator.updateState("""
        {
          "flags": {
            "premium-feature": {
              "state": "ENABLED",
              "defaultVariant": "standard",
              "variants": { "standard": false, "premium": true },
              "targeting": {
                "if": [{ "==": [{ "var": "email" }, "premium@example.com"] }, "premium", null]
              }
            }
          }
        }
        """);
    System.out.println("Changed: " + update.getChangedFlags());

    EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "premium-feature",
            new MutableContext("user-123").add("email", "premium@example.com"));
    // result.getValue() == true, result.getReason() == "TARGETING_MATCH"
}
```

`updateState` accepts JSON or YAML. `evaluateFlag` takes the value type (`Boolean`, `String`,
`Integer`, `Double` or `Value`) and either an OpenFeature `EvaluationContext` or a JSON string
(`null` or `""` for none). Through the flagd-api `Evaluator` interface, use `setFlags`,
`setFlagsAndGetChangedKeys`, `getFlagSetMetadata` and `resolveBooleanValue` etc., which return a
`ProviderEvaluation` and report `TYPE_MISMATCH` with the caller's default.

### Options

```java
FlagEvaluator evaluator = FlagEvaluator.builder()
    .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE) // default STRICT
    .poolSize(8)                                             // default: available processors
    .compileCache(true)                                      // default off
    .compileCacheLimit(1000)                                 // most flags one instance keeps compiled; 0 = unbounded (default)
    .build();
```

The constructors `FlagEvaluator()`, `FlagEvaluator(ValidationMode)` and
`FlagEvaluator(ValidationMode, int poolSize)` cover the first two options.

- **Strict** validation rejects configurations that fail the flagd schema; **permissive** accepts
  them (as flagd's in-process providers do).
- **Compile cache:** `updateState` validates and parses the configuration once, on one pool
  instance, and the host keeps each targeting flag's definition (a content hash and a
  self-contained payload) in an immutable snapshot. Instances hold no flag state: each compiles a
  flag the first time it evaluates it and serves later calls from its own cache. Updates are
  cheaper and memory follows the flags actually evaluated, at the cost of one compilation per flag
  and instance on first use. Results are the same as without the cache.

### Results

`EvaluationResult<T>`: `getValue()`, `getVariant()`, `getReason()`, `getErrorCode()`,
`getErrorMessage()`, `getFlagMetadata()`, `isError()`.

| Reason | When |
|---|---|
| `STATIC` | no targeting, the default variant is used |
| `TARGETING_MATCH` | targeting selected a variant |
| `DEFAULT` | targeting returned `null`, the default variant is used; or no variant could be determined (see below) |
| `DISABLED` | the flag is disabled |
| `ERROR` | an error, named by the error code: `FLAG_NOT_FOUND` (unknown flag), `PARSE_ERROR`, `TYPE_MISMATCH`, `GENERAL` |

When no variant can be determined (the flag has no default variant and targeting, if any,
selected none), the core reports `FALLBACK` with no value and no variant. The Java wrapper reports
it as `DEFAULT`, as Java's flagd-core does; the result has no value and no variant, and the
flagd-api `Evaluator` methods (`resolveBooleanValue` etc.) return the caller's default.

`UpdateStateResult`: `isSuccess()`, `getError()`, `getChangedFlags()`, `getPreEvaluated()`,
`getRequiredContextKeys()`, `getFlagIndices()`, `getFlagSetMetadata()`.

## How it works

- **Instance pool.** A `FlagEvaluator` holds `poolSize` WASM instances, each with its own linear
  memory and a pre-allocated context buffer. An evaluation of a targeting flag takes an instance,
  evaluates and returns it. The pool is last-in-first-out, so a thread that evaluates repeatedly
  gets the same instance back, with its code and memory still hot in the CPU caches.
- **Host-side answers.** `updateState` publishes an immutable snapshot with one volatile write:
  pre-evaluated results for static and disabled flags, each flag's index and required context
  keys, and the variant table. Static and disabled flags are returned from the snapshot without
  WASM; unknown flags get reason `ERROR` with error code `FLAG_NOT_FOUND` and the flag-set
  metadata on the host.
- **Evaluation.** The context is written as UTF-8 JSON straight into the instance's buffer,
  filtered to the flag's `requiredContextKeys` when they are known. The host passes the current
  Unix time as the `timestamp` argument of `evaluate_by_index_bin`; the module adds `$flagd` and a
  default `targetingKey`. The result comes back as one `i32` code that the host rebuilds with the
  variant table. The module imports no host functions. The ABI is described in
  [ARCHITECTURE.md](../ARCHITECTURE.md#wasm-exports).
- **Updates** take all instances out of the pool, update them (in parallel beyond the first) and
  stamp them with a new generation; an evaluation that took an instance across an update reloads
  the snapshot. With the compile cache, `updateState` borrows one instance, publishes the new
  snapshot and bumps the generation; each instance clears its cache on its next use. Cache entries
  are keyed by content hash, so an evaluation racing with an update sees the old or the new flag,
  never a mix.

`FlagEvaluator` is thread-safe and `AutoCloseable`.

## Building and testing

Requirements: JDK 11+ and the Rust toolchain with the `wasm32-unknown-unknown` target. The Maven
wrapper is included.

```bash
cd java
./mvnw clean install
```

The build runs [`scripts/build-wasm.sh`](../scripts/build-wasm.sh), copies the module into the
classes, compiles it with the `endive-compiler-maven-plugin` (bytecode plus Redline native code),
compiles the Java sources, runs the tests and packages the jar.

Notable tests: `GoldenResultsTest` compares every result with the core's golden results
(`tests/fixtures/evaluation-golden.jsonl`, see
[ARCHITECTURE.md](../ARCHITECTURE.md#golden-results-per-wrapper)); `FlagdEvaluatorComplianceTest`
runs the flagd-api-testkit Gherkin suite; `WasmBackendTest` covers the Redline and bytecode
backends; `CompileCacheTest` covers the compile cache.

## Benchmarks

The JMH benchmarks live in `src/jmh/java` and are compiled with the test sources, so neither they
nor JMH, flagd-core or json-logic-java are part of the published jar. `./mvnw package` bundles
them with the library and the test classpath into `target/benchmarks.jar` (not installed or
deployed). Results are in [BENCHMARKS.md](../BENCHMARKS.md).

```bash
cd java
./mvnw -DskipTests package

# Unified cross-language comparison vs the published flagd-core (benchmarks/shared/SPEC.md):
# UnifiedVerify, then ComparisonBenchmark (U1-U7, L1), RetainedMemory (M1) and CompileCacheMiss (MISS)
# for evaluator, evaluator-cache and flagd-core -> benchmarks/results/java-<variant>.json
../benchmarks/run-java.sh [variant]
JMH_ARGS="-wi 1 -w 200ms -i 1 -r 200ms" ../benchmarks/run-java.sh smoke   # quick smoke run

java -jar target/benchmarks.jar -l                    # list all benchmarks
java -jar target/benchmarks.jar ComparisonBenchmark -prof gc
```

| JMH class | What it measures |
|---|---|
| `ComparisonBenchmark` | Unified scenarios U1-U7 and L1, this evaluator vs flagd-core, via the flagd-api `Evaluator` interface |
| `EvaluationBenchmark` | Evaluation scenarios E3, E6, E7, E10, E11 |
| `ContextSizeBenchmark` | Effect of context size on evaluation |
| `MixedContextBenchmark` | A rule reading scalars, a nested path and an array from a larger context |
| `OperatorBenchmark` | Custom operators (fractional, sem_ver, starts_with, ends_with), O1-O6 |
| `StateManagementBenchmark` | `updateState()` cost |
| `ConcurrencyBenchmark` | Concurrent evaluation, C1-C6 |
| `ConcurrencyJmhBenchmark` | Throughput ceiling under contention, C7-C10 |
| `ConcurrentFlagEvaluatorBenchmark` | Thread scaling (1/2/4/8), read/write contention |

## License

Apache License 2.0

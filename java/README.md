# flagd-evaluator-java

Java library for [flagd-evaluator](https://github.com/open-feature/flagd-evaluator) with bundled WASM runtime.

## Overview

This library provides a standalone Java artifact that bundles the flagd-evaluator WASM module and the Endive runtime, making it easy to evaluate feature flags in Java applications without manual WASM management.

## Features

- ✅ **OpenFeature SDK Integration** - Built on official OpenFeature SDK types
- ✅ **Type-safe API** - Generic evaluation methods with compile-time type checking
- ✅ **Bundled WASM module** - No need to manually copy WASM files
- ✅ **Thread-safe** - Safe for concurrent use
- ✅ **Native code** - Runs the WASM as native code compiled at build time by Endive Redline (experimental), with JVM bytecode as the automatic fallback
- ✅ **Full feature support** - All flagd evaluation features including targeting rules
- ✅ **Performance benchmarks** - JMH benchmarks for tracking performance over time
- ✅ **Context key filtering** - Only serializes context fields referenced by targeting rules
- ✅ **Index-based evaluation** - Numeric flag indices avoid string key overhead across WASM boundary

## Installation

Add the dependency to your `pom.xml`:

```xml
<dependency>
    <groupId>dev.openfeature</groupId>
    <artifactId>flagd-evaluator-java</artifactId>
    <version>0.1.0-SNAPSHOT</version>
</dependency>
```

This library includes:
- **OpenFeature SDK** (1.23.0) - Provides core types and context management
- **Endive WASM Runtime** (1.3.0) - Pure Java WebAssembly runtime (formerly Chicory) with build-time compilation
- **Jackson** (2.23.0) - JSON serialization with custom OpenFeature serializers
- **flagd-evaluator WASM module** - Bundled in the JAR, with native code for Linux, macOS and Windows on x86_64 and aarch64
- **Endive Redline runners** (experimental) and **jffi** (1.4.7) - Load the native code: Panama (FFM) on Java 25+, jffi on Java 11-24

### Native code (Endive Redline)

The evaluator runs on native code when it can, and otherwise on the JVM bytecode generated from the same
module, with the same results. `WasmRuntime.backend()` says which one is in use. The bytecode is used on other
platforms, or when no Redline runner can load. On Java 24+, the JVM warns about restricted native access on
first use; start the JVM with `--enable-native-access=ALL-UNNAMED` to silence it. WASM linear memory lives
off-heap, so size containers by RSS, not just `-Xmx`. As native memory grows, Redline requests garbage
collections with `System.gc()` (tune with `-Dendive.redline.gcThreshold=<bytes>`; `-XX:+DisableExplicitGC`
turns these off).

The published jar has no benchmark code. JMH, flagd-core and json-logic-java are test-scoped and only
go into `target/benchmarks.jar` (see [Running Benchmarks](#running-benchmarks)).

## Usage

### Basic Example

```java
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.EvaluationResult;
import dev.openfeature.flagd.evaluator.UpdateStateResult;

// Create evaluator
FlagEvaluator evaluator = new FlagEvaluator();

// Load flag configuration
String config = """
    {
      "flags": {
        "my-flag": {
          "state": "ENABLED",
          "defaultVariant": "on",
          "variants": {
            "on": true,
            "off": false
          }
        }
      }
    }
    """;

UpdateStateResult updateResult = evaluator.updateState(config);
System.out.println("Flags changed: " + updateResult.getChangedFlags());

// Evaluate boolean flag
EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "my-flag", "{}");
System.out.println("Value: " + result.getValue());
System.out.println("Variant: " + result.getVariant());
System.out.println("Reason: " + result.getReason());
```

### Type-Safe Evaluation

The library supports type-safe flag evaluation for all OpenFeature types:

```java
import dev.openfeature.flagd.evaluator.EvaluationResult;

// Boolean flags
EvaluationResult<Boolean> boolResult = evaluator.evaluateFlag(Boolean.class, "feature-enabled", "{}");
boolean isEnabled = boolResult.getValue();

// String flags
EvaluationResult<String> stringResult = evaluator.evaluateFlag(String.class, "color-scheme", "{}");
String color = stringResult.getValue();

// Integer flags
EvaluationResult<Integer> intResult = evaluator.evaluateFlag(Integer.class, "max-items", "{}");
int maxItems = intResult.getValue();

// Double flags
EvaluationResult<Double> doubleResult = evaluator.evaluateFlag(Double.class, "threshold", "{}");
double threshold = doubleResult.getValue();
```

### With Targeting Context

```java
import java.util.Map;
import dev.openfeature.flagd.evaluator.EvaluationResult;
import com.fasterxml.jackson.databind.ObjectMapper;

Map<String, Object> context = Map.of(
    "targetingKey", "user-123",
    "email", "user@example.com",
    "age", 25
);

String contextJson = new ObjectMapper().writeValueAsString(context);
EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "premium-feature", contextJson);
```

### Targeting Rules

```java
import com.fasterxml.jackson.databind.ObjectMapper;

String config = """
    {
      "flags": {
        "premium-feature": {
          "state": "ENABLED",
          "defaultVariant": "standard",
          "variants": {
            "standard": false,
            "premium": true
          },
          "targeting": {
            "if": [
              {
                "==": [
                  { "var": "email" },
                  "premium@example.com"
                ]
              },
              "premium",
              null
            ]
          }
        }
      }
    }
    """;

evaluator.updateState(config);

ObjectMapper mapper = new ObjectMapper();

// Premium user
Map<String, Object> premiumContext = Map.of("email", "premium@example.com");
String premiumContextJson = mapper.writeValueAsString(premiumContext);
EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "premium-feature", premiumContextJson);
// result.getValue() == true

// Regular user
Map<String, Object> regularContext = Map.of("email", "regular@example.com");
String regularContextJson = mapper.writeValueAsString(regularContext);
result = evaluator.evaluateFlag(Boolean.class, "premium-feature", regularContextJson);
// result.getValue() == false
```

### Validation Modes

```java
// Strict mode (default) - rejects invalid configurations
FlagEvaluator strictEvaluator = new FlagEvaluator();

// Permissive mode - accepts invalid configurations with warnings
FlagEvaluator permissiveEvaluator = new FlagEvaluator(
    FlagEvaluator.ValidationMode.PERMISSIVE
);
```

### Compile Cache (opt-in)

```java
FlagEvaluator evaluator = FlagEvaluator.builder()
    .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
    .compileCache(true)        // default off
    .compileCacheLimit(1000)   // optional: most flags one pool instance keeps compiled (0 = unbounded)
    .build();
```

With the compile cache, `updateState` validates and parses the configuration once, on a single
pool instance, and the host keeps each targeting flag's definition (a content hash plus a
self-contained payload) in an immutable snapshot. Pool instances hold no flag state: each compiles
a flag the first time it evaluates it and serves later calls from its own cache. Static, disabled
and constant-folded flags, unknown flags (`FLAG_NOT_FOUND` with flag-set metadata) and
`changedFlags` are answered on the host. Updates get cheaper and memory scales with the flags
actually evaluated, at the cost of one compilation per flag and instance on first use. Results are
identical to the default mode.


### FlagEvaluator

Main class for flag evaluation.

#### Constructors

- `FlagEvaluator()` - Creates evaluator with strict validation
- `FlagEvaluator(ValidationMode mode)` - Creates evaluator with specified validation mode
- `FlagEvaluator(ValidationMode mode, int poolSize)` - Also sets the WASM instance pool size
- `FlagEvaluator.builder()` - Builder for the options above plus `compileCache(boolean)` and `compileCacheLimit(int)`

#### Methods

- `UpdateStateResult updateState(String jsonConfig)` - Updates flag configuration. Returns changed flags, pre-evaluated results, required context keys per flag, and flag indices.
- `<T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, EvaluationContext context)` - Type-safe flag evaluation with OpenFeature context (recommended). Automatically applies context key filtering and index-based evaluation when available.
- `<T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, String contextJson)` - Type-safe flag evaluation with pre-serialized JSON context
- `<T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, Map<String, Object> context)` - Type-safe flag evaluation with Map context

**Supported Types:**
- `Boolean.class` - For boolean flags
- `String.class` - For string flags
- `Integer.class` - For integer flags
- `Double.class` - For double/number flags
- `Value.class` - For structured/object flags

### EvaluationResult<T>

Generic result class containing the outcome of flag evaluation.

#### Properties

- `T getValue()` - The resolved value (type-safe based on generic parameter)
- `String getVariant()` - The selected variant name
- `String getReason()` - Resolution reason (STATIC, TARGETING_MATCH, DEFAULT, DISABLED, ERROR, FLAG_NOT_FOUND)
- `boolean isError()` - Whether the evaluation encountered an error
- `String getErrorCode()` - Error code if evaluation failed
- `String getErrorMessage()` - Error message if evaluation failed
- `ImmutableMetadata getMetadata()` - Flag metadata

### UpdateStateResult

Contains the result of updating flag state.

#### Properties

- `boolean isSuccess()` - Whether the update succeeded
- `String getError()` - Error message if update failed
- `List<String> getChangedFlags()` - List of changed flag keys
- `Map<String, EvaluationResult<Object>> getPreEvaluated()` - Pre-evaluated results for static/disabled flags (cached on Java side)
- `Map<String, List<String>> getRequiredContextKeys()` - Per-flag context keys needed by targeting rules (for context filtering)
- `Map<String, Integer> getFlagIndices()` - Flag key to numeric index mapping (for `evaluate_by_index_bin`)

## Building from Source

### Prerequisites

- JDK 11+
- Rust toolchain with `wasm32-unknown-unknown` target

**Note**: Maven is not required - the project includes the Maven wrapper (`mvnw`).

### Build

```bash
# Build the WASM module and Java library
cd java
./mvnw clean install
```

The build process:
1. Compiles the Rust WASM module (from parent directory)
2. Copies the WASM file to Java resources
3. Compiles Java code
4. Runs tests
5. Generates Javadoc
6. Packages JAR with bundled WASM

## How It Works

This library bundles:

1. **WASM Module**: The flagd-evaluator compiled to WebAssembly
2. **Endive Runtime**: WASM runtime (formerly Chicory); the module is compiled at build time to native code (Redline, via Cranelift) and to JVM bytecode
3. **OpenFeature SDK**: Official OpenFeature SDK for type-safe flag evaluation
4. **No host functions**: the module imports nothing; `$flagd.timestamp` is passed as an export argument
5. **Jackson Serialization**: Custom serializers for OpenFeature types
6. **Java API**: Type-safe wrapper around WASM exports

At runtime:
- WASM module is loaded from classpath during class initialization
- The WASM is pre-compiled at build time by the `endive-compiler-maven-plugin`, to native code for six platforms and to JVM bytecode
- Custom Jackson serializers handle OpenFeature SDK types (`ImmutableMetadata`, `LayeredEvaluationContext`)
- Each `FlagEvaluator` instance creates its own WASM instance
- `updateState()` populates three caches: pre-evaluated results, required context keys per flag, and flag index mappings
- `evaluateFlag()` checks the pre-evaluated cache first, then applies context key filtering and index-based WASM evaluation for targeting flags
- Type-safe evaluation returns `EvaluationResult<T>` with compile-time type checking
- All evaluation and state update operations are synchronized for thread safety

## Performance

- **Startup**: WASM module compiled once during class loading (~100ms)
- **Memory**: ~3MB for WASM module + Endive runtime
- **Static flags**: ~0.02 µs via pre-evaluation cache (no WASM call)
- **Targeting flags**: ~12.8 µs with context key filtering (1000+ attribute context)

### Optimization Pipeline

The evaluator applies three optimizations automatically during `evaluateFlag()`:

1. **Pre-evaluation cache**: Static flags (no targeting rules) and disabled flags are pre-evaluated during `updateState()` and cached on the Java side. `evaluateFlag()` returns instantly without crossing the WASM boundary.

2. **Context key filtering**: During `updateState()`, the WASM module walks each flag's compiled targeting tree to extract which context fields the rule references (e.g., `{"var": "email"}` -> `email`). When evaluating with an `EvaluationContext`, only those fields are serialized — a 1000-attribute context where the rule uses 2 fields shrinks from ~50KB JSON to ~200 bytes.

3. **Index-based evaluation**: Each flag is assigned a stable numeric index during `updateState()`. The WASM `evaluate_by_index_bin(u32, ...)` export avoids flag key string serialization, uses O(1) Vec lookup instead of HashMap lookup on the Rust side, and returns the result as one `i32` that the host rebuilds from the variant table (see "Binary Evaluation Result" in ARCHITECTURE.md).

Context enrichment (`$flagd.flagKey`, `$flagd.timestamp`, `targetingKey`) is also moved to the Java side, eliminating an allocation + clone inside the WASM module.

### WASM Evaluator vs Native JsonLogic

Historical numbers from an earlier JMH benchmark (since removed) comparing this WASM-based evaluator against a native Java JsonLogic resolver (`json-logic-java`, now kept as `ResolverComparisonTest` in `src/test`) with a `LayeredEvaluationContext` containing 1000+ attributes. For current numbers against the published flagd-core, run `ComparisonBenchmark` (below):

| Scenario | Native JsonLogic | WASM Evaluator | Speedup |
|---|---|---|---|
| **Simple flag** (no targeting) | 0.023 µs/op | 0.020 µs/op | ~same (both cached) |
| **Targeting match** (1000+ attrs) | 409.3 µs/op | 12.8 µs/op | **32x faster** |
| **Targeting no-match** (small ctx) | 4.4 µs/op | 12.0 µs/op | 0.4x |
| **Many evals** (x1000, 1000+ attrs) | 408.5 µs/op | 11.9 µs/op | **34x faster** |

Key observations:
- **Simple/static flags** are served from the Java-side cache at ~0.02 µs — no WASM call at all.
- **Targeting flags with large contexts** benefit most from context key filtering. The old JsonLogic resolver must iterate all 1000+ attributes on every evaluation, while the WASM evaluator only serializes the 2-3 fields the rule actually uses.
- **Small contexts** (targeting no-match row) show the WASM overhead more clearly — the 12 µs includes the WASM boundary crossing cost. For small contexts, the native resolver is faster since there's little serialization to save.

### Running Benchmarks

The JMH benchmarks live in `src/jmh/java` and are compiled with the test sources, so neither they nor
JMH, flagd-core or json-logic-java are part of the published artifact. `./mvnw package` bundles them,
the library and the test classpath into the self-contained `target/benchmarks.jar` (not installed or
deployed).

```bash
cd java
./mvnw -DskipTests package          # builds the WASM module, the library and target/benchmarks.jar

# Unified cross-language comparison vs the published flagd-core (benchmarks/shared/SPEC.md):
# UnifiedVerify, then ComparisonBenchmark (U1-U7, L1), RetainedMemory (M1) and CompileCacheMiss (MISS)
# for evaluator, evaluator-cache (compile cache) and flagd-core
# -> benchmarks/results/java-<variant>.json
../benchmarks/run-java.sh [variant]
# quick smoke run:
JMH_ARGS="-wi 1 -w 200ms -i 1 -r 200ms" ../benchmarks/run-java.sh smoke

# Individual entry points
java -cp target/benchmarks.jar dev.openfeature.flagd.evaluator.unified.UnifiedVerify
java -cp target/benchmarks.jar dev.openfeature.flagd.evaluator.unified.RetainedMemory evaluator   # or evaluator-cache, evaluator-cache-worst, flagd-core
java -cp target/benchmarks.jar dev.openfeature.flagd.evaluator.unified.CompileCacheMiss
java -jar target/benchmarks.jar ComparisonBenchmark -prof gc
java -jar target/benchmarks.jar -l                                # list all benchmarks
```

| JMH class | What it measures |
|---|---|
| `ComparisonBenchmark` | Unified scenarios U1-U7 and L1, this evaluator vs flagd-core, via the flagd-api `Evaluator` interface |
| `EvaluationBenchmark` | Evaluation scenarios E3, E6, E7, E10, E11 |
| `ContextSizeBenchmark` | Effect of context size on evaluation |
| `OperatorBenchmark` | Custom operators (fractional, sem_ver, starts_with, ends_with), O1-O6 |
| `StateManagementBenchmark` | `updateState()` cost |
| `ConcurrencyBenchmark` | Concurrent evaluation, C1-C6 |
| `ConcurrencyJmhBenchmark` | Throughput ceiling under contention, C7-C10 |
| `ConcurrentFlagEvaluatorBenchmark` | Thread scaling (1/2/4/8), read/write contention |

## Thread Safety

`FlagEvaluator` is thread-safe and can be shared across threads. All evaluation and state update operations are synchronized.

With the compile cache, `updateState` borrows a single pool instance (evaluations continue on the
others), then publishes the new host-held state with one volatile write and bumps a generation;
each instance clears its compile cache lazily on its next use. Cache entries are keyed by content
hash, so an evaluation racing with an update sees the old or the new flag, never a mix.

## Future Improvements

- **Async API**: Non-blocking evaluation methods
- **Streaming Updates**: Support for flag configuration streams

## Related Projects

- [flagd-evaluator](https://github.com/open-feature/flagd-evaluator) - Rust-based WASM evaluator
- [OpenFeature Java SDK](https://github.com/open-feature/java-sdk) - Official OpenFeature SDK for Java
- [Endive](https://github.com/bytecodealliance/endive) - Pure Java WASM runtime (formerly Chicory)
- [OpenFeature](https://openfeature.dev) - Vendor-agnostic feature flagging

## License

Apache License 2.0

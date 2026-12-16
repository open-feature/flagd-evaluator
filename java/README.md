# flagd-evaluator for Java

Java library for [flagd-evaluator](https://github.com/open-feature/flagd-evaluator): the WASM module
and the [Endive](https://github.com/bytecodealliance/endive) runtime in one artifact.
`FlagEvaluator` implements the flagd-api `Evaluator` interface, so the flagd Java provider can use
it directly.

It comes as two artifacts, one per Endive backend. Both have the same package
(`dev.openfeature.flagd.evaluator`), the same API and the same results; switching is a dependency
change. Use one of them, not both.

| Artifact | Runs the WASM module as | Jar | Extra runtime dependencies |
|---|---|---:|---|
| `flagd-evaluator-java-redline` | Native code (Endive Redline, Cranelift) for Linux, macOS and Windows on x86_64 and aarch64; the generated JVM bytecode elsewhere | ~37 MB | Redline runners, jffi |
| `flagd-evaluator-java-bytecode` | Generated JVM bytecode only | ~4 MB | none |

## Choosing an artifact

Measured on JDK 21 (#384, [BENCHMARKS.md](../BENCHMARKS.md)):

| | redline | bytecode |
|---|---:|---:|
| U2, one thread | 1.29M ops/s | 1.04M ops/s (0.81×) |
| U7, 16 threads | 6.83M ops/s | 6.64M ops/s (0.97×) |
| L1, load 1,000 flags | 29.8 ms | 10.0 ms |
| RSS after a 10-minute 16-thread soak, after trimming | 809 MiB | 523 MiB |

- **redline** for the lowest single-thread latency.
- **bytecode** for less memory, faster configuration loads, a small jar and no native code (no
  jffi, no Panama, no `--enable-native-access`, nothing platform specific).

## Installation

Not published to Maven Central yet. Build it from source with `cd java && ./mvnw clean install`
(needs JDK 11+ and Rust, see [Building and testing](#building-and-testing)); that installs both jars
into your local Maven repository, where these coordinates resolve:

```xml
<dependency>
    <groupId>dev.openfeature</groupId>
    <artifactId>flagd-evaluator-java-redline</artifactId> <!-- or flagd-evaluator-java-bytecode -->
    <version>0.1.0-SNAPSHOT</version>
</dependency>
```

Runtime dependencies of both (versions in [`pom.xml`](pom.xml)): the OpenFeature SDK, `flagd-api`,
Jackson and Endive (`run.endive:runtime`, `wasm`). The redline artifact adds the experimental Endive
Redline runners with jffi. Each jar bundles the WASM modules compiled at build time: to JVM bytecode
in both, and to native code in the redline artifact.

`WasmRuntime.backend()` names the backend in use: `redline-native (<runner>)` or `bytecode`.

### redline: native code (Endive Redline)

The evaluator runs on native code when it can, and otherwise on the JVM bytecode generated from the
same module, with the same results. Redline loads through Panama (FFM) on Java 25+ and jffi on Java
11–24; the bytecode is used on other platforms or when no runner loads. That fallback is not the
bytecode artifact's code: its functions are not split and its memory is Endive's default, so its
speed and memory use differ from `flagd-evaluator-java-bytecode` (results are the same). On Java 24+ the JVM warns
about restricted native access on first use; start it with `--enable-native-access=ALL-UNNAMED` to
silence that. WASM linear memory lives off-heap, so size containers by RSS, not just `-Xmx`. As
native memory grows, Redline requests garbage collections with `System.gc()` (tune with
`-Dendive.redline.gcThreshold=<bytes>`; `-XX:+DisableExplicitGC` turns them off).

### bytecode: JVM bytecode only

The WASM modules are compiled to JVM bytecode at build time, with functions too large for the JIT
split into smaller methods, and linear memory is a Java `byte[]` (`ByteArrayMemory`), so it counts
against the heap: size `-Xmx` for it. The JIT compiles the large generated methods with C2, which
frees most of its working memory afterwards but glibc keeps it; on JDK 21.0.1+ (or 17.0.9+) start the JVM with
`-XX:TrimNativeHeapInterval=5000` to return it to the OS (~100–150 MiB under load, no measurable
throughput cost). Known cost: the split methods allocate a small frame per call (~1.3 KB of garbage
per evaluation) until Endive's splitter keeps a per-instance frame stack.

## Usage

```java
import dev.openfeature.flagd.evaluator.EvaluationResult;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.UpdateStateResult;
import dev.openfeature.sdk.MutableContext;

try (FlagEvaluator evaluator = new FlagEvaluator()) {
    UpdateStateResult update = evaluator.updateState(
        "{\"flags\": {\"premium-feature\": {"
        + "\"state\": \"ENABLED\","
        + "\"defaultVariant\": \"standard\","
        + "\"variants\": {\"standard\": false, \"premium\": true},"
        + "\"targeting\": {\"if\": [{\"==\": [{\"var\": \"email\"}, \"premium@example.com\"]}, \"premium\", null]}"
        + "}}}");
    System.out.println("Changed: " + update.getChangedFlags());

    EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "premium-feature",
            new MutableContext("user-123").add("email", "premium@example.com"));
    // result.getValue() == true, result.getReason() == "TARGETING_MATCH"
}
```

`updateState` accepts JSON or YAML. `evaluateFlag` takes the value type (`Boolean`, `String`,
`Integer`, `Double` or `Value`) and either an OpenFeature `EvaluationContext` or a JSON string
(`null` or `""` for none).

The value is converted to the requested type:

- `Boolean` and `String` must match.
- `Integer` accepts a number without a fractional part that fits an `int` (`2.0`, not `2.5`, `2^31` or `true`); the conversion is lossless or it fails.
- `Double` accepts any number; an integer beyond 2^53 loses precision.
- `Value` accepts a JSON object only; arrays and primitives are a `TYPE_MISMATCH`.
- Any other class accepts a value that is an instance of it, so `Object` returns the value as
  decoded.

A value that does not fit gives a result with reason `ERROR`, error code `TYPE_MISMATCH`, no
variant, and the flag's metadata (the `resolve*` methods return the caller's default as value);
nothing is thrown.

### Errors

An evaluation always returns a result. It throws only for caller misuse: a null key
(`IllegalArgumentException`) or a call after `close()` (`IllegalStateException`, also for flags
answered on the host).

| Situation | Signal |
|---|---|
| Rejected configuration (invalid JSON/YAML, schema in `STRICT`, limits, over 100 MB, a trap) | `updateState` returns `success: false` with `error`; the previous state keeps serving. `setFlags` throws `FlagStoreException`, as the flagd-api requires |
| No configuration loaded, unknown or empty key | `ERROR` / `FLAG_NOT_FOUND` (the evaluator has no readiness state) |
| Context over 1 MB (after filtering) or not serializable | `ERROR` / `INVALID_CONTEXT` |
| A trap during an evaluation | `ERROR` / `GENERAL`; the instance is retired and the pool refills |
| A binary result that does not fit the variant table | `ERROR` / `GENERAL` |

Every result is a fresh copy; the flag metadata is empty, never null. `close()` is idempotent.

Breaking changes from the previous API: `updateState` and `evaluateFlag` no longer declare
`throws EvaluatorException` (a `catch (EvaluatorException)` around only those calls no longer
compiles); `EvaluationResult.getFlagMetadata()` never returns null; a null key or configuration
throws `IllegalArgumentException`, and `resolve*` throws on a null key and after `close()` instead
of returning an error evaluation; an oversized or unserializable context is `INVALID_CONTEXT`
(also from `resolve*`, which reported `GENERAL`); the no-configuration `FLAG_NOT_FOUND` message
changed; results are never the shared pre-evaluated instance.

Through the flagd-api `Evaluator` interface, use `setFlags`,
`setFlagsAndGetChangedKeys`, `getFlagSetMetadata` and `resolveBooleanValue` etc., which return a
`ProviderEvaluation` and report `TYPE_MISMATCH` with the caller's default.

### Options

```java
FlagEvaluator evaluator = FlagEvaluator.builder()
    .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE) // default STRICT; also OFF
    .validationWarningHandler(w -> log.warn("{}", w.errors())) // PERMISSIVE only; default: System.Logger WARNING
    .poolMin(2)                                              // instances created up front and kept; default 2
    .poolMax(8)                                              // most instances under contention; default: CPU count, at least poolMin
    .idleTimeout(Duration.ofSeconds(60))                     // instances beyond poolMin retire after this; default 60 s
    .compileCache(false)                                     // stateful mode; default true (compile cache)
    .compileCacheLimit(1000)                                 // most flags one instance keeps compiled; 0 = unbounded (default)
    .compileCacheBytes(64L << 20)                            // estimated compiled bytes one instance keeps; 0 = unbounded (default); needs a module with cache_bytes (#344)
    .build();
```

The constructors `FlagEvaluator()` and `FlagEvaluator(ValidationMode)` use the defaults for
everything else.

**Steady high concurrency.** The pool starts with `poolMin` instances and grows only under
sustained contention, up to `poolMax`. The default maximum is
`Runtime.getRuntime().availableProcessors()`, read when the evaluator is built, and at least
`poolMin` (so 2 on a single-CPU host); it honours container CPU limits and
`-XX:ActiveProcessorCount`. Growth is gradual, so if many threads
evaluate targeting flags all the time, start the pool at full size instead:

```java
int cpus = Runtime.getRuntime().availableProcessors();
FlagEvaluator evaluator = FlagEvaluator.builder()
    .poolMin(cpus) // without poolMax, the maximum is at least poolMin
    .build();
```

An instance beyond `poolMin` costs memory only while it lives (its linear memory and, on Redline
native code, its own copy of the native code) and is retired after `idleTimeout`. Set `poolMax` to cap that.

Starting at full size costs that memory all the time: every instance stays resident, and with
`poolMin` equal to `poolMax`, `idleTimeout` never shrinks the pool. In compile-cache mode an
instance holds only the flags it has evaluated, so the extra memory is small; in stateful mode
every instance holds the whole configuration.

- **Validation mode** (`validationMode`):

  | Mode | `updateState` | Schema errors |
  |---|---|---|
  | `STRICT` (default) | loads, then validates what it loaded before publishing | reject the configuration (`success: false`, `error` is the validator's JSON `{"valid":false,"errors":[...]}`) |
  | `PERMISSIVE` | loads at once, validates afterwards on a background thread | go to the warning handler; the configuration keeps serving |
  | `OFF` | loads without schema validation, for configurations validated upstream | not looked for |

  Schema validation runs on its own WASM module (#348): `flagd_evaluator.wasm` (class
  `CompiledEvaluator`) evaluates and never validates; `flagd_validator.wasm` (class
  `CompiledValidator`, both compiled at build time) validates. Every validation runs on a
  throwaway validator instance spawned from the *validator image*: a validator instance's memory
  after one warm-up `validate_flags('{"flags":{}}')`, which compiles the schema into it.

  | Mode | Validator module |
  |---|---|
  | `STRICT` | loaded and warmed up at construction, on its own thread while the evaluator module is set up. Validates what each update loaded before publishing it (`validate_flags`): an incremental update (stateful `load_flags_since` or compile-cache `prepare_flags_since`) validates only the changed flags and every non-flag member (`take_load_reduced`), a whole load the whole configuration. Errors of the load itself come first; a schema rejection discards the loaded instance, keeps the serving generation and its tokens, and does not retry as a whole load |
  | `PERMISSIVE` | loaded on the background worker's first job, off the update path; `validate_flags` on the whole configuration |
  | `OFF` | never loaded (the `CompiledValidator` class is not even touched) |

  The validator module must import nothing and export `memory`, `alloc`, `dealloc`,
  `validate_flags`; otherwise `STRICT` fails at construction and
  `PERMISSIVE` logs every background validation as failed (`IllegalStateException` naming
  `flagd_validator.wasm`).

  Every other check (size, JSON depth, parse, `$ref` budget, resolved depth) applies in every
  mode. An unknown `state` loaded in `PERMISSIVE` or `OFF` is treated as enabled.
- **Background validation** (`PERMISSIVE`): every successful `updateState` queues its
  configuration in one latest-wins slot. One daemon thread per evaluator (started on demand,
  exiting when nothing is pending) validates it on a throwaway validator instance spawned from the
  validator image (`validate_flags`) and calls the `validationWarningHandler` with `ValidationWarnings`
  (`errors()`: `ValidationError` with `path()`, a JSON pointer such as `/flags/my-flag/state`, and
  `message()`) only if the configuration is invalid and no later update has succeeded since. A
  handler that throws is logged (a fatal `VirtualMachineError` other than `StackOverflowError`, such as `OutOfMemoryError`, ends the worker; the next update starts a new one). An update whose configuration is byte-for-byte the same as the
  latest queued one (SHA-256) is neither validated nor reported again; a pending or running
  validation of it still reports. `close()` drops the pending validation and joins the thread: no
  handler call after `close()` returns.
  - `close()` blocks while a validation or a handler call is in flight: up to one validation
    (seconds for a very large configuration) plus the handler.
  - Memory: an in-flight validation holds one copy of the configuration and one throwaway
    validator instance spawned from the validator image, outside the pool's accounting (`poolMax`); for a
    very large configuration that instance can take several times the configuration's size.

  Breaking: `PERMISSIVE` no longer validates in `updateState`; the warnings arrive later, through
  the handler, and `close()` may wait for a validation in flight.
- **Compile cache** (the default): `updateState` parses the configuration once (in `STRICT`
  the changed flags are then validated on the validator module before the publish), on one instance, and the host keeps each targeting flag's definition (a
  content hash and a self-contained payload) in an immutable snapshot. Instances hold no flag state: each compiles a
  flag the first time it evaluates it and serves later calls from its own cache. Updates are
  incremental: only the flags that changed are prepared again (`prepare_flags_since`), and the
  instances keep their compiled flags across updates, forgetting only those of flags that changed
  or went away. Preparing and recompiling then cost what the changed flags cost; reading the
  configuration, hashing each flag's text, sending a reuse token per flag held and copying the
  host-side maps still touch every flag. Memory follows the flags actually evaluated, at the cost
  of one compilation per flag and instance on first use. Any change to `$evaluators`, the
  flag-set metadata or another top-level member (even whitespace) prepares every flag again.
- **Stateful** (`compileCache(false)`): every instance holds the parsed flag state; the instance
  that loads a configuration becomes the memory new instances are spawned from. Once a
  configuration is loaded, an update loads only the flags that changed (`load_flags_since`, #330):
  1 of 20,000 flags changed costs a fraction of a whole load. It loads the whole configuration
  when most flags or a top-level member other than `flags` changed, when the set shrank below 3/4
  of the last whole load's, or when the incremental load's memory would exceed the last whole
  load's (WASM memory never shrinks). Results are the same in both modes, and either way.

### Results

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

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

A `resolve` targeting rule may give its own reason and metadata. The reason is free-form and
reported as is, `FALLBACK` included (only the core's own `FALLBACK` becomes `DEFAULT`); a rule
reason spelled like a standard one (`DISABLED`, `ERROR`) is still a successful result with the
selected value. The rule's metadata is merged over the flag set and flag metadata.

`UpdateStateResult` is immutable: `isSuccess()`, `getError()` and `getChangedFlags()` (an
unmodifiable list, never null). `getFlagSetMetadata()` returns the flag-set metadata without
`$`-prefixed keys, as an unmodifiable map: empty before the first successful update, and replaced
only by a successful one.

## How it works

- **Instance pool.** A `FlagEvaluator` holds `poolMin` to `poolMax` WASM instances, each with its
  own linear memory and a pre-allocated context buffer. An evaluation of a targeting flag takes an
  instance, evaluates and returns it. Takes and returns are lock-free: each thread tries the slot
  it last used first, so a thread that evaluates repeatedly gets the same instance back, with its
  code and memory still hot in the CPU caches, and threads with their own instances do not contend.
  Only a thread that finds no free instance takes a lock and waits (or grows the pool).
  - **Generations and spawn.** A generation is a loaded configuration plus the linear memory new
    instances start from: the memory after setup with the compile cache, a copy of the memory of
    the idle instance that loaded it in stateful mode. A new instance is *spawned* from it: the module is
    instantiated (on Redline, reusing the native code loaded once per JVM, though each instance
    still maps its own copy of it), its memory is grown to the generation's size, and the copy is
    written into it. No parsing, no validation. The module's only mutable global,
    `__stack_pointer`, is back at its initial value between calls, so the memory is the whole
    state.
  - **Grow.** `poolMin` instances are spawned up front. A caller that finds no free instance
    waits; if it has waited 50 µs and the pool is below `poolMax`, it spawns one. A single
    collision costs about one evaluation, so only sustained contention grows the pool.
  - **Shrink.** Instances beyond `poolMin` that stay free longer than `idleTimeout` are retired,
    oldest first. The check runs when an instance is taken or returned; there is no background
    thread. With the compile cache, an update neither retires nor shrinks instances: they keep
    their compiled flags (and their memory) across updates, so only this idle check and the
    recycle check below retire them. A host that relied on updates to give instance memory back
    sees that memory kept until then (measured: 200 syncs of 20,000 flags changing 1-5% each,
    with every flag evaluated on every instance after each sync, grew the largest instance from
    23.1 to 24.1 MiB, far below its recycle limit; `SyncCostTest`, `churn`). In stateful mode every
    update retires the previous generation's instances.
  - **Recovery.** When a WASM call traps, the instance is retired instead of returned and the
    evaluation returns an `ERROR` / `GENERAL` result.
  - **Recycle.** An instance whose memory has grown past twice its generation's recycle reference
    is retired when it is returned (WASM memory never shrinks). With the compile cache, the
    reference is the larger of the setup memory and the memory a whole prepare needs for the
    current configuration (after an incremental update, the last whole prepare's memory per flag
    scaled to the current flag count), so instances that hold a large compile cache are kept; in
    stateful mode it is the generation's memory.
  - **Refill.** The thread that retires an instance (trap, recycle, idle, or in stateful mode a
    previous generation) spawns its replacement from the current generation while the pool is below `poolMin`, so evaluations
    do not pay for it. A replacement that fails to spawn is left to the next caller. The pool size
    (`getPoolSize()`) stays between `poolMin` and `poolMax`, except while a replacement is being
    spawned and after one failed to spawn.
- **Host-side answers.** `updateState` publishes an immutable snapshot with one volatile write:
  pre-evaluated results for static and disabled flags, required context keys, the variant table,
  and each targeting flag's hash and payload (compile cache) or index (stateful). Static and disabled flags are returned from the snapshot without
  WASM; unknown flags get reason `ERROR` with error code `FLAG_NOT_FOUND` and the flag-set
  metadata on the host.
- **Evaluation.** The context is written as UTF-8 JSON straight into the instance's buffer,
  filtered to the flag's `requiredContextKeys` when they are known. The host passes the current
  Unix time as the `timestamp` argument of `eval_cached_bin` / `eval_compile_bin` (compile cache)
  or `evaluate_by_index_bin` (stateful); the module adds `$flagd` (no
  default `targetingKey`). The result comes back as one `i32` code that the host rebuilds with the
  variant table (plus, for an error or a `resolve` result with a reason or metadata, the message
  read with `binary_result_message`). The module imports no host functions. The ABI is described in
  [ARCHITECTURE.md](../ARCHITECTURE.md#wasm-exports).
- **Updates** load the configuration (in `STRICT` then validate what was loaded on the validator
  module, before the publish) on one new instance, spawned from the loader base (an instance after setup that has loaded an empty
  configuration once; the evaluator module holds no schema). The changed flags are computed on the host from each
  flag's 64-bit definition hash: the flags added, removed or changed since the configuration that
  was serving (every flag on the first load), sorted by Unicode code point (UTF-8 byte order, the
  same in every wrapper). The hash is not collision-resistant; a collision would hide a change,
  which assumes trusted configuration sources. On failure it is retired, `updateState` returns
  `success: false` and the current generation keeps serving. On success the snapshot is published
  with one volatile write as a new generation, so an evaluation sees the old or the new
  configuration, never a mix. With the compile cache, the loading instance runs
  `prepare_flags_since` with the reuse token of every flag held, so only the changed flags are
  prepared, and is then retired; the next snapshot is the current one with those flags replaced.
  Instances hold no flag state and keep serving across updates: the update logs the compiled
  hashes of the flags that changed or went away, and each instance forgets them on its next use
  (or clears its cache when most changed). An update that changes nothing keeps the current
  generation. In stateful mode the loading instance runs `load_flags_since`, its memory becomes
  the new generation's and it joins the pool. A whole load runs in an instance spawned from the
  loader base (its memory holds that load only), and keeps each flag's 24-byte reuse token.
  An update after it first asks a throwaway instance spawned from the loader base whether an incremental load would
  go ahead (`load_flags_since_possible`); if so it sends the tokens to an instance spawned from
  the current generation, which loads only the changed flags, and merges its host-side caches
  (the loaded flags at their new indices, the kept ones in order). A refusal, a failure, or
  memory over the last whole load's image (scaled for flags added) falls back to the whole load.
  Free instances of the previous generation are retired at once and busy ones when they
  are returned, and an evaluation answers from the generation of the instance it took.

`FlagEvaluator` is thread-safe and `AutoCloseable`.

## Building and testing

Requirements: JDK 11+ and the Rust toolchain with the `wasm32-unknown-unknown` target. The Maven
wrapper is included.

```bash
cd java
./mvnw clean install                      # both artifacts
./mvnw clean verify -pl bytecode -am      # one artifact (-pl redline for the other)
```

Layout: [`pom.xml`](pom.xml) is the build parent (never published); [`redline/`](redline) and
[`bytecode/`](bytecode) are the two artifacts. Both compile the shared sources in `src/`
(`src/main/java`, the tests in `src/test/java`, the benchmarks in `src/jmh/java`) together with
their own `WasmRuntime` (the only class that differs) and their own tests. Each publishes a
flattened pom without a parent and a sources jar.

The build runs [`scripts/build-wasm.sh`](../scripts/build-wasm.sh) once, copies both modules
(`flagd_evaluator.wasm`, `flagd_validator.wasm`) into each artifact's classes, compiles each with the
`endive-compiler-maven-plugin` (bytecode plus Redline native code for redline; bytecode with method
splitting for bytecode), compiles the Java sources, runs the tests and packages the jars. All shared
tests run against both artifacts.

To reuse already built modules (`target/wasm32-unknown-unknown/release/flagd_evaluator.wasm` and
`flagd_validator.wasm`) and skip the cargo build, pass `-Dexec.skip=true`. The wrapper needs a module from #328 or later
(`prepare_flags_since`, `forget_cached`); with an older one the constructor fails. Reuse tokens are
only valid for the module build that issued them, so a different module prepares every flag again
on its first update.

Notable tests: `GoldenResultsTest` compares every result with the core's golden results
(`tests/fixtures/evaluation-golden.jsonl`, see
[ARCHITECTURE.md](../ARCHITECTURE.md#golden-results-per-wrapper)) in both modes;
`FlagdEvaluatorComplianceTest` runs the flagd-api-testkit Gherkin suite in the default
(compile-cache) mode and `FlagdEvaluatorStatefulComplianceTest` in stateful mode;
`WasmBackendTest` (redline) covers the Redline and bytecode backends, `BytecodeBackendTest`
(bytecode) checks that there is no native runner; `CompileCacheTest` compares the two modes.

## Benchmarks

The JMH benchmarks live in `src/jmh/java` and are compiled with the test sources, so neither they
nor JMH, flagd-core or json-logic-java are part of the published jars. `./mvnw package` bundles
them with each artifact and its test classpath into `<artifact>/target/benchmarks.jar` (not
installed or deployed). Results are in [BENCHMARKS.md](../BENCHMARKS.md).

```bash
cd java
./mvnw -DskipTests package

# Unified cross-language comparison vs the published flagd-core (benchmarks/shared/SPEC.md):
# UnifiedVerify, then ComparisonBenchmark (U1-U7, L1), RetainedMemory (M1) and CompileCacheMiss (MISS)
# per artifact (evaluator-redline[-cache], evaluator-bytecode[-cache]) and for flagd-core
# -> benchmarks/results/java-<variant>.json
../benchmarks/run-java.sh [variant]
JMH_ARGS="-wi 1 -w 200ms -i 1 -r 200ms" ../benchmarks/run-java.sh smoke   # quick smoke run
JAVA_ARTIFACTS=bytecode ../benchmarks/run-java.sh bytecode-only           # one artifact

java -jar redline/target/benchmarks.jar -l            # list all benchmarks
java -jar bytecode/target/benchmarks.jar ComparisonBenchmark -prof gc
```

| JMH class | What it measures |
|---|---|
| `ComparisonBenchmark` | Unified scenarios U1-U7 and L1, this evaluator vs flagd-core, via the flagd-api `Evaluator` interface |
| `EvaluationBenchmark` | Disabled and missing flags, E10 and E11 |
| `ContextSizeBenchmark` | Effect of context size and targeting complexity on evaluation, E1-E7 |
| `MixedContextBenchmark` | A rule reading scalars, a nested path and an array from a larger context |
| `OperatorBenchmark` | Custom operators (fractional, sem_ver, starts_with, ends_with), O1-O6 |
| `StateManagementBenchmark` | `updateState()` cost |
| `ConcurrencyBenchmark` | One evaluator shared by 1-16 threads, with read/write contention, C1-C10; `-p poolSize=1,4,16` sweeps the pool for the targeting scenarios (C4, C8; static and disabled flags skip the pool) |

## License

Apache License 2.0

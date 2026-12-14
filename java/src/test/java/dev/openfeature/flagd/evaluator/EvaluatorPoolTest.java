package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.ProviderEvaluation;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import run.endive.runtime.Instance;
import run.endive.wasm.types.MutabilityType;

import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

/**
 * The elastic pool inside {@link FlagEvaluator}: snapshot spawn, recovery from a trap, recycling,
 * and atomic replace-on-update, in both evaluation modes.
 */
class EvaluatorPoolTest {

    /** Generation A: "f" (index 1) targets "a"; "g" (index 0) is targeting too. */
    private static final String CONFIG_A = "{\"flags\":{"
            + "\"g\":{\"state\":\"ENABLED\",\"defaultVariant\":\"x\",\"variants\":{\"x\":\"gx\",\"y\":\"gy\"},"
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"never\"]},\"y\",null]}},"
            + "\"f\":{\"state\":\"ENABLED\",\"defaultVariant\":\"a\",\"variants\":{\"a\":\"A\",\"z\":\"Z\"},"
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"never\"]},\"z\",null]}}"
            + "}}";
    /** Generation B: "f" (now index 0) targets "b"; "g" is static; "h" is new. */
    private static final String CONFIG_B = "{\"flags\":{"
            + "\"f\":{\"state\":\"ENABLED\",\"defaultVariant\":\"b\",\"variants\":{\"b\":\"B\",\"z\":\"Z\"},"
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"never\"]},\"z\",null]}},"
            + "\"h\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false},"
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"never\"]},\"off\",null]}},"
            + "\"g\":{\"state\":\"ENABLED\",\"defaultVariant\":\"y\",\"variants\":{\"x\":\"gx\",\"y\":\"gy\"}}"
            + "}}";
    /** Targets on the length of a list in the context: evaluating it parses the whole list. */
    private static final String CONFIG_LIST = "{\"flags\":{"
            + "\"list\":{\"state\":\"ENABLED\",\"defaultVariant\":\"short\",\"variants\":{\"short\":\"S\",\"long\":\"L\"},"
            + "\"targeting\":{\"if\":[{\"in\":[7,{\"var\":\"items\"}]},\"long\",null]}}"
            + "}}";

    private static FlagEvaluator evaluator(boolean compileCache, int min, int max) {
        return FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(min)
                .poolMax(max)
                .compileCache(compileCache)
                .build();
    }

    private static MutableContext ctx() {
        MutableContext c = new MutableContext("user");
        c.add("k", "v");
        return c;
    }

    // ── snapshot assumption ────────────────────────────────────────────

    @ParameterizedTest(name = "bytecode={0}")
    @ValueSource(booleans = {false, true})
    void theOnlyMutableGlobalIsBackAtItsInitialValueBetweenCalls(boolean bytecode) throws Exception {
        Instance instance = bytecode ? WasmRuntime.createBytecodeInstance() : WasmRuntime.createInstance();
        try {
            var globals = instance.module().globalSection();
            List<Integer> mutable = new ArrayList<>();
            for (int i = 0; i < globals.globalCount(); i++) {
                if (globals.getGlobal(i).mutabilityType() == MutabilityType.Var) {
                    mutable.add(i);
                }
            }
            assertThat(mutable).as("mutable globals (__stack_pointer only)").containsExactly(0);
            assertThat(instance.module().importSection().importCount()).isZero();
            long initial = instance.global(0).getValue();

            FlagEvaluator.setValidationMode(instance, 1);
            byte[] config = CONFIG_A.getBytes(StandardCharsets.UTF_8);
            long ptr = instance.export("alloc").apply(config.length)[0];
            instance.memory().write((int) ptr, config);
            instance.export("load_flags").apply(ptr, config.length);
            assertThat(instance.global(0).getValue()).isEqualTo(initial);
            instance.export("evaluate_by_index_bin").apply(0, 0, 0, 0);
            assertThat(instance.global(0).getValue()).isEqualTo(initial);
        } finally {
            instance.close();
        }
    }

    @Test
    void anInvalidValidationModeIsRejected() {
        Instance instance = WasmRuntime.createInstance();
        try {
            FlagEvaluator.setValidationMode(instance, 0);
            FlagEvaluator.setValidationMode(instance, 1);
            FlagEvaluator.setValidationMode(instance, 2); // Off (#341)
            assertThatThrownBy(() -> FlagEvaluator.setValidationMode(instance, 3))
                    .isInstanceOf(IllegalStateException.class)
                    .hasMessageContaining("invalid mode");
        } finally {
            instance.close();
        }
    }

    // ── spawn ───────────────────────────────────────────────────────────

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void spawnedInstancesServeTheLoadedGeneration(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 3, 3)) {
            evaluator.updateState(CONFIG_A);
            long start = System.nanoTime();
            evaluator.respawnAll(); // three instances, all copied from the generation's memory
            long perSpawn = (System.nanoTime() - start) / 3;
            System.out.printf("EvaluatorPoolTest: spawn (instantiate + copy %d pages) ~%.1f ms on %s%n",
                    evaluator.generationPages(), perSpawn / 1e6, WasmRuntime.backend());
            assertThat(evaluator.getPoolSize()).isEqualTo(3);
            for (int i = 0; i < 9; i++) {
                assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("A");
                assertThat(evaluator.evaluateFlag(String.class, "g", ctx()).getValue()).isEqualTo("gx");
            }
        }
    }

    // ── recovery ────────────────────────────────────────────────────────

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void aTrapRetiresTheInstanceAndTheNextEvaluationSucceeds(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 1, 1)) {
            evaluator.updateState(CONFIG_A);
            assertThat(evaluator.getPoolSize()).isEqualTo(1);

            assertThatThrownBy(() -> evaluator.evaluateOutOfBounds("f"))
                    .isInstanceOf(EvaluatorException.class)
                    .hasMessageContaining("retired")
                    .hasRootCauseMessage("out of bounds memory access");
            // The trapped instance is retired, not returned; the retiring thread spawned its
            // replacement, at the current generation.
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            assertThat(evaluator.freeInstances()).isEqualTo(1);
            EvaluationResult<String> r = evaluator.evaluateFlag(String.class, "f", ctx());
            assertThat(r.getValue()).isEqualTo("A");
            assertThat(r.getReason()).isEqualTo("DEFAULT");
            assertThat(evaluator.getPoolSize()).isEqualTo(1);

            // The flagd-api methods (which report an EvaluatorException as GENERAL) keep working.
            assertThatThrownBy(() -> evaluator.evaluateOutOfBounds("f")).isInstanceOf(EvaluatorException.class);
            ProviderEvaluation<String> p = evaluator.resolveStringValue("f", "dflt", ctx());
            assertThat(p.getValue()).isEqualTo("A");
            assertThat(p.getErrorCode()).isNull();

            // Updates still work after a trap.
            evaluator.updateState(CONFIG_B);
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("B");
        }
    }

    // ── recycle ─────────────────────────────────────────────────────────

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void anInstanceWhoseMemoryGrewPastTwiceItsGenerationIsRecycled(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 1, 1)) {
            evaluator.updateState(CONFIG_LIST);
            int pages = evaluator.generationPages();

            // Just under 1 MB of JSON: a list of ~250k numbers, parsed into well over 2x the
            // generation's memory.
            StringBuilder json = new StringBuilder("{\"targetingKey\":\"u\",\"items\":[");
            while (json.length() < 1024 * 1024 - 64) {
                json.append("100,");
            }
            json.append("7]}");
            assertThat(evaluator.evaluateFlag(String.class, "list", json.toString()).getValue()).isEqualTo("L");
            assertThat(evaluator.getPoolSize()).as("grown instance retired on return and replaced (generation: %d pages)",
                    pages).isEqualTo(1);

            assertThat(evaluator.evaluateFlag(String.class, "list", "{\"items\":[1]}").getValue()).isEqualTo("S");
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            // A small evaluation does not grow the fresh instance: it is kept.
            assertThat(evaluator.evaluateFlag(String.class, "list", "{\"items\":[7]}").getValue()).isEqualTo("L");
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            assertThat(evaluator.freeInstances()).isEqualTo(1);
        }
    }

    @Test
    void compileCacheModeRecyclesAgainstWhatPrepareFlagsNeeded() throws Exception {
        try (FlagEvaluator evaluator = evaluator(true, 1, 1)) {
            int setup = evaluator.generationPages();
            assertThat(evaluator.recyclePages()).isEqualTo(setup);

            // A large configuration: prepare_flags needs several times the setup memory.
            StringBuilder config = new StringBuilder("{\"flags\":{");
            for (int i = 0; i < 15000; i++) {
                if (i > 0) {
                    config.append(',');
                }
                config.append("\"flag-").append(i).append("\":{\"state\":\"ENABLED\",\"defaultVariant\":\"a\",")
                        .append("\"variants\":{\"a\":\"A\",\"b\":\"B\"},")
                        .append("\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"v").append(i)
                        .append("\"]},\"b\",null]}}");
            }
            config.append("}}");
            evaluator.updateState(config.toString());
            assertThat(evaluator.generationPages()).as("spawn still starts from the setup memory").isEqualTo(setup);
            int reference = evaluator.recyclePages();
            assertThat(reference).as("reference = pages prepare_flags needed").isGreaterThan(setup);
            // The loader held only what prepare_flags needed, with an empty compile cache: it is
            // retired and a fresh instance takes its place (#277).
            assertThat(reference).isGreaterThan(2 * setup + FlagEvaluator.VALIDATION_ALLOWANCE_PAGES);
            assertThat(evaluator.getPoolSize()).as("the loader is replaced").isEqualTo(1);
            assertThat(evaluator.maxInstancePages())
                    .as("the pool's instance is a fresh one, not the oversized loader")
                    .isLessThanOrEqualTo(2 * setup + FlagEvaluator.VALIDATION_ALLOWANCE_PAGES);

            // 1.5x the setup memory, and past 2x the setup memory but within 2x the reference: kept.
            evaluator.growOneInstance(setup * 3 / 2);
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            evaluator.growOneInstance(2 * setup + 1);
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            assertThat(evaluator.evaluateFlag(String.class, "flag-7", "{\"k\":\"v7\"}").getValue()).isEqualTo("B");

            // Past 2x the reference plus the validation allowance: recycled on return and
            // replaced at once.
            evaluator.growOneInstance(2 * reference + FlagEvaluator.VALIDATION_ALLOWANCE_PAGES + 1);
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
            assertThat(evaluator.freeInstances()).isEqualTo(1);
            assertThat(evaluator.evaluateFlag(String.class, "flag-7", "{\"k\":\"v7\"}").getValue()).isEqualTo("B");
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
        }
    }

    // ── update ──────────────────────────────────────────────────────────

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void aFailedUpdateLeavesTheCurrentGenerationServing(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(2).poolMax(2)
                .compileCache(compileCache).build()) { // strict
            evaluator.updateState(CONFIG_A);
            assertThat(evaluator.updateState("{\"flags\":{\"bad\":{\"state\":\"NOPE\"}}}").isSuccess()).isFalse();
            assertThat(evaluator.updateState("not json at all {").isSuccess()).isFalse();

            assertThat(evaluator.getPoolSize()).isEqualTo(2);
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("A");
            assertThat(evaluator.evaluateFlag(String.class, "g", ctx()).getValue()).isEqualTo("gx");
            // Changed flags are still computed against generation A.
            assertThat(evaluator.updateState(CONFIG_B).getChangedFlags()).containsExactlyInAnyOrder("f", "g", "h");
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void anUpdateRetiresThePreviousGeneration(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 2, 4)) {
            evaluator.updateState(CONFIG_A);
            evaluator.updateState(CONFIG_B);
            assertThat(evaluator.getPoolSize()).isEqualTo(2); // the old ones retired, refilled to min
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("B");
            assertThat(evaluator.evaluateFlag(String.class, "g", ctx()).getReason()).isEqualTo("STATIC");
            assertThat(evaluator.evaluateFlag(Boolean.class, "h", ctx()).getValue()).isTrue();
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void concurrentEvaluationsSeeEitherTheOldOrTheNewGeneration(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 2, 4)) {
            evaluator.updateState(CONFIG_A);
            int threads = 8;
            ExecutorService executor = Executors.newFixedThreadPool(threads);
            AtomicBoolean stop = new AtomicBoolean();
            CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
            AtomicInteger seenA = new AtomicInteger();
            AtomicInteger seenB = new AtomicInteger();
            CountDownLatch started = new CountDownLatch(threads);
            List<Future<?>> futures = new ArrayList<>();
            for (int t = 0; t < threads; t++) {
                futures.add(executor.submit(() -> {
                    started.countDown();
                    try {
                        while (!stop.get()) {
                            // "f" moves from index 1 to index 0 between the generations: a host
                            // snapshot of one generation with an instance of the other would
                            // evaluate "g" or "h" instead and return a foreign value.
                            EvaluationResult<Object> f = evaluator.evaluateFlag(Object.class, "f", ctx());
                            if ("A".equals(f.getValue())) {
                                assertThat(f.getVariant()).isEqualTo("a");
                                seenA.incrementAndGet();
                            } else {
                                assertThat(f.getValue()).isEqualTo("B");
                                assertThat(f.getVariant()).isEqualTo("b");
                                seenB.incrementAndGet();
                            }
                            EvaluationResult<Object> g = evaluator.evaluateFlag(Object.class, "g", ctx());
                            assertThat(g.getValue()).isIn("gx", "gy");
                            assertThat(g.getReason()).isEqualTo("gx".equals(g.getValue()) ? "DEFAULT" : "STATIC");
                        }
                    } catch (Throwable e) {
                        errors.add(e);
                    }
                }));
            }
            started.await();
            for (int i = 0; i < 40; i++) {
                evaluator.updateState(i % 2 == 0 ? CONFIG_B : CONFIG_A);
                assertThat(evaluator.getPoolSize()).isBetween(1, 4 + 1); // checked-out old ones still count
            }
            stop.set(true);
            for (Future<?> f : futures) {
                f.get(60, TimeUnit.SECONDS);
            }
            executor.shutdown();
            assertThat(errors).isEmpty();
            assertThat(seenA.get()).isPositive();
            assertThat(seenB.get()).isPositive();
            // Every old instance was replaced by the thread that returned it.
            assertThat(evaluator.getPoolSize()).isBetween(2, 4);
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void instancesReturnedAfterAnUpdateAreReplacedUpToMinWithoutAnotherEvaluation(boolean compileCache)
            throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 2, 4)) {
            evaluator.updateState(CONFIG_A);
            List<?> held = evaluator.checkOut(4); // grows to max
            assertThat(evaluator.getPoolSize()).isEqualTo(4);
            evaluator.updateState(CONFIG_B);
            assertThat(evaluator.getPoolSize()).as("full: the loader is not kept").isEqualTo(4);
            for (Object instance : held) {
                evaluator.checkIn(instance);
                assertThat(evaluator.getPoolSize()).isBetween(2, 4);
            }
            // Stateful mode retires the previous generation's instances; compile-cache instances
            // hold no flag state and keep serving across updates (#329), shrinking only when idle.
            int kept = compileCache ? 4 : 2;
            assertThat(evaluator.getPoolSize()).isEqualTo(kept);
            assertThat(evaluator.freeInstances()).isEqualTo(kept);
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("B");
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void concurrentTrapsAndReturnsKeepThePoolWithinBounds(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, 2, 4)) {
            evaluator.updateState(CONFIG_A);
            List<?> held = evaluator.checkOut(4);
            evaluator.updateState(CONFIG_B);
            int threads = 8;
            ExecutorService executor = Executors.newFixedThreadPool(threads);
            try {
                CountDownLatch go = new CountDownLatch(1);
                List<Future<?>> futures = new ArrayList<>();
                for (Object instance : held) {
                    futures.add(executor.submit(() -> {
                        go.await();
                        evaluator.checkIn(instance);
                        return null;
                    }));
                }
                for (int t = held.size(); t < threads; t++) {
                    futures.add(executor.submit(() -> {
                        go.await();
                        assertThatThrownBy(() -> evaluator.evaluateOutOfBounds("f"))
                                .isInstanceOf(EvaluatorException.class);
                        return null;
                    }));
                }
                go.countDown();
                for (Future<?> f : futures) {
                    f.get(60, TimeUnit.SECONDS);
                }
            } finally {
                executor.shutdown();
            }
            assertThat(evaluator.getPoolSize()).isBetween(2, 4);
            assertThat(evaluator.freeInstances()).isEqualTo(evaluator.getPoolSize());
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("B");
        }
    }

    // ── grow and shrink ─────────────────────────────────────────────────

    @Test
    void staysWithinBoundsUnderLoadAndShrinksToMinWhenIdle() throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(3).idleTimeout(Duration.ofMillis(20)).build()) {
            evaluator.updateState(CONFIG_A);
            int threads = 12;
            ExecutorService executor = Executors.newFixedThreadPool(threads);
            CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
            AtomicInteger maxSeen = new AtomicInteger();
            List<Future<?>> futures = new ArrayList<>();
            for (int t = 0; t < threads; t++) {
                futures.add(executor.submit(() -> {
                    try {
                        for (int i = 0; i < 2000; i++) {
                            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("A");
                            maxSeen.accumulateAndGet(evaluator.getPoolSize(), Math::max);
                        }
                    } catch (Throwable e) {
                        errors.add(e);
                    }
                }));
            }
            for (Future<?> f : futures) {
                f.get(120, TimeUnit.SECONDS);
            }
            executor.shutdown();
            assertThat(errors).isEmpty();
            assertThat(maxSeen.get()).isBetween(1, 3);
            assertThat(evaluator.getPoolSize()).isBetween(1, 3);

            Thread.sleep(50); // past the idle timeout
            assertThat(evaluator.evaluateFlag(String.class, "f", ctx()).getValue()).isEqualTo("A");
            assertThat(evaluator.getPoolSize()).isEqualTo(1);
        }
    }

    @Test
    void defaultsAndValidation() {
        try (FlagEvaluator evaluator = new FlagEvaluator()) {
            assertThat(evaluator.getPoolSize()).isEqualTo(FlagEvaluator.DEFAULT_POOL_MIN);
        }
        // The default maximum is the processor count (at least poolMin), as in Go and .NET.
        int cpus = Runtime.getRuntime().availableProcessors();
        try (FlagEvaluator byConstructor = new FlagEvaluator();
             FlagEvaluator byBuilder = FlagEvaluator.builder().build()) {
            assertThat(byConstructor.getPoolMax()).isEqualTo(Math.max(cpus, FlagEvaluator.DEFAULT_POOL_MIN));
            assertThat(byBuilder.getPoolMax()).isEqualTo(Math.max(cpus, FlagEvaluator.DEFAULT_POOL_MIN));
        }
        // poolMax follows a larger poolMin (a small one, so that no host spawns many instances)
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(3).build()) {
            assertThat(evaluator.getPoolSize()).isEqualTo(3);
            assertThat(evaluator.getPoolMax()).isEqualTo(Math.max(cpus, 3));
        }
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).build()) {
            assertThat(evaluator.getPoolMax()).isEqualTo(cpus);
        }
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).poolMax(3).build()) {
            assertThat(evaluator.getPoolMax()).isEqualTo(3); // an explicit maximum wins
        }
        assertThatThrownBy(() -> FlagEvaluator.builder().poolMin(0).build())
                .isInstanceOf(IllegalArgumentException.class);
        assertThatThrownBy(() -> FlagEvaluator.builder().poolMin(3).poolMax(2).build())
                .isInstanceOf(IllegalArgumentException.class);
        assertThatThrownBy(() -> FlagEvaluator.builder().idleTimeout(Duration.ofSeconds(-1)).build())
                .isInstanceOf(IllegalArgumentException.class);
    }
}

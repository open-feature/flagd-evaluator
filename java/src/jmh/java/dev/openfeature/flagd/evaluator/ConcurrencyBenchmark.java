package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.MutableContext;
import org.openjdk.jmh.annotations.*;
import org.openjdk.jmh.infra.Blackhole;

import java.util.concurrent.TimeUnit;

/**
 * JMH concurrency benchmarks C1-C10 for {@link FlagEvaluator}.
 *
 * <p>All threads share one {@link FlagEvaluator}, as in production. Static and disabled flags are
 * answered on the host without a WASM instance, so only the targeting evaluations (C4, C8 and the
 * targeting third of C5/C9) use the instance pool. The {@code poolSize} param therefore only moves
 * those; the other scenarios give the same numbers for every pool size. {@code 0} (default)
 * keeps the library default, a positive value fixes the pool at that many instances, and setup
 * prints the pool size in effect.
 *
 * <p>JMH cannot take the thread count from a {@code @Param}, so each scenario fixes it with
 * {@code @Threads} (C1/C2/C3/C7 are the simple-flag sweep at 1/4/8/16 threads). {@code -t N}
 * overrides it for the plain scenarios only; it does not rescale the {@code @GroupThreads} of
 * C6 and C10, and the names then no longer match the thread count.
 *
 * <ul>
 *   <li>C1-C3, C7: simple flag at 1, 4, 8 and 16 threads</li>
 *   <li>C4, C8: targeting flag at 4 and 16 threads</li>
 *   <li>C5, C9: mixed workload (static, targeting, disabled) at 4 and 16 threads</li>
 *   <li>C6, C10: read/write contention, readers evaluating while one writer calls
 *       {@code updateState} (3+1 and 15+1 threads)</li>
 * </ul>
 *
 * <pre>
 * ./mvnw -DskipTests package
 * java -jar target/benchmarks.jar ConcurrencyBenchmark
 * java -jar target/benchmarks.jar "ConcurrencyBenchmark.C4_.*" -p poolSize=1,4,16
 * </pre>
 */
@BenchmarkMode(Mode.Throughput)
@OutputTimeUnit(TimeUnit.SECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 3)
public class ConcurrencyBenchmark {

    private static final String CONFIG_TEMPLATE = "{\n" +
        "  \"flags\": {\n" +
        "    \"staticFlag\": {\n" +
        "      \"state\": \"ENABLED\",\n" +
        "      \"variants\": { \"on\": true, \"off\": false },\n" +
        "      \"defaultVariant\": \"%s\"\n" +
        "    },\n" +
        "    \"targetingFlag\": {\n" +
        "      \"state\": \"ENABLED\",\n" +
        "      \"variants\": { \"blue\": \"blue\", \"red\": \"red\" },\n" +
        "      \"defaultVariant\": \"red\",\n" +
        "      \"targeting\": {\n" +
        "        \"if\": [{ \"==\": [{ \"var\": \"color\" }, \"blue\"] }, \"blue\", \"red\"]\n" +
        "      }\n" +
        "    },\n" +
        "    \"disabledFlag\": {\n" +
        "      \"state\": \"DISABLED\",\n" +
        "      \"variants\": { \"on\": true, \"off\": false },\n" +
        "      \"defaultVariant\": \"off\"\n" +
        "    }\n" +
        "  }\n" +
        "}";

    // The writer alternates between these two so every update changes the state.
    private static final String CONFIG = String.format(CONFIG_TEMPLATE, "on");
    private static final String CONFIG_ALT = String.format(CONFIG_TEMPLATE, "off");

    private static final String[] MIXED_FLAG_KEYS = {"staticFlag", "targetingFlag", "disabledFlag"};

    /** One evaluator shared by all threads. */
    @State(Scope.Benchmark)
    public static class SharedEvaluator {
        /** Pool size; 0 keeps the library default. */
        @Param({"0"})
        int poolSize;

        FlagEvaluator evaluator;

        @Setup(Level.Trial)
        public void setup() throws Exception {
            FlagEvaluator.Builder builder = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE);
            if (poolSize > 0) {
                builder.poolMin(poolSize).poolMax(poolSize);
            }
            evaluator = builder.build();
            System.out.println("ConcurrencyBenchmark: poolSize param=" + poolSize
                + ", instances=" + evaluator.getPoolSize());
            UpdateStateResult result = evaluator.updateState(CONFIG);
            if (!result.isSuccess()) {
                throw new RuntimeException("Failed to update flag state: " + result.getError());
            }
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            if (evaluator != null) {
                evaluator.close();
            }
        }
    }

    /** Per-thread contexts and rotation counter. */
    @State(Scope.Thread)
    public static class ThreadContext {
        EvaluationContext matchingContext;
        EvaluationContext nonMatchingContext;
        String simpleContextJson;
        int counter;
        int mixCounter;

        @Setup(Level.Trial)
        public void setup() {
            matchingContext = new MutableContext().add("color", "blue").add("targetingKey", "user-123");
            nonMatchingContext = new MutableContext().add("color", "green").add("targetingKey", "user-456");
            simpleContextJson = "{\"targetingKey\": \"user-123\"}";
            counter = 0;
            mixCounter = 0;
        }
    }

    // ------------------------------------------------------------------------
    // Simple flag: C1 (1 thread), C2 (4), C3 (8), C7 (16)
    // ------------------------------------------------------------------------

    @Benchmark
    @Threads(1)
    public void C1_1thread_simpleFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    @Benchmark
    @Threads(4)
    public void C2_4threads_simpleFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    @Benchmark
    @Threads(8)
    public void C3_8threads_simpleFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    @Benchmark
    @Threads(16)
    public void C7_16threads_simpleFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    // ------------------------------------------------------------------------
    // Targeting flag: C4 (4 threads), C8 (16)
    // ------------------------------------------------------------------------

    @Benchmark
    @Threads(4)
    public void C4_4threads_targetingFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        targeting(state, ctx, bh);
    }

    @Benchmark
    @Threads(16)
    public void C8_16threads_targetingFlag(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        targeting(state, ctx, bh);
    }

    // ------------------------------------------------------------------------
    // Mixed workload: C5 (4 threads), C9 (16)
    // ------------------------------------------------------------------------

    @Benchmark
    @Threads(4)
    public void C5_4threads_mixedWorkload(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        mixed(state, ctx, bh);
    }

    @Benchmark
    @Threads(16)
    public void C9_16threads_mixedWorkload(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        mixed(state, ctx, bh);
    }

    // ------------------------------------------------------------------------
    // Read/write contention: C6 (3 readers + 1 writer), C10 (15 + 1)
    // ------------------------------------------------------------------------

    @Benchmark
    @Group("C6_readWriteContention")
    @GroupThreads(3)
    public void C6_read(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    @Benchmark
    @Group("C6_readWriteContention")
    @GroupThreads(1)
    public void C6_write(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        write(state, ctx, bh);
    }

    @Benchmark
    @Group("C10_readWriteContention16")
    @GroupThreads(15)
    public void C10_read(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        simple(state, ctx, bh);
    }

    @Benchmark
    @Group("C10_readWriteContention16")
    @GroupThreads(1)
    public void C10_write(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        write(state, ctx, bh);
    }

    // ------------------------------------------------------------------------
    // Shared bodies
    // ------------------------------------------------------------------------

    private static void simple(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        try {
            EvaluationResult<Boolean> result = state.evaluator.evaluateFlag(
                Boolean.class, "staticFlag", ctx.simpleContextJson);
            bh.consume(result.getValue());
            bh.consume(result.getVariant());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    private static void targeting(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        try {
            // Alternate matching and non-matching contexts
            EvaluationContext context = (ctx.counter++ % 2 == 0) ? ctx.matchingContext : ctx.nonMatchingContext;
            EvaluationResult<String> result = state.evaluator.evaluateFlag(
                String.class, "targetingFlag", context);
            bh.consume(result.getValue());
            bh.consume(result.getVariant());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    private static void mixed(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        String flagKey = MIXED_FLAG_KEYS[ctx.mixCounter++ % MIXED_FLAG_KEYS.length];
        if ("targetingFlag".equals(flagKey)) {
            targeting(state, ctx, bh);
            return;
        }
        try {
            EvaluationResult<Boolean> result = state.evaluator.evaluateFlag(
                Boolean.class, flagKey, ctx.simpleContextJson);
            bh.consume(result.getValue());
            bh.consume(result.getVariant());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    private static void write(SharedEvaluator state, ThreadContext ctx, Blackhole bh) {
        try {
            UpdateStateResult result = state.evaluator.updateState((ctx.counter++ % 2 == 0) ? CONFIG_ALT : CONFIG);
            bh.consume(result.isSuccess());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    public static void main(String[] args) throws Exception {
        org.openjdk.jmh.Main.main(args);
    }
}

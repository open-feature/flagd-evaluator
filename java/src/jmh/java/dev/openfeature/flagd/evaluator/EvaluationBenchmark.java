package dev.openfeature.flagd.evaluator;

import org.openjdk.jmh.annotations.*;
import org.openjdk.jmh.infra.Blackhole;

import java.util.concurrent.TimeUnit;

/**
 * JMH benchmarks for the disabled-flag (E10) and missing-flag (E11) paths.
 *
 * <p>E1-E7 (context size and targeting complexity) live in {@link ContextSizeBenchmark}.
 *
 * <p><b>Running the benchmarks:</b>
 * <pre>
 * ./mvnw clean package
 * java -jar target/benchmarks.jar EvaluationBenchmark
 *
 * # Run a specific scenario:
 * java -jar target/benchmarks.jar EvaluationBenchmark.E10_disabledFlag
 * </pre>
 */
@BenchmarkMode({Mode.Throughput, Mode.AverageTime})
@OutputTimeUnit(TimeUnit.MICROSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 3)
public class EvaluationBenchmark {

    // Disabled flag
    private static final String DISABLED_FLAG_CONFIG = "{\n" +
        "  \"flags\": {\n" +
        "    \"disabled-feature\": {\n" +
        "      \"state\": \"DISABLED\",\n" +
        "      \"defaultVariant\": \"off\",\n" +
        "      \"variants\": {\n" +
        "        \"on\": true,\n" +
        "        \"off\": false\n" +
        "      }\n" +
        "    }\n" +
        "  }\n" +
        "}";

    // Empty config for missing flag scenario
    private static final String EMPTY_FLAGS_CONFIG = "{\"flags\": {}}";

    // Empty context
    private static final String EMPTY_CONTEXT = "{}";

    // ========================================================================
    // E10: Disabled flag evaluation
    // ========================================================================

    @State(Scope.Benchmark)
    public static class DisabledFlagState {
        FlagEvaluator evaluator;

        @Setup(Level.Trial)
        public void setup() {
            try {
                evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
                UpdateStateResult result = evaluator.updateState(DISABLED_FLAG_CONFIG);
                if (!result.isSuccess()) {
                    throw new RuntimeException("Failed to update flag state: " + result.getError());
                }
            } catch (Exception e) {
                throw new RuntimeException("Failed to setup state", e);
            }
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            if (evaluator != null) {
                evaluator.close();
            }
        }
    }

    @Benchmark
    public void E10_disabledFlag(DisabledFlagState state, Blackhole bh) {
        try {
            EvaluationResult<Boolean> result = state.evaluator.evaluateFlag(
                Boolean.class, "disabled-feature", EMPTY_CONTEXT);
            bh.consume(result.getValue());
            bh.consume(result.getVariant());
            bh.consume(result.getReason());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    // ========================================================================
    // E11: Missing/nonexistent flag evaluation
    // ========================================================================

    @State(Scope.Benchmark)
    public static class MissingFlagState {
        FlagEvaluator evaluator;

        @Setup(Level.Trial)
        public void setup() {
            try {
                evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
                UpdateStateResult result = evaluator.updateState(EMPTY_FLAGS_CONFIG);
                if (!result.isSuccess()) {
                    throw new RuntimeException("Failed to update flag state: " + result.getError());
                }
            } catch (Exception e) {
                throw new RuntimeException("Failed to setup state", e);
            }
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            if (evaluator != null) {
                evaluator.close();
            }
        }
    }

    @Benchmark
    public void E11_missingFlag(MissingFlagState state, Blackhole bh) {
        try {
            EvaluationResult<Boolean> result = state.evaluator.evaluateFlag(
                Boolean.class, "nonexistent-flag", EMPTY_CONTEXT);
            bh.consume(result.getValue());
            bh.consume(result.getVariant());
            bh.consume(result.getReason());
        } catch (Exception e) {
            throw new RuntimeException("Benchmark failed", e);
        }
    }

    /**
     * Main method to run benchmarks standalone.
     */
    public static void main(String[] args) throws Exception {
        org.openjdk.jmh.Main.main(args);
    }
}

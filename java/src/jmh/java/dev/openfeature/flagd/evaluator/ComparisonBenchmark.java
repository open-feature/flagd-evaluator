package dev.openfeature.flagd.evaluator;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.flagd.evaluator.unified.UnifiedFixtures;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ProviderEvaluation;
import org.openjdk.jmh.annotations.Benchmark;
import org.openjdk.jmh.annotations.BenchmarkMode;
import org.openjdk.jmh.annotations.Fork;
import org.openjdk.jmh.annotations.Level;
import org.openjdk.jmh.annotations.Measurement;
import org.openjdk.jmh.annotations.Mode;
import org.openjdk.jmh.annotations.OutputTimeUnit;
import org.openjdk.jmh.annotations.Param;
import org.openjdk.jmh.annotations.Scope;
import org.openjdk.jmh.annotations.Setup;
import org.openjdk.jmh.annotations.State;
import org.openjdk.jmh.annotations.TearDown;
import org.openjdk.jmh.annotations.Threads;
import org.openjdk.jmh.annotations.Warmup;

import java.util.List;
import java.util.concurrent.TimeUnit;

/**
 * Unified cross-language comparison benchmark (see {@code benchmarks/shared/SPEC.md}):
 * this repo's WASM {@link FlagEvaluator} vs the published flagd-core
 * ({@code dev.openfeature.contrib.tools:flagd-core}).
 *
 * <p>Both implementations are driven through the common flagd-api
 * {@link Evaluator} interface — the exact calls the flagd in-process provider makes
 * ({@code resolveBooleanValue}/{@code resolveStringValue} for evaluation,
 * {@code setFlagsAndGetChangedKeys} for state updates). Contexts are
 * {@code LayeredEvaluationContext(api, EMPTY, invocation, EMPTY)}, built once in setup.
 * Every trial asserts the spec's expected values before measuring.
 *
 * <p>Scenarios U1–U7 and L1 are here; M1 (retained memory) runs in a fresh JVM per
 * implementation via {@code dev.openfeature.flagd.evaluator.unified.RetainedMemory}.
 * Use {@code benchmarks/run-java.sh} to run everything and produce the result JSON.
 *
 * <pre>
 * java -jar target/benchmarks.jar 'ComparisonBenchmark' -prof gc
 * java -jar target/benchmarks.jar 'ComparisonBenchmark.U[1-5]' -p impl=flagd-core
 * </pre>
 */
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.NANOSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 3)
public class ComparisonBenchmark {

    @State(Scope.Benchmark)
    public static class EvalState {
        @Param({UnifiedFixtures.IMPL_EVALUATOR, UnifiedFixtures.IMPL_EVALUATOR_CACHE, UnifiedFixtures.IMPL_FLAGD_CORE})
        public String impl;

        Evaluator evaluator;
        EvaluationContext empty;
        EvaluationContext small;
        EvaluationContext smallWithVersion;
        EvaluationContext large;

        @Setup(Level.Trial)
        public void setup() throws Exception {
            // Logs (and with -Dflagd.expectBackend enforces) the backend this fork runs on
            UnifiedFixtures.evaluatorBackend();
            evaluator = UnifiedFixtures.create(impl);
            evaluator.setFlagsAndGetChangedKeys(UnifiedFixtures.flagsJson());
            empty = UnifiedFixtures.emptyContext();
            small = UnifiedFixtures.smallContext();
            smallWithVersion = UnifiedFixtures.smallWithVersionContext();
            large = UnifiedFixtures.largeContext();
            UnifiedFixtures.assertExpected(impl, evaluator);
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            UnifiedFixtures.close(evaluator);
        }
    }

    @State(Scope.Benchmark)
    public static class LoadState {
        @Param({UnifiedFixtures.IMPL_EVALUATOR, UnifiedFixtures.IMPL_EVALUATOR_CACHE, UnifiedFixtures.IMPL_FLAGD_CORE})
        public String impl;

        Evaluator evaluator;
        String config;

        @Setup(Level.Trial)
        public void setup() throws Exception {
            config = UnifiedFixtures.generatedFlagsJson(1_000);
            UnifiedFixtures.evaluatorBackend();
            evaluator = UnifiedFixtures.create(impl);
            evaluator.setFlagsAndGetChangedKeys(config);
            if (!Boolean.TRUE.equals(evaluator.resolveBooleanValue("flag-0", false,
                    UnifiedFixtures.emptyContext()).getValue())
                    || !Boolean.TRUE.equals(evaluator.resolveBooleanValue("flag-999", false,
                    UnifiedFixtures.smallContext()).getValue())) {
                throw new AssertionError("[" + impl + "] L1: generated flags did not evaluate as expected");
            }
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            UnifiedFixtures.close(evaluator);
        }
    }

    // U1: simple-bool, EMPTY context
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<Boolean> U1_simple_bool_empty(EvalState s) {
        return s.evaluator.resolveBooleanValue("simple-bool", false, s.empty);
    }

    // U2: targeted-access, SMALL context
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<Boolean> U2_targeted_small(EvalState s) {
        return s.evaluator.resolveBooleanValue("targeted-access", false, s.small);
    }

    // U3: targeted-access, LARGE context
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<Boolean> U3_targeted_large(EvalState s) {
        return s.evaluator.resolveBooleanValue("targeted-access", false, s.large);
    }

    // U4: ab-test (fractional), SMALL context
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<String> U4_ab_test_small(EvalState s) {
        return s.evaluator.resolveStringValue("ab-test", "default", s.small);
    }

    // U5: semver-gate, SMALL + appVersion
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<Boolean> U5_semver_small(EvalState s) {
        return s.evaluator.resolveBooleanValue("semver-gate", false, s.smallWithVersion);
    }

    // U6: targeted-access, SMALL context, 4 threads on one shared instance
    @Benchmark
    @Threads(4)
    public ProviderEvaluation<Boolean> U6_targeted_small_4t(EvalState s) {
        return s.evaluator.resolveBooleanValue("targeted-access", false, s.small);
    }

    // U7: targeted-access, LARGE context, 16 threads on one shared instance
    @Benchmark
    @Threads(16)
    public ProviderEvaluation<Boolean> U7_targeted_large_16t(EvalState s) {
        return s.evaluator.resolveBooleanValue("targeted-access", false, s.large);
    }

    // L1: state update with 1,000 generated flags (provider path: setFlagsAndGetChangedKeys)
    @Benchmark
    @Threads(1)
    @OutputTimeUnit(TimeUnit.MILLISECONDS)
    public List<String> L1_load_1000_flags(LoadState s) throws Exception {
        return s.evaluator.setFlagsAndGetChangedKeys(s.config);
    }

    public static void main(String[] args) throws Exception {
        org.openjdk.jmh.Main.main(args);
    }
}

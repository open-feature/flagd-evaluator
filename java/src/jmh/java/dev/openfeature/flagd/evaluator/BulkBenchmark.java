package dev.openfeature.flagd.evaluator;

import dev.openfeature.flagd.evaluator.unified.UnifiedFixtures;
import dev.openfeature.sdk.EvaluationContext;
import org.openjdk.jmh.annotations.*;
import org.openjdk.jmh.infra.Blackhole;

import java.util.concurrent.TimeUnit;

/**
 * Bulk evaluation (OFREP bulk, {@code ResolveAll}): every flag of a configuration against one
 * context, per flag ({@code perFlag}: one pool checkout and WASM call per targeting flag) and in
 * one batch ({@code batch}: {@link FlagEvaluator#evaluateAll}). Serial is one thread, parallel
 * 16, oversubscribed 64.
 *
 * <pre>
 * ./mvnw -DskipTests package
 * java -jar target/benchmarks.jar BulkBenchmark -p flags=56,1006 -p impl=perFlag,batch
 * </pre>
 */
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.MICROSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 3)
public class BulkBenchmark {

    @State(Scope.Benchmark)
    public static class Shared {
        @Param({"56", "1006"})
        int flags;

        @Param({"perFlag", "batch"})
        String impl;

        FlagEvaluator evaluator;
        String[] keys;
        EvaluationContext context;

        @Setup(Level.Trial)
        public void setup() throws Exception {
            evaluator = FlagEvaluator.builder()
                    .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE).build();
            evaluator.updateState(UnifiedFixtures.generatedFlagsJson(flags));
            keys = evaluator.evaluateAll(UnifiedFixtures.smallContext()).keySet().toArray(new String[0]);
            context = UnifiedFixtures.smallContext();
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            evaluator.close();
        }

        void run(Blackhole bh) {
            if (impl.equals("batch")) {
                bh.consume(evaluator.evaluateAll(context));
                return;
            }
            for (String key : keys) {
                bh.consume(evaluator.evaluateFlag(Object.class, key, context));
            }
        }
    }

    @Benchmark
    @Threads(1)
    public void bulkSerial(Shared s, Blackhole bh) {
        s.run(bh);
    }

    @Benchmark
    @Threads(16)
    public void bulkParallel(Shared s, Blackhole bh) {
        s.run(bh);
    }

    @Benchmark
    @Threads(64)
    public void bulkOversubscribed(Shared s, Blackhole bh) {
        s.run(bh);
    }
}

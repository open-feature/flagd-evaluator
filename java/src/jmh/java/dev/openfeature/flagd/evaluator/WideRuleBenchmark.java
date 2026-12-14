package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.MutableContext;
import org.openjdk.jmh.annotations.*;

import java.util.concurrent.TimeUnit;

/**
 * A rule that reads 4,096 context keys, evaluated with a 2-key context (#343): filtering the
 * context should cost the context, not the rule. {@code first} matches the first branch of the
 * {@code if} chain, {@code last} the last one.
 *
 * <pre>
 * ./mvnw clean package -DskipTests
 * java -jar target/benchmarks.jar WideRuleBenchmark
 * </pre>
 */
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.MICROSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 2)
@State(Scope.Benchmark)
public class WideRuleBenchmark {

    static final int KEYS = 4096;

    /** One flag whose branch {@code i} matches when {@code k<i>} is {@code "v"} (as in #336). */
    static String wideConfig(int n) {
        StringBuilder sb = new StringBuilder(n * 40);
        sb.append("{\"flags\":{\"wide\":{\"state\":\"ENABLED\",\"variants\":{\"on\":true,\"off\":false},"
                + "\"defaultVariant\":\"off\",\"targeting\":{\"if\":[");
        for (int i = 0; i < n; i++) {
            sb.append("{\"==\":[{\"var\":\"k").append(i).append("\"},\"v\"]},\"on\",");
        }
        return sb.append("\"off\"]}}}}").toString();
    }

    FlagEvaluator evaluator;
    EvaluationContext first;
    EvaluationContext last;

    @Setup(Level.Trial)
    public void setup() {
        evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
        UpdateStateResult result = evaluator.updateState(wideConfig(KEYS));
        if (!result.isSuccess()) {
            throw new IllegalStateException(result.getError());
        }
        first = new MutableContext("user-1").add("k0", "v");
        last = new MutableContext("user-1").add("k" + (KEYS - 1), "v");
        for (EvaluationContext ctx : new EvaluationContext[] {first, last}) {
            if (!Boolean.TRUE.equals(evaluator.evaluateFlag(Boolean.class, "wide", ctx).getValue())) {
                throw new IllegalStateException("unexpected result");
            }
        }
    }

    @TearDown(Level.Trial)
    public void tearDown() throws Exception {
        evaluator.close();
    }

    @Benchmark
    public EvaluationResult<Boolean> first() {
        return evaluator.evaluateFlag(Boolean.class, "wide", first);
    }

    @Benchmark
    public EvaluationResult<Boolean> last() {
        return evaluator.evaluateFlag(Boolean.class, "wide", last);
    }
}

package dev.openfeature.flagd.evaluator;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.flagd.evaluator.unified.UnifiedFixtures;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.ImmutableStructure;
import dev.openfeature.sdk.LayeredEvaluationContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.TimeUnit;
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

/**
 * A realistic mixed context (#135): the flag reads scalars, a nested object path and an array;
 * the context also carries attributes the rule does not read. Benchmark-only, not a unified
 * scenario.
 */
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.NANOSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 2)
@Measurement(iterations = 5, time = 3)
public class MixedContextBenchmark {

    static final String FLAGS = "{\"flags\":{\"mixed\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\","
            + "\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"and\":["
            + "{\"in\":[{\"var\":\"region\"},[\"us-east\",\"eu-west\"]]},"
            + "{\"==\":[{\"var\":\"user.plan\"},\"pro\"]},"
            + "{\"in\":[\"beta\",{\"var\":\"groups\"}]},"
            + "{\"==\":[{\"var\":\"tier\"},\"premium\"]}]},\"on\",null]}}}}";

    @State(Scope.Benchmark)
    public static class MixedState {
        @Param({UnifiedFixtures.IMPL_EVALUATOR, UnifiedFixtures.IMPL_EVALUATOR_CACHE})
        public String impl;

        Evaluator evaluator;
        EvaluationContext mixed;

        @Setup(Level.Trial)
        public void setup() throws Exception {
            evaluator = UnifiedFixtures.create(impl);
            evaluator.setFlagsAndGetChangedKeys(FLAGS);
            Map<String, Value> user = new HashMap<>();
            user.put("id", new Value("u-8f3a2c"));
            user.put("email", new Value("jane.doe@example.com"));
            user.put("plan", new Value("pro"));
            user.put("name", new Value("Jane Doe"));
            user.put("createdAt", new Value("2024-03-01T12:00:00Z"));
            user.put("verified", new Value(true));
            user.put("logins", new Value(42));
            Map<String, Value> attrs = new HashMap<>();
            attrs.put("tier", new Value("premium"));
            attrs.put("role", new Value("admin"));
            attrs.put("region", new Value("us-east"));
            attrs.put("score", new Value(85));
            attrs.put("country", new Value("US"));
            attrs.put("appVersion", new Value("2.4.1"));
            attrs.put("locale", new Value("en-US"));
            attrs.put("deviceId", new Value("d-77aa"));
            attrs.put("user", new Value(new ImmutableStructure(user)));
            attrs.put("groups", new Value(List.of(new Value("staff"), new Value("eu"), new Value("beta"),
                    new Value("early-access"), new Value("admins"))));
            mixed = new LayeredEvaluationContext(UnifiedFixtures.apiContext(), ImmutableContext.EMPTY,
                    new ImmutableContext("user-123", attrs), ImmutableContext.EMPTY);
            ProviderEvaluation<Boolean> r = evaluator.resolveBooleanValue("mixed", false, mixed);
            if (!Boolean.TRUE.equals(r.getValue()) || r.getErrorCode() != null) {
                throw new AssertionError("[" + impl + "] mixed: " + UnifiedFixtures.describe(r));
            }
        }

        @TearDown(Level.Trial)
        public void tearDown() {
            UnifiedFixtures.close(evaluator);
        }
    }

    // H: mixed flag, mixed context (scalars, nested user, groups array, unread attributes)
    @Benchmark
    @Threads(1)
    public ProviderEvaluation<Boolean> H_mixed(MixedState s) {
        return s.evaluator.resolveBooleanValue("mixed", false, s.mixed);
    }
}

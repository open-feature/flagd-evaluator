package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.SerializationFeature;
import dev.openfeature.contrib.tools.flagd.api.FlagStoreException;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.TreeMap;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.Test;

/**
 * Compile-cache mode ({@link FlagEvaluator.Builder#compileCache(boolean)}, the default) must behave
 * exactly like stateful mode. Mirrors the .NET {@code CompileCacheTests} and Go
 * {@code TestCompileCacheMatchesStateful}.
 */
class CompileCacheTest {

    private static final String CONFIG = "{\n"
            + "  \"$evaluators\": {\"isAdmin\": {\"==\": [{\"var\": \"role\"}, \"admin\"]}},\n"
            + "  \"metadata\": {\"flagSetId\": \"set-1\"},\n"
            + "  \"flags\": {\n"
            + "    \"simple\": {\"state\": \"ENABLED\", \"defaultVariant\": \"on\", \"variants\": {\"on\": true, \"off\": false}},\n"
            + "    \"off\": {\"state\": \"DISABLED\", \"defaultVariant\": \"on\", \"variants\": {\"on\": true}},\n"
            + "    \"const\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": \"A\", \"b\": \"B\"},\n"
            + "      \"targeting\": {\"if\": [{\"==\": [1, 1]}, \"b\", \"a\"]}},\n"
            + "    \"single-bucket\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": \"A\", \"b\": \"B\"},\n"
            + "      \"targeting\": {\"fractional\": [[\"b\", 100]]}},\n"
            + "    \"targeted\": {\"state\": \"ENABLED\", \"defaultVariant\": \"denied\", \"variants\": {\"denied\": false, \"granted\": true},\n"
            + "      \"targeting\": {\"if\": [{\"$ref\": \"isAdmin\"}, \"granted\", null]}},\n"
            + "    \"ab\": {\"state\": \"ENABLED\", \"defaultVariant\": \"control\", \"variants\": {\"control\": \"c\", \"treatment\": \"t\"},\n"
            + "      \"targeting\": {\"fractional\": [{\"cat\": [{\"var\": \"$flagd.flagKey\"}, {\"var\": \"targetingKey\"}]}, [\"control\", 50], [\"treatment\", 50]]}},\n"
            + "    \"meta\": {\"state\": \"ENABLED\", \"defaultVariant\": \"x\", \"variants\": {\"x\": 1, \"y\": 2},\n"
            + "      \"metadata\": {\"owner\": \"team-a\"},\n"
            + "      \"targeting\": {\"if\": [{\">\": [{\"var\": \"score\"}, 50]}, \"y\", null]}}\n"
            + "  }\n"
            + "}";

    // "targeted" now defaults to granted for non-admins; "off" is removed.
    private static final String NEXT_CONFIG = CONFIG
            .replace("\"granted\", null", "\"denied\", \"granted\"")
            .replace("\"off\": {\"state\": \"DISABLED\", \"defaultVariant\": \"on\", \"variants\": {\"on\": true}},", "");

    private static final List<String> KEYS =
            Arrays.asList("simple", "off", "const", "single-bucket", "targeted", "ab", "meta", "missing");
    private static final List<String> TARGETING_KEYS = Arrays.asList("single-bucket", "targeted", "ab", "meta");

    private static final EvaluationContext[] CONTEXTS = {
        context("u1", "role", new Value("admin"), "score", new Value(90)),
        context("u2", "role", new Value("user"), "score", new Value(10)),
        new ImmutableContext(),
    };

    private static final ObjectMapper CANONICAL = new ObjectMapper()
            .configure(SerializationFeature.ORDER_MAP_ENTRIES_BY_KEYS, true);

    private final FlagEvaluator stateful = create(false, 2, 0, true);
    private final FlagEvaluator cached = create(true, 2, 0, true);

    @AfterEach
    void tearDown() {
        stateful.close();
        cached.close();
    }

    private static FlagEvaluator create(boolean cache, int poolSize, int limit, boolean permissive) {
        return FlagEvaluator.builder()
                .validationMode(permissive ? FlagEvaluator.ValidationMode.PERMISSIVE : FlagEvaluator.ValidationMode.STRICT)
                .poolMin(poolSize).poolMax(poolSize)
                .compileCache(cache)
                .compileCacheLimit(limit)
                .build();
    }

    private static EvaluationContext context(String targetingKey, String k1, Value v1, String k2, Value v2) {
        Map<String, Value> attrs = new HashMap<>();
        attrs.put(k1, v1);
        attrs.put(k2, v2);
        return new ImmutableContext(targetingKey, attrs);
    }

    /** JSON of a result with object keys sorted, for order-insensitive deep comparison. */
    private static String canonical(EvaluationResult<?> r) throws Exception {
        Map<String, Object> m = new TreeMap<>();
        m.put("value", r.getValue() instanceof Value ? ((Value) r.getValue()).asObject() : r.getValue());
        m.put("variant", r.getVariant());
        m.put("reason", r.getReason());
        m.put("errorCode", r.getErrorCode());
        m.put("errorMessage", r.getErrorMessage());
        m.put("flagMetadata", r.getFlagMetadata() == null ? null : r.getFlagMetadata().asUnmodifiableMap());
        return CANONICAL.writeValueAsString(m);
    }

    private void assertAllEqual() throws Exception {
        for (String key : KEYS) {
            for (EvaluationContext ctx : CONTEXTS) {
                for (int i = 0; i < 3; i++) { // miss, then hits on either instance
                    for (Class<?> type : Arrays.asList(Object.class, Boolean.class, String.class, Value.class)) {
                        String a = canonical(stateful.evaluateFlag(type, key, ctx));
                        String b = canonical(cached.evaluateFlag(type, key, ctx));
                        assertThat(b).as("flag %s, type %s, context %s", key, type.getSimpleName(), ctx.asMap())
                                .isEqualTo(a);
                    }
                }
            }
        }
    }

    private static List<String> sorted(List<String> keys) {
        List<String> copy = new ArrayList<>(keys);
        copy.sort(null);
        return copy;
    }

    @Test
    void aDefaultEvaluatorUsesTheCompileCache() throws Exception {
        String config = "{\"flags\":{\"t\":{\"state\":\"ENABLED\",\"defaultVariant\":\"a\","
                + "\"variants\":{\"a\":\"A\",\"b\":\"B\"},"
                + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},1]},\"b\",null]}}}}";
        EvaluationContext ctx = new ImmutableContext("u", Map.of("k", new Value(1)));
        try (FlagEvaluator byConstructor = new FlagEvaluator();
             FlagEvaluator byBuilder = FlagEvaluator.builder().poolMin(1).poolMax(1).build()) {
            for (FlagEvaluator evaluator : List.of(byConstructor, byBuilder)) {
                evaluator.updateState(config);
                assertThat(evaluator.evaluateFlag(String.class, "t", ctx).getValue()).isEqualTo("B");
                // Only compile-cache mode compiles the targeting flag into an instance's cache.
                assertThat(evaluator.compileCacheCount()).isEqualTo(1);
            }
        }
        stateful.updateState(config);
        assertThat(stateful.evaluateFlag(String.class, "t", ctx).getValue()).isEqualTo("B");
        assertThat(stateful.compileCacheCount()).isZero();
    }

    @Test
    void matchesStateful() throws Exception {
        UpdateStateResult r1 = stateful.updateState(CONFIG);
        UpdateStateResult r2 = cached.updateState(CONFIG);
        assertThat(r1.isSuccess()).isTrue();
        assertThat(r2.isSuccess()).isTrue();
        assertThat(r2.getChangedFlags()).containsExactlyElementsOf(sorted(r1.getChangedFlags()));
        assertThat(r2.getChangedFlags()).hasSize(7);
        assertThat(cached.getFlagSetMetadata()).isEqualTo(stateful.getFlagSetMetadata());

        assertAllEqual();

        // Changed flags across updates: "targeted" changed, "off" removed.
        r1 = stateful.updateState(NEXT_CONFIG);
        r2 = cached.updateState(NEXT_CONFIG);
        assertThat(r2.getChangedFlags()).containsExactlyElementsOf(sorted(r1.getChangedFlags()));
        assertThat(r2.getChangedFlags()).containsExactly("off", "targeted");

        assertAllEqual();
        assertThat(cached.evaluateFlag(Boolean.class, "targeted", CONTEXTS[1]).getVariant()).isEqualTo("granted");
    }

    @Test
    void matchesStatefulWithJsonContexts() throws Exception {
        stateful.updateState(CONFIG);
        cached.updateState(CONFIG);
        for (String key : KEYS) {
            for (String ctx : Arrays.asList(null, "", "{\"role\":\"admin\",\"targetingKey\":\"u1\",\"score\":90}",
                    "{\"role\":\"user\",\"score\":10}")) {
                for (int i = 0; i < 3; i++) {
                    assertThat(canonical(cached.evaluateFlag(Object.class, key, ctx)))
                            .as("flag %s, context %s", key, ctx)
                            .isEqualTo(canonical(stateful.evaluateFlag(Object.class, key, ctx)));
                }
            }
        }
    }

    @Test
    void matchesStatefulThroughTheEvaluatorInterface() throws Exception {
        stateful.setFlags(CONFIG);
        cached.setFlags(CONFIG);
        for (String key : KEYS) {
            for (EvaluationContext ctx : CONTEXTS) {
                ProviderEvaluation<Boolean> a = stateful.resolveBooleanValue(key, false, ctx);
                ProviderEvaluation<Boolean> b = cached.resolveBooleanValue(key, false, ctx);
                assertThat(b).usingRecursiveComparison().as("flag %s", key).isEqualTo(a);
                ProviderEvaluation<String> c = stateful.resolveStringValue(key, "d", ctx);
                ProviderEvaluation<String> d = cached.resolveStringValue(key, "d", ctx);
                assertThat(d).usingRecursiveComparison().as("flag %s", key).isEqualTo(c);
            }
        }
    }

    @Test
    void unchangedConfigReportsNoChangedFlags() throws Exception {
        stateful.updateState(CONFIG);
        cached.updateState(CONFIG);
        assertThat(stateful.updateState(CONFIG).getChangedFlags()).isEmpty();
        assertThat(cached.updateState(CONFIG).getChangedFlags()).isEmpty();
    }

    @Test
    void constantFoldingPreEvaluatesContextIndependentRules() throws Exception {
        cached.updateState(CONFIG);
        Map<String, EvaluationResult<Object>> pre = cached.preEvaluatedFlags();
        assertThat(pre).containsKeys("const", "simple", "off");
        assertThat(pre.get("const").getVariant()).isEqualTo("b");
        // A single-bucket fractional depends on the targeting key: never folded.
        assertThat(pre).doesNotContainKey("single-bucket");

        // Folded flags are served by the host without compiling anything.
        assertThat(cached.evaluateFlag(String.class, "const", CONTEXTS[0]).getValue()).isEqualTo("B");
        assertThat(cached.compileCacheCount()).isZero();
    }

    @Test
    void flagNotFoundCarriesFlagSetMetadata() throws Exception {
        stateful.updateState(CONFIG);
        cached.updateState(CONFIG);
        EvaluationResult<Object> a = stateful.evaluateFlag(Object.class, "missing", CONTEXTS[0]);
        EvaluationResult<Object> b = cached.evaluateFlag(Object.class, "missing", CONTEXTS[0]);

        assertThat(b.getReason()).isEqualTo("ERROR");
        assertThat(b.getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
        assertThat(b.getErrorMessage()).isEqualTo("Flag 'missing' not found in configuration");
        assertThat(b.getFlagMetadata().getString("flagSetId")).isEqualTo("set-1");
        assertThat(canonical(b)).isEqualTo(canonical(a));
        assertThat(cached.compileCacheCount()).isZero();
    }

    @Test
    void beforeFirstUpdateMatchesStateful() throws Exception {
        for (EvaluationContext ctx : CONTEXTS) {
            assertThat(canonical(cached.evaluateFlag(Object.class, "any", ctx)))
                    .isEqualTo(canonical(stateful.evaluateFlag(Object.class, "any", ctx)));
        }
        assertThat(canonical(cached.evaluateFlag(Object.class, "any", "{}")))
                .isEqualTo(canonical(stateful.evaluateFlag(Object.class, "any", "{}")));
        assertThat(cached.getFlagSetMetadata()).isEqualTo(stateful.getFlagSetMetadata());
    }

    @Test
    void missesCompileOnEveryInstanceThenHit() throws Exception {
        stateful.updateState(CONFIG);
        cached.updateState(CONFIG);
        assertThat(cached.getPoolSize()).isEqualTo(2);

        // Each of the 2 instances misses once per targeting flag and compiles it.
        cached.evaluateOnEveryInstance(TARGETING_KEYS, CONTEXTS[0]);
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());

        // Everything after that is a hit on whichever instance serves it: nothing new compiles.
        assertAllEqual();
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());
    }

    @Test
    void updateRecompilesOnlyTheChangedFlags() throws Exception {
        stateful.updateState(CONFIG);
        cached.updateState(CONFIG);
        cached.evaluateOnEveryInstance(TARGETING_KEYS, CONTEXTS[0]);
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());

        stateful.updateState(NEXT_CONFIG);
        cached.updateState(NEXT_CONFIG);
        // The instances keep their compile caches across the update (#329) ...
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());

        // ... each forgets the old definition of the changed flag on its next use and compiles
        // the new one; the unchanged flags stay compiled.
        cached.evaluateOnEveryInstance(List.of("targeted"), CONTEXTS[1]);
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());
        cached.evaluateOnEveryInstance(TARGETING_KEYS, CONTEXTS[1]);
        assertThat(cached.compileCacheCount()).isEqualTo(2 * TARGETING_KEYS.size());
        assertThat(cached.evaluateFlag(Boolean.class, "targeted", CONTEXTS[1]).getVariant()).isEqualTo("granted");
        assertAllEqual();
    }

    @Test
    void compileCacheLimitBoundsEachInstance() throws Exception {
        try (FlagEvaluator limited = create(true, 1, 2, true)) {
            limited.updateState(CONFIG);
            limited.evaluateOnEveryInstance(TARGETING_KEYS, CONTEXTS[0]);
            assertThat(limited.compileCacheCount()).isLessThanOrEqualTo(2);

            stateful.updateState(CONFIG);
            for (int round = 0; round < 3; round++) {
                for (String key : TARGETING_KEYS) {
                    assertThat(canonical(limited.evaluateFlag(Object.class, key, CONTEXTS[0])))
                            .isEqualTo(canonical(stateful.evaluateFlag(Object.class, key, CONTEXTS[0])));
                    assertThat(limited.compileCacheCount()).isLessThanOrEqualTo(2);
                }
            }
        }
        assertThatThrownBy(() -> create(true, 1, -1, true)).isInstanceOf(IllegalArgumentException.class);
    }

    /**
     * {@code n} flags whose rule is a 300-item list: one rule text for all of them, or a different
     * one of the same length per flag.
     */
    private static String listRules(int n, boolean distinct) {
        List<String> flags = new ArrayList<>();
        for (int i = 0; i < n; i++) {
            int start = distinct ? 10000 + 1000 * i : 10000;
            StringBuilder list = new StringBuilder();
            for (int j = 0; j < 300; j++) {
                list.append(j > 0 ? "," : "").append(start + j);
            }
            flags.add("\"f" + i + "\": {\"state\": \"ENABLED\", \"defaultVariant\": \"off\","
                    + " \"variants\": {\"on\": true, \"off\": false},"
                    + " \"targeting\": {\"if\": [{\"in\": [{\"var\": \"n\"}, [" + list + "]]}, \"on\", \"off\"]}}");
        }
        return "{\"flags\": {" + String.join(",", flags) + "}}";
    }

    private static FlagEvaluator withBytes(long bytes) {
        return FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1)
                .compileCache(true)
                .compileCacheBytes(bytes)
                .build();
    }

    private static EvaluationContext n(int n) {
        return new ImmutableContext(Map.of("n", new Value(n)));
    }

    @Test
    void flagsWithTheSameRuleShareItsCompiledBytes() throws Exception {
        long single;
        try (FlagEvaluator one = withBytes(0)) {
            one.updateState(listRules(1, false));
            one.evaluateFlag(Object.class, "f0", n(0));
            single = one.compileCacheBytes();
        }
        assertThat(single).isPositive();
        try (FlagEvaluator shared = withBytes(0)) {
            shared.updateState(listRules(20, false));
            for (int i = 0; i < 20; i++) {
                assertThat(shared.evaluateFlag(Object.class, "f" + i, n(10005)).getVariant()).isEqualTo("on");
            }
            assertThat(shared.compileCacheCount()).isEqualTo(20);
            // 20 flags, one rule: well under 2 single flags' worth.
            assertThat(shared.compileCacheBytes()).isLessThan(2 * single);
        }
    }

    @Test
    void compileCacheBytesBoundsEachInstance() throws Exception {
        long one;
        try (FlagEvaluator probe = withBytes(0)) {
            probe.updateState(listRules(1, true));
            probe.evaluateFlag(Object.class, "f0", n(0));
            one = probe.compileCacheBytes();
        }
        String config = listRules(10, true);
        try (FlagEvaluator limited = withBytes(3 * one)) {
            limited.updateState(config);
            stateful.updateState(config);
            for (int round = 0; round < 2; round++) {
                for (int i = 0; i < 10; i++) {
                    EvaluationContext ctx = n(10000 + 1000 * i + round);
                    assertThat(canonical(limited.evaluateFlag(Object.class, "f" + i, ctx)))
                            .isEqualTo(canonical(stateful.evaluateFlag(Object.class, "f" + i, ctx)));
                    // At most the budget plus the flag that reached it.
                    assertThat(limited.compileCacheBytes()).isLessThanOrEqualTo(4 * one);
                }
                Map<String, EvaluationResult<Object>> all = limited.evaluateAll(n(13001));
                assertThat(all.get("f3").getVariant()).isEqualTo("on");
                assertThat(limited.compileCacheBytes()).isLessThanOrEqualTo(4 * one);
            }
        }
        assertThatThrownBy(() -> withBytes(-1)).isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void failedUpdateKeepsPreviousState() throws Exception {
        String valid = "{\"flags\": {\"targeted\": {\"state\": \"ENABLED\", \"defaultVariant\": \"denied\","
                + " \"variants\": {\"denied\": false, \"granted\": true},"
                + " \"targeting\": {\"if\": [{\"==\": [{\"var\": \"role\"}, \"admin\"]}, \"granted\", \"denied\"]}}}}";
        try (FlagEvaluator strict = create(true, 2, 0, false)) {
            assertThat(strict.updateState(valid).isSuccess()).isTrue();
            assertThat(strict.evaluateFlag(Boolean.class, "targeted", CONTEXTS[0]).getVariant()).isEqualTo("granted");

            String bad = "{\"flags\": {\"x\": {\"state\": \"NOPE\"}}}";
            // A rejected configuration is a result, not an exception.
            UpdateStateResult rejected = strict.updateState(bad);
            assertThat(rejected.isSuccess()).isFalse();
            assertThat(rejected.getError()).contains("x");
            assertThat(rejected.getChangedFlags()).isEmpty();
            assertThatThrownBy(() -> strict.setFlags(bad)).isInstanceOf(FlagStoreException.class);

            assertThat(strict.evaluateFlag(Boolean.class, "targeted", CONTEXTS[0]).getVariant()).isEqualTo("granted");
            assertThat(strict.evaluateFlag(Object.class, "x", CONTEXTS[0]).getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
            // The next good update still diffs against the last good state.
            assertThat(strict.updateState(valid).getChangedFlags()).isEmpty();
        }
    }

    @Test
    void concurrentEvaluationsDuringUpdatesNeverMix() throws Exception {
        try (FlagEvaluator ev = create(true, 4, 0, true)) {
            ev.updateState(CONFIG);
            AtomicBoolean stop = new AtomicBoolean();
            AtomicInteger errors = new AtomicInteger();
            AtomicInteger evaluations = new AtomicInteger();
            AtomicReference<String> firstError = new AtomicReference<>();
            ExecutorService executor = Executors.newFixedThreadPool(8);
            try {
                List<Future<?>> workers = new ArrayList<>();
                for (int t = 0; t < 8; t++) {
                    final int thread = t;
                    workers.add(executor.submit(() -> {
                        EvaluationContext ctx = CONTEXTS[thread % 3];
                        while (!stop.get()) {
                            for (String key : KEYS) {
                                EvaluationResult<Object> r = ev.evaluateFlag(Object.class, key, ctx);
                                evaluations.incrementAndGet();
                                boolean ok;
                                switch (key) {
                                    case "missing":
                                        ok = "FLAG_NOT_FOUND".equals(r.getErrorCode());
                                        break;
                                    case "off": // removed by NEXT_CONFIG: either still there or not found
                                        ok = "DISABLED".equals(r.getReason())
                                                || ("ERROR".equals(r.getReason()) && "FLAG_NOT_FOUND".equals(r.getErrorCode()));
                                        break;
                                    case "targeted": // either definition, but never a mix
                                        ok = ("granted".equals(r.getVariant()) && Boolean.TRUE.equals(r.getValue()))
                                                || ("denied".equals(r.getVariant()) && Boolean.FALSE.equals(r.getValue()));
                                        break;
                                    default:
                                        ok = !r.isError();
                                        break;
                                }
                                if (!ok && errors.incrementAndGet() == 1) {
                                    firstError.set(key + " t" + thread + ": " + r);
                                }
                            }
                        }
                    }));
                }
                for (int i = 0; i < 20; i++) {
                    assertThat(ev.updateState(i % 2 == 0 ? NEXT_CONFIG : CONFIG).isSuccess()).isTrue();
                    Thread.sleep(5);
                }
                stop.set(true);
                for (Future<?> f : workers) {
                    f.get(30, TimeUnit.SECONDS);
                }
            } finally {
                executor.shutdownNow();
            }
            assertThat(errors.get()).as(firstError.get()).isZero();
            assertThat(evaluations.get()).isPositive();
        }
    }
}

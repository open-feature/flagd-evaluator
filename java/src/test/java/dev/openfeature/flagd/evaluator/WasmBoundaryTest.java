package dev.openfeature.flagd.evaluator;

import dev.openfeature.flagd.evaluator.jackson.EvaluationContextSerializer;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.LayeredEvaluationContext;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.MutableStructure;
import dev.openfeature.sdk.Value;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

/**
 * The host side of the WASM boundary: the hand-written context writer, the reusable per-instance
 * buffers, the string-caching result decoder and the instance pool.
 */
class WasmBoundaryTest {

    private static final String CONFIG = "{\"flags\": {"
            + "\"echo\": {\"state\": \"ENABLED\", \"defaultVariant\": \"miss\","
            + "  \"variants\": {\"hit\": \"hit\", \"miss\": \"miss\"},"
            + "  \"targeting\": {\"if\": [{\"==\": [{\"var\": \"user\"}, {\"var\": \"targetingKey\"}]}, \"hit\", null]}},"
            + "\"big\": {\"state\": \"ENABLED\", \"defaultVariant\": \"off\","
            + "  \"variants\": {\"on\": true, \"off\": false},"
            + "  \"targeting\": {\"if\": [{\"==\": [{\"var\": \"blob\"}, \"x\"]}, \"on\", null]}}"
            + "}}";

    // ── context writer ────────────────────────────────────────────

    private static String written(EvaluationContext ctx, Set<String> requiredKeys) {
        ContextWriter w = new ContextWriter(16);
        int len = w.write(new ContextWriter.Plan(requiredKeys), ctx);
        return new String(w.buffer(), 0, len, StandardCharsets.UTF_8);
    }

    private static String jackson(EvaluationContext ctx, Set<String> requiredKeys) throws Exception {
        String json = EvaluationContextSerializer.serializeFiltered(ctx, requiredKeys);
        return "{}".equals(json) ? "" : json; // the writer sends no document for none
    }

    private static Set<String> keys(String... keys) {
        return new LinkedHashSet<>(Arrays.asList(keys));
    }

    @Test
    void writesTheSameDocumentAsJacksonForEveryValueType() throws Exception {
        MutableStructure nested = new MutableStructure();
        nested.add("deep", new Value(List.of(new Value(1), new Value("two"), new Value(true), new Value())));
        nested.add("pi", 3.14);
        MutableContext ctx = new MutableContext("user-1");
        ctx.add("str", "plain");
        ctx.add("escapes", "q\"b\\s/ n\n r\r t\t b\b f\f ctl\u0001\u001f del\u007f");
        ctx.add("unicode", "é ü € 日本 😀");
        ctx.add("int", 42);
        ctx.add("neg", -7);
        ctx.add("big", 1e20);
        ctx.add("frac", 0.1);
        ctx.add("tiny", 1.5e-7);
        ctx.add("nan", Double.NaN);
        ctx.add("inf", Double.POSITIVE_INFINITY);
        ctx.add("ninf", Double.NEGATIVE_INFINITY);
        ctx.add("yes", true);
        ctx.add("no", false);
        ctx.add("list", List.of(new Value("a"), new Value(2)));
        ctx.add("obj", nested);
        ctx.add("emptyObj", new MutableStructure());
        ctx.add("emptyList", new ArrayList<Value>());
        Set<String> required = keys("str", "escapes", "unicode", "int", "neg", "big", "frac", "tiny", "nan",
                "inf", "ninf", "yes", "no", "list", "obj", "emptyObj", "emptyList", "absent", "$flagd.flagKey");

        // Same document. Jackson escapes characters outside the BMP (\uD83D\uDE00) where the
        // writer emits their UTF-8 bytes, so compare parsed, then byte for byte without them.
        assertThat(FlagEvaluator.OBJECT_MAPPER.readTree(written(ctx, required)))
                .isEqualTo(FlagEvaluator.OBJECT_MAPPER.readTree(jackson(ctx, required)));
        ctx.add("unicode", "é ü € 日本");
        assertThat(written(ctx, required)).isEqualTo(jackson(ctx, required));
    }

    @Test
    void handlesTargetingKeyLikeTheJacksonPath() throws Exception {
        MutableContext withKey = new MutableContext("user-1");
        withKey.add("role", "admin");
        EvaluationContext noKey = new ImmutableContext(Map.of("role", new Value("admin")));
        EvaluationContext layered = new LayeredEvaluationContext(
                new ImmutableContext(Map.of("env", new Value("prod"))), ImmutableContext.EMPTY,
                new ImmutableContext("user-9", Map.of("role", new Value("admin"))), ImmutableContext.EMPTY);

        for (EvaluationContext ctx : List.of(withKey, noKey, layered, ImmutableContext.EMPTY)) {
            for (Set<String> required : List.of(keys("role"), keys("role", "targetingKey"),
                    keys("targetingKey"), keys("env", "role", "targetingKey"), keys())) {
                assertThat(written(ctx, required)).as("%s %s", ctx, required).isEqualTo(jackson(ctx, required));
            }
        }
    }

    @Test
    void fullContextWritesTheTargetingKeyLikeTheFilteredPath() throws Exception {
        // A non-string targetingKey attribute: getTargetingKey() is null. Both paths send the
        // attribute as it is; neither invents "" (the module adds no default targetingKey, #280).
        MutableContext numeric = new MutableContext();
        numeric.add("targetingKey", 42);
        numeric.add("role", "admin");
        MutableContext withKey = new MutableContext("user-1");
        withKey.add("role", "admin");
        EvaluationContext noKey = new ImmutableContext(Map.of("role", new Value("admin")));
        for (EvaluationContext ctx : List.of(numeric, withKey, noKey)) {
            ContextWriter w = new ContextWriter(16);
            int len = w.writeFull(ctx);
            com.fasterxml.jackson.databind.JsonNode full =
                    FlagEvaluator.OBJECT_MAPPER.readTree(new String(w.buffer(), 0, len, StandardCharsets.UTF_8));
            com.fasterxml.jackson.databind.JsonNode filtered =
                    FlagEvaluator.OBJECT_MAPPER.readTree(written(ctx, keys("role", "targetingKey")));
            assertThat(full).as("%s", ctx).isEqualTo(filtered);
        }
        ContextWriter w = new ContextWriter(16);
        int len = w.writeFull(numeric);
        assertThat(new String(w.buffer(), 0, len, StandardCharsets.UTF_8)).contains("\"targetingKey\":42");
        len = w.writeFull(noKey);
        assertThat(new String(w.buffer(), 0, len, StandardCharsets.UTF_8)).doesNotContain("targetingKey");
    }

    /**
     * The context walk (#343) writes the plan walk's bytes for the same input, and both equal the
     * Jackson reference: the plan's order, targetingKey from the attribute or from the context.
     */
    @Test
    void contextWalkWritesThePlanWalksBytes() throws Exception {
        Set<String> wide = new LinkedHashSet<>();
        for (int i = 63; i >= 0; i--) {
            wide.add("k" + i); // not sorted: the plan's order is the set's
        }
        wide.add("targetingKey");
        ContextWriter.Plan plan = new ContextWriter.Plan(wide);
        assertThat(plan.byKey).isNotNull();
        assertThat(new ContextWriter.Plan(keys("a", "b", "c")).byKey).isNull();

        MutableContext large = new MutableContext("u");
        for (int i = 0; i < 100; i++) {
            large.add("k" + i, i);
        }
        List<EvaluationContext> contexts = List.of(
                new MutableContext(),
                new MutableContext("u").add("k0", "v"),
                new MutableContext().add("k1", 1).add("k50", "x").add("k7", true).add("k63", (String) null),
                new ImmutableContext("tk", Map.of("k5", new Value(5), "other", new Value("o"))),
                new ImmutableContext(Map.of("targetingKey", new Value("attr"), "k9", new Value(9))),
                new LayeredEvaluationContext(
                        new ImmutableContext(Map.of("k3", new Value("api"))), ImmutableContext.EMPTY,
                        new ImmutableContext("user-9", Map.of("k2", new Value("inv"))), ImmutableContext.EMPTY),
                large);
        for (EvaluationContext ctx : contexts) {
            ContextWriter w = new ContextWriter(16);
            int n = w.writePlanWalk(plan, ctx); // the buffer may grow: read it after writing
            String planWalk = new String(w.buffer(), 0, n, StandardCharsets.UTF_8);
            n = w.writeContextWalk(plan, ctx, ctx.keySet());
            String contextWalk = new String(w.buffer(), 0, n, StandardCharsets.UTF_8);
            assertThat(contextWalk).as("%s", ctx.asMap()).isEqualTo(planWalk);
            assertThat(written(ctx, wide)).as("%s", ctx.asMap()).isEqualTo(planWalk).isEqualTo(jackson(ctx, wide));
        }
    }

    /** The gate: small SDK contexts of large plans; layered ones only for very large plans. */
    @Test
    void contextWalkGate() {
        Set<String> wide = new LinkedHashSet<>();
        for (int i = 0; i < 64; i++) {
            wide.add("k" + i);
        }
        ContextWriter.Plan plan = new ContextWriter.Plan(wide);
        // 64 keys: 7 comparisons a context key, so up to 9 context keys.
        assertThat(plan.walkContext(9)).isTrue();
        assertThat(plan.walkContext(10)).isFalse();
        EvaluationContext small = new MutableContext("u").add("k1", 1);
        EvaluationContext layered = new LayeredEvaluationContext(small, null, null, null);
        assertThat(ContextWriter.contextWalkKeys(plan, small)).containsExactlyInAnyOrder("targetingKey", "k1");
        assertThat(ContextWriter.contextWalkKeys(plan, layered)).isNull();
        Set<String> huge = new LinkedHashSet<>();
        for (int i = 0; i < ContextWriter.MIN_WALK_PLAN_LAYERED; i++) {
            huge.add("k" + i);
        }
        assertThat(ContextWriter.contextWalkKeys(new ContextWriter.Plan(huge), layered)).isNotNull();
        MutableContext ten = new MutableContext();
        for (int i = 0; i < 10; i++) {
            ten.add("k" + i, i);
        }
        assertThat(ContextWriter.contextWalkKeys(plan, ten)).isNull();
    }

    @Test
    void escapesKeyNames() throws Exception {
        MutableContext ctx = new MutableContext("u");
        ctx.add("we\"ird\\key", "v");
        ContextWriter w = new ContextWriter(16);
        int len = w.write(new ContextWriter.Plan(keys("we\"ird\\key")), ctx);
        String json = new String(w.buffer(), 0, len, StandardCharsets.UTF_8);
        assertThat(json).isEqualTo(EvaluationContextSerializer.serializeFiltered(ctx, keys("we\"ird\\key")));
        FlagEvaluator.OBJECT_MAPPER.readTree(json); // valid JSON
    }

    @Test
    void writesUnpairedSurrogatesAsReplacementCharacter() throws Exception {
        MutableContext ctx = new MutableContext("u");
        ctx.add("s", "a\uD800b\uDC00c");
        String json = written(ctx, keys("s"));
        assertThat(FlagEvaluator.OBJECT_MAPPER.readTree(json).get("s").asText()).isEqualTo("a�b�c");
    }

    @Test
    void growsTheBufferAndReusesIt() {
        MutableContext ctx = new MutableContext("u");
        ctx.add("blob", "x".repeat(10_000));
        ContextWriter w = new ContextWriter(16);
        ContextWriter.Plan plan = new ContextWriter.Plan(keys("blob"));
        int big = w.write(plan, ctx);
        assertThat(big).isGreaterThan(10_000);
        byte[] grown = w.buffer();
        int small = w.write(new ContextWriter.Plan(keys("targetingKey")), ctx);
        assertThat(small).isLessThan(100);
        assertThat(w.buffer()).isSameAs(grown);
    }

    // ── evaluator: oversized context, buffer reuse, concurrency ──

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void rejectsAnOversizedContextAndKeepsWorking(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).poolMax(1).compileCache(compileCache).build()) {
            evaluator.updateState(CONFIG);
            MutableContext huge = new MutableContext("u");
            huge.add("blob", "x".repeat(1024 * 1024));

            EvaluationResult<Boolean> tooBig = evaluator.evaluateFlag(Boolean.class, "big", huge);
            assertThat(tooBig.getErrorCode()).isEqualTo("INVALID_CONTEXT");
            assertThat(tooBig.getReason()).isEqualTo("ERROR");
            assertThat(tooBig.getErrorMessage()).contains("Context exceeds maximum size");

            // The single instance went back to the pool, with a grown host buffer.
            MutableContext small = new MutableContext("u");
            small.add("blob", "x");
            EvaluationResult<Boolean> r = evaluator.evaluateFlag(Boolean.class, "big", small);
            assertThat(r.getValue()).isTrue();
            assertThat(r.getReason()).isEqualTo("TARGETING_MATCH");

            // Just below the limit still evaluates.
            MutableContext nearLimit = new MutableContext("u");
            nearLimit.add("blob", "y".repeat(1024 * 1024 - 200));
            assertThat(evaluator.evaluateFlag(Boolean.class, "big", nearLimit).getValue()).isFalse();
        }
    }

    // Contexts larger than an instance's initial context buffer (16 KiB) grow it, up to the 1 MiB
    // limit; small contexts after a large one still evaluate correctly (#277).
    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void contextBufferGrows(boolean compileCache) throws Exception {
        String config = "{\"flags\": {\"eq\": {\"state\": \"ENABLED\", \"defaultVariant\": \"off\","
                + "  \"variants\": {\"on\": \"ON\", \"off\": \"OFF\"},"
                + "  \"targeting\": {\"if\": [{\"==\": [{\"var\": \"attr\"}, {\"var\": \"want\"}]}, \"on\", \"off\"]}}}}";
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).poolMax(1).compileCache(compileCache).build()) {
            assertThat(evaluator.updateState(config).isSuccess()).isTrue();
            // The serialized context is the value twice plus a few bytes of JSON.
            for (int size : new int[] {100, 16 << 10, 40 << 10, 300 << 10, 1024 * 1024 - 64}) {
                String big = "y".repeat(size / 2);
                MutableContext large = new MutableContext();
                large.add("attr", big);
                large.add("want", big);
                EvaluationResult<String> r = evaluator.evaluateFlag(String.class, "eq", large);
                assertThat(r.getErrorCode()).as("context of %d bytes: %s", size, r.getErrorMessage()).isNull();
                assertThat(r.getValue()).as("context of %d bytes", size).isEqualTo("ON");
                assertThat(r.getVariant()).isEqualTo("on");

                MutableContext small = new MutableContext();
                small.add("attr", "a");
                small.add("want", "b");
                r = evaluator.evaluateFlag(String.class, "eq", small);
                assertThat(r.getErrorCode()).as("small context after %d bytes: %s", size, r.getErrorMessage()).isNull();
                assertThat(r.getValue()).as("small context after %d bytes", size).isEqualTo("OFF");
            }
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void largeContextThenSmallContextDoesNotLeakOldBytes(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).poolMax(1).compileCache(compileCache).build()) {
            evaluator.updateState(CONFIG);
            MutableContext large = new MutableContext("someone-with-a-long-targeting-key-" + "k".repeat(5000));
            large.add("user", "nobody");
            assertThat(evaluator.evaluateFlag(String.class, "echo", large).getValue()).isEqualTo("miss");
            MutableContext small = new MutableContext("a");
            small.add("user", "a");
            assertThat(evaluator.evaluateFlag(String.class, "echo", small).getValue()).isEqualTo("hit");
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void moreThreadsThanInstancesGetTheirOwnResults(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(3).poolMax(3).compileCache(compileCache).build()) {
            evaluator.updateState(CONFIG);
            int threads = 12;
            int iterations = 300;
            ExecutorService executor = Executors.newFixedThreadPool(threads);
            CountDownLatch start = new CountDownLatch(1);
            CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
            List<Future<?>> futures = new ArrayList<>();
            for (int t = 0; t < threads; t++) {
                final int id = t;
                futures.add(executor.submit(() -> {
                    try {
                        start.await();
                        for (int i = 0; i < iterations; i++) {
                            // Different lengths per thread and iteration: a shared buffer would mix them up.
                            String key = "user-" + id + "-" + "p".repeat((id * 7 + i) % 50);
                            boolean hit = (i + id) % 2 == 0;
                            MutableContext ctx = new MutableContext(key);
                            ctx.add("user", hit ? key : key + "-other");
                            EvaluationResult<String> r = evaluator.evaluateFlag(String.class, "echo", ctx);
                            assertThat(r.getValue()).isEqualTo(hit ? "hit" : "miss");
                            assertThat(r.getVariant()).isEqualTo(hit ? "hit" : "miss");
                        }
                    } catch (Throwable e) {
                        errors.add(e);
                    }
                }));
            }
            start.countDown();
            for (Future<?> f : futures) {
                f.get(60, TimeUnit.SECONDS);
            }
            executor.shutdown();
            assertThat(errors).isEmpty();
        }
    }

    @Test
    void closeReleasesEveryInstance() throws Exception {
        FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(4).poolMax(4).build();
        evaluator.updateState(CONFIG);
        MutableContext ctx = new MutableContext("a");
        ctx.add("user", "a");
        assertThat(evaluator.evaluateFlag(String.class, "echo", ctx).getValue()).isEqualTo("hit");
        evaluator.close();
        evaluator.close(); // idempotent
    }
}

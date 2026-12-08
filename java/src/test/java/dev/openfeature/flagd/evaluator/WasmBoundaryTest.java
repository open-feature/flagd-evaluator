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
 * buffers, the string-caching result decoder and the LIFO instance pool.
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
        int len = w.write(new ContextWriter.Plan("my-flag", requiredKeys), ctx, 1234);
        return new String(w.buffer(), 0, len, StandardCharsets.UTF_8);
    }

    private static String jackson(EvaluationContext ctx, Set<String> requiredKeys) throws Exception {
        return EvaluationContextSerializer.serializeFiltered(ctx, requiredKeys, "my-flag")
                .replaceFirst("\"timestamp\":\\d+", "\"timestamp\":1234");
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
    void escapesTheFlagKeyAndKeyNames() throws Exception {
        MutableContext ctx = new MutableContext("u");
        ctx.add("we\"ird\\key", "v");
        ContextWriter w = new ContextWriter(16);
        int len = w.write(new ContextWriter.Plan("fl\"ag", keys("we\"ird\\key")), ctx, 1);
        String json = new String(w.buffer(), 0, len, StandardCharsets.UTF_8);
        assertThat(json).isEqualTo(EvaluationContextSerializer.serializeFiltered(ctx, keys("we\"ird\\key"), "fl\"ag")
                .replaceFirst("\"timestamp\":\\d+", "\"timestamp\":1"));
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
        ContextWriter.Plan plan = new ContextWriter.Plan("f", keys("blob"));
        int big = w.write(plan, ctx, 1);
        assertThat(big).isGreaterThan(10_000);
        byte[] grown = w.buffer();
        int small = w.write(new ContextWriter.Plan("f", keys()), ctx, 1);
        assertThat(small).isLessThan(100);
        assertThat(w.buffer()).isSameAs(grown);
    }

    // ── evaluator: oversized context, buffer reuse, concurrency ──

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void rejectsAnOversizedContextAndKeepsWorking(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolSize(1).compileCache(compileCache).build()) {
            evaluator.updateState(CONFIG);
            MutableContext huge = new MutableContext("u");
            huge.add("blob", "x".repeat(1024 * 1024));

            assertThatThrownBy(() -> evaluator.evaluateFlag(Boolean.class, "big", huge))
                    .isInstanceOf(EvaluatorException.class)
                    .hasMessageContaining("Context exceeds maximum size");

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

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void largeContextThenSmallContextDoesNotLeakOldBytes(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolSize(1).compileCache(compileCache).build()) {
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
        try (FlagEvaluator evaluator = FlagEvaluator.builder().poolSize(3).compileCache(compileCache).build()) {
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
        FlagEvaluator evaluator = FlagEvaluator.builder().poolSize(4).build();
        evaluator.updateState(CONFIG);
        MutableContext ctx = new MutableContext("a");
        ctx.add("user", "a");
        assertThat(evaluator.evaluateFlag(String.class, "echo", ctx).getValue()).isEqualTo("hit");
        evaluator.close();
        evaluator.close(); // idempotent
    }

    // ── result decoder string cache ───────────────────────────────

    @Test
    void decoderReusesCachedStringsAndReasonConstants() {
        MinimalResultDecoder.StringCache cache = new MinimalResultDecoder.StringCache();
        byte[] json = "{\"value\":\"blue\",\"variant\":\"b\",\"reason\":\"TARGETING_MATCH\"}"
                .getBytes(StandardCharsets.UTF_8);
        EvaluationResult<String> first = MinimalResultDecoder.decode(String.class, json, json.length, cache);
        EvaluationResult<String> second = MinimalResultDecoder.decode(String.class, json, json.length, cache);
        assertThat(first.getValue()).isEqualTo("blue");
        assertThat(second.getValue()).isSameAs(first.getValue());
        assertThat(second.getVariant()).isSameAs(first.getVariant());
        assertThat(first.getReason()).isSameAs("TARGETING_MATCH");
    }

    @Test
    void decoderCacheIsBounded() {
        MinimalResultDecoder.StringCache cache = new MinimalResultDecoder.StringCache();
        for (int i = 0; i < 100; i++) {
            byte[] json = ("{\"value\":\"v" + i + "\",\"variant\":\"x" + i + "\",\"reason\":\"SOMETHING_NEW\"}")
                    .getBytes(StandardCharsets.UTF_8);
            EvaluationResult<String> r = MinimalResultDecoder.decode(String.class, json, json.length, cache);
            assertThat(r.getValue()).isEqualTo("v" + i);
            assertThat(r.getVariant()).isEqualTo("x" + i);
            assertThat(r.getReason()).isEqualTo("SOMETHING_NEW");
        }
        byte[] json = "{\"value\":\"v99\",\"variant\":\"x99\",\"reason\":\"STATIC\"}".getBytes(StandardCharsets.UTF_8);
        assertThat(MinimalResultDecoder.decode(String.class, json, json.length, cache).getValue()).isEqualTo("v99");
    }

    @Test
    void decoderUsesOnlyTheGivenLength() {
        byte[] json = "{\"value\":true,\"variant\":\"on\",\"reason\":\"STATIC\"}GARBAGE".getBytes(StandardCharsets.UTF_8);
        EvaluationResult<Boolean> r = MinimalResultDecoder.decode(Boolean.class, json, json.length - 7, null);
        assertThat(r.getValue()).isTrue();
        assertThat(r.getVariant()).isEqualTo("on");
    }

    // ── instance pool ──────────────────────────────────────────────

    @Test
    void poolIsLastInFirstOut() throws Exception {
        InstancePool<String> pool = new InstancePool<>(3);
        pool.addAll(List.of("a", "b", "c"));
        assertThat(pool.take()).isEqualTo("c");
        pool.add("c");
        assertThat(pool.take()).isEqualTo("c");
        assertThat(pool.take()).isEqualTo("b");
        assertThat(pool.poll()).isEqualTo("a");
        assertThat(pool.poll()).isNull();
    }

    @Test
    void poolTakeBlocksUntilAnInstanceIsReturned() throws Exception {
        InstancePool<String> pool = new InstancePool<>(1);
        pool.add("only");
        String held = pool.take();
        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<String> waiter = executor.submit(pool::take);
            Thread.sleep(100);
            assertThat(waiter.isDone()).isFalse();
            pool.add(held);
            assertThat(waiter.get(5, TimeUnit.SECONDS)).isEqualTo("only");
        } finally {
            executor.shutdownNow();
        }
    }

    @Test
    void poolTakeIsInterruptible() throws Exception {
        InstancePool<String> pool = new InstancePool<>(1);
        Thread.currentThread().interrupt();
        assertThatThrownBy(pool::take).isInstanceOf(InterruptedException.class);
        assertThat(Thread.interrupted()).isFalse();
    }

    @Test
    void poolRejectsMoreThanItsCapacity() {
        InstancePool<String> pool = new InstancePool<>(1);
        pool.add("a");
        assertThatThrownBy(() -> pool.add("b")).isInstanceOf(IllegalStateException.class);
    }
}

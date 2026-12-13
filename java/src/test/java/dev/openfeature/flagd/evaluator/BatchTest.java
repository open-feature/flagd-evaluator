package dev.openfeature.flagd.evaluator;

import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.JsonNode;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.MutableStructure;
import dev.openfeature.sdk.Structure;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.ValueSource;

import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.Iterator;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeSet;

import static dev.openfeature.flagd.evaluator.GoldenResultsTest.MAPPER;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.ROOT;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.canonical;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.evaluator;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.loadGolden;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.normalized;
import static dev.openfeature.flagd.evaluator.GoldenResultsTest.toContext;
import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;
import static org.junit.jupiter.api.Assertions.assertTimeoutPreemptively;

/**
 * {@code evaluateAll} against per-flag evaluation and the golden results: every flag of every
 * golden configuration against every context, in both modes, plus the fallbacks and limits.
 */
class BatchTest {

    private static final String CONFIG = "{\"flags\":{"
            + "\"static\":{\"state\":\"ENABLED\",\"variants\":{\"on\":true,\"off\":false},\"defaultVariant\":\"on\"},"
            + "\"off\":{\"state\":\"DISABLED\",\"variants\":{\"on\":true,\"off\":false},\"defaultVariant\":\"on\"},"
            + "\"tier\":{\"state\":\"ENABLED\",\"variants\":{\"gold\":\"G\",\"basic\":\"B\"},\"defaultVariant\":\"basic\","
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"tier\"},\"gold\"]},\"gold\",\"basic\"]}},"
            + "\"deep\":{\"state\":\"ENABLED\",\"variants\":{\"y\":\"Y\",\"n\":\"N\"},\"defaultVariant\":\"n\","
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"other\"},\"x\"]},\"y\",\"n\"]}},"
            + "\"third\":{\"state\":\"ENABLED\",\"variants\":{\"a\":1,\"b\":2},\"defaultVariant\":\"a\","
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"tier\"},\"basic\"]},\"b\",\"a\"]}}"
            + "}}";

    @ParameterizedTest(name = "compileCache={0}, bytecode={1}, spawned={2}")
    @CsvSource({"false, false, false", "true, false, false", "false, true, false", "true, true, false",
            "false, false, true", "true, false, true"})
    void batchEqualsTheGoldenResultForEveryFlagAndContext(boolean compileCache, boolean bytecode, boolean spawned)
            throws Exception {
        JsonNode golden = loadGolden();
        List<Map<String, Object>> contexts = MAPPER.convertValue(golden.get("contexts"),
                new TypeReference<List<Map<String, Object>>>() { });
        int checked = 0;
        try (FlagEvaluator evaluator = evaluator(compileCache, bytecode)) {
            for (JsonNode config : golden.get("configs")) {
                Path path = ROOT.resolve(config.get("path").asText());
                if (!Files.exists(path)) {
                    continue;
                }
                byte[] bytes = Files.readAllBytes(path);
                Set<String> keys = new TreeSet<>();
                MAPPER.readTree(bytes).path("flags").fieldNames().forEachRemaining(keys::add);
                evaluator.updateState(new String(bytes, StandardCharsets.UTF_8));
                if (spawned) {
                    evaluator.respawnAll();
                }
                for (int i = 0; i < contexts.size(); i++) {
                    Map<String, Object> context = contexts.get(i);
                    EvaluationContext ctx = context == null ? null : toContext(context);
                    String raw = context == null ? null : MAPPER.writeValueAsString(context);
                    // The first round compiles (compile-cache mode); the second is served from the cache.
                    for (int round = 0; round < 2; round++) {
                        Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(ctx);
                        Map<String, EvaluationResult<Object>> allRaw = evaluator.evaluateAll(raw);
                        assertThat(all.keySet()).as("%s keys", path.getFileName()).isEqualTo(keys);
                        assertThat(allRaw.keySet()).isEqualTo(keys);
                        Iterator<Map.Entry<String, JsonNode>> flags = config.get("results").fields();
                        while (flags.hasNext()) {
                            Map.Entry<String, JsonNode> flag = flags.next();
                            String key = flag.getKey();
                            if (!keys.contains(key)) {
                                continue; // the unknown key of the golden file
                            }
                            Map<String, Object> want = normalized(MAPPER.convertValue(flag.getValue().get(i),
                                    new TypeReference<Map<String, Object>>() { }));
                            assertThat(canonical(all.get(key))).as("%s %s %s", path.getFileName(), key, context)
                                    .isEqualTo(want);
                            assertThat(canonical(allRaw.get(key))).as("raw %s %s %s", path.getFileName(), key, context)
                                    .isEqualTo(want);
                            assertThat(canonical(all.get(key)))
                                    .isEqualTo(canonical(evaluator.evaluateFlag(Object.class, key, ctx)));
                            checked++;
                        }
                    }
                }
            }
        }
        assertThat(checked).isGreaterThan(100);
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void fallsBackToFilteredContextsWhenTheFullContextIsRejected(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            evaluator.updateState(CONFIG);
            // Nested past the module's parser limit, under a key no rule reads.
            Structure deep = new MutableStructure().add("n", "leaf");
            for (int i = 0; i < 300; i++) {
                deep = new MutableStructure().add("n", deep);
            }
            MutableContext tooDeep = new MutableContext();
            tooDeep.add("tier", "gold");
            tooDeep.add("unused", deep);
            // Over the size limit, under a key no rule reads.
            MutableContext tooBig = new MutableContext();
            tooBig.add("tier", "gold");
            tooBig.add("unused", "x".repeat(1_100_000));
            for (EvaluationContext ctx : List.of(tooDeep, tooBig)) {
                Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(ctx);
                assertThat(all.keySet()).containsExactlyInAnyOrder("static", "off", "tier", "deep", "third");
                assertThat(all.get("tier").getVariant()).isEqualTo("gold");
                assertThat(all.get("tier").getReason()).isEqualTo("TARGETING_MATCH");
                for (String key : all.keySet()) {
                    assertThat(canonical(all.get(key))).as(key)
                            .isEqualTo(canonical(evaluator.evaluateFlag(Object.class, key, ctx)));
                }
            }
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void anOversizedRawContextFailsTheWasmFlagsAndAnswersTheHostOnes(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            evaluator.updateState(CONFIG);
            String raw = "{\"tier\":\"gold\",\"unused\":\"" + "x".repeat(1_100_000) + "\"}";
            Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(raw);
            assertThat(all.get("static").getReason()).isEqualTo("STATIC");
            assertThat(all.get("off").getReason()).isEqualTo("DISABLED");
            for (String key : List.of("tier", "deep", "third")) {
                assertThat(canonical(all.get(key))).as(key)
                        .isEqualTo(canonical(evaluator.evaluateFlag(Object.class, key, raw)));
                assertThat(all.get(key).getErrorCode()).isEqualTo("INVALID_CONTEXT");
            }
        }
    }

    @ParameterizedTest(name = "limit={0}")
    @ValueSource(ints = {1, 2})
    void compilesMissesUnderTheCompileCacheLimit(int limit) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1).compileCache(true).compileCacheLimit(limit).build()) {
            evaluator.updateState(CONFIG);
            MutableContext ctx = new MutableContext();
            ctx.add("tier", "gold");
            ctx.add("other", "x");
            for (int round = 0; round < 3; round++) {
                Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(ctx);
                assertThat(evaluator.compileCacheCount()).isLessThanOrEqualTo(limit);
                for (String key : all.keySet()) {
                    assertThat(canonical(all.get(key))).as(key)
                            .isEqualTo(canonical(evaluator.evaluateFlag(Object.class, key, ctx)));
                }
                assertThat(all.get("deep").getVariant()).isEqualTo("y");
                assertThat(all.get("third").getVariant()).isEqualTo("a");
            }
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void isEmptyBeforeTheFirstConfigurationAndNeedsNoInstanceForHostFlags(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            assertThat(evaluator.evaluateAll(new MutableContext())).isEmpty();
            evaluator.updateState("{\"flags\":{\"a\":{\"state\":\"ENABLED\",\"variants\":{\"on\":true},"
                    + "\"defaultVariant\":\"on\"},\"b\":{\"state\":\"DISABLED\",\"variants\":{\"on\":true},"
                    + "\"defaultVariant\":\"on\"}}}");
            List<?> held = evaluator.checkOut(1); // the only instance is busy
            try {
                Map<String, EvaluationResult<Object>> all = assertTimeoutPreemptively(Duration.ofSeconds(5),
                        () -> evaluator.evaluateAll(new MutableContext()));
                assertThat(all.keySet()).containsExactlyInAnyOrder("a", "b");
                assertThat(all.get("b").getReason()).isEqualTo("DISABLED");
            } finally {
                held.forEach(evaluator::checkIn);
            }
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void handsOutResultsTheCallerMayModify(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            evaluator.updateState(CONFIG);
            Map<String, EvaluationResult<Object>> first = evaluator.evaluateAll(new MutableContext());
            first.get("static").setVariant("changed");
            first.get("tier").setVariant("changed");
            Map<String, EvaluationResult<Object>> second = evaluator.evaluateAll(new MutableContext());
            assertThat(second.get("static").getVariant()).isEqualTo("on");
            assertThat(second.get("tier").getVariant()).isEqualTo("basic");
            assertThatThrownBy(() -> {
                evaluator.close();
                evaluator.evaluateAll(new MutableContext());
            }).isInstanceOf(IllegalStateException.class);
        }
    }

    private static String flipConfig(String value) {
        return "{\"flags\":{"
                + "\"s\":{\"state\":\"ENABLED\",\"variants\":{\"v\":\"" + value + "\"},\"defaultVariant\":\"v\"},"
                + "\"t\":{\"state\":\"ENABLED\",\"variants\":{\"v\":\"" + value + "\"},\"defaultVariant\":\"v\","
                + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},1]},\"v\",null]}}}}";
    }

    /** One snapshot per batch: a static and a targeting flag always agree while UpdateState flips configs. */
    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void neverMixesConfigurationsWhileUpdateStateRuns(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(2).poolMax(2).compileCache(compileCache).build()) {
            evaluator.updateState(flipConfig("a"));
            java.util.concurrent.atomic.AtomicBoolean stop = new java.util.concurrent.atomic.AtomicBoolean();
            Thread updater = new Thread(() -> {
                for (int i = 0; !stop.get(); i++) {
                    evaluator.updateState(flipConfig(i % 2 == 0 ? "b" : "a"));
                }
            });
            updater.start();
            try {
                EvaluationContext ctx = new MutableContext().add("k", 1);
                for (int i = 0; i < 300; i++) {
                    Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(ctx);
                    assertThat(all.get("t").getValue()).isEqualTo(all.get("s").getValue());
                    assertThat(all.get("t").getErrorCode()).isNull();
                }
            } finally {
                stop.set(true);
                updater.join();
            }
        }
    }

    /** A trap in the batch call: every WASM flag gets a GENERAL error, the instance is retired, the next batch works. */
    @ParameterizedTest(name = "compileCache={0}")
    @ValueSource(booleans = {false, true})
    void aTrapInTheBatchFailsTheWasmFlagsAndTheNextBatchWorks(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1).compileCache(compileCache).build()) {
            evaluator.updateState(flipConfig("a"));
            EvaluationContext ctx = new MutableContext().add("k", 1);
            evaluator.trapNextBatch = true;
            Map<String, EvaluationResult<Object>> all = evaluator.evaluateAll(ctx);
            assertThat(all.get("t").getErrorCode()).isNotNull();
            assertThat(all.get("t").getReason()).isEqualTo("ERROR");
            assertThat(all.get("s").getReason()).isEqualTo("STATIC");

            Map<String, EvaluationResult<Object>> again = evaluator.evaluateAll(ctx);
            assertThat(again.get("t").getErrorCode()).isNull();
            assertThat(again.get("t").getValue()).isEqualTo("a");
        }
    }
}

package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;

import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * Integration tests for FlagEvaluator.
 */
class FlagEvaluatorTest {

    private FlagEvaluator evaluator;

    @BeforeEach
    void setUp() {
        evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
    }

    @AfterEach
    void tearDown() {
        if (evaluator != null) {
            evaluator.close();
        }
    }

    @Test
    void testSimpleBooleanFlag() throws EvaluatorException {
        String config = "{\n" +
                "                  \"flags\": {\n" +
                "                    \"simple-flag\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"on\",\n" +
                "                      \"variants\": {\n" +
                "                        \"on\": true,\n" +
                "                        \"off\": false\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();
        assertThat(updateResult.getChangedFlags()).contains("simple-flag");

        EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "simple-flag", "{}");
        assertThat(result.getValue()).isEqualTo(true);
        assertThat(result.getVariant()).isEqualTo("on");
        assertThat(result.getReason()).isEqualTo("STATIC");
        assertThat(result.isError()).isFalse();
    }

    @Test
    void testStringFlag() throws EvaluatorException {
        String config = " {\n" +
                "                  \"flags\": {\n" +
                "                    \"color-flag\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"red\",\n" +
                "                      \"variants\": {\n" +
                "                        \"red\": \"red\",\n" +
                "                        \"blue\": \"blue\",\n" +
                "                        \"green\": \"green\"\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();

        EvaluationResult<String> result = evaluator.evaluateFlag(String.class, "color-flag", "{}");
        assertThat(result.getValue()).isEqualTo("red");
        assertThat(result.getVariant()).isEqualTo("red");
    }

    @Test
    void testTargetingRule() throws EvaluatorException {
        String config = " {\n" +
                "                  \"flags\": {\n" +
                "                    \"user-flag\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"default\",\n" +
                "                      \"variants\": {\n" +
                "                        \"default\": false,\n" +
                "                        \"premium\": true\n" +
                "                      },\n" +
                "                      \"targeting\": {\n" +
                "                        \"if\": [\n" +
                "                          {\n" +
                "                            \"==\": [\n" +
                "                              { \"var\": \"email\" },\n" +
                "                              \"premium@example.com\"\n" +
                "                            ]\n" +
                "                          },\n" +
                "                          \"premium\",\n" +
                "                          null\n" +
                "                        ]\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();

        // Test with matching context
        EvaluationContext context = new MutableContext().add("email", "premium@example.com");
        EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "user-flag", context);
        assertThat(result.getValue()).isEqualTo(true);
        assertThat(result.getVariant()).isEqualTo("premium");
        assertThat(result.getReason()).isEqualTo("TARGETING_MATCH");

        // Test with non-matching context
        context = new MutableContext().add("email", "regular@example.com");
        result = evaluator.evaluateFlag(Boolean.class, "user-flag", context);
        assertThat(result.getValue()).isEqualTo(false);
        assertThat(result.getVariant()).isEqualTo("default");
    }

    @Test
    void testFlagNotFound() throws EvaluatorException {
        String config = "{\n" +
                "                  \"flags\": {}\n" +
                "                }";

        evaluator.updateState(config);

        EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "nonexistent-flag", "{}");
        assertThat(result.getReason()).isEqualTo("ERROR");
        assertThat(result.getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
    }

    @Test
    void testDisabledFlag() throws EvaluatorException {
        String config = "{\n" +
                "                  \"flags\": {\n" +
                "                    \"disabled-flag\": {\n" +
                "                      \"state\": \"DISABLED\",\n" +
                "                      \"defaultVariant\": \"off\",\n" +
                "                      \"variants\": {\n" +
                "                        \"on\": true,\n" +
                "                        \"off\": false\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();

        EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "disabled-flag", "{}");
        assertThat(result.getValue()).isNull();
        assertThat(result.getReason()).isEqualTo("DISABLED");
    }

    @Test
    void testNumericFlag() throws EvaluatorException {
        String config = "{\n" +
                "                  \"flags\": {\n" +
                "                    \"number-flag\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"default\",\n" +
                "                      \"variants\": {\n" +
                "                        \"default\": 42,\n" +
                "                        \"large\": 1000\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();

        EvaluationResult<Integer> result = evaluator.evaluateFlag(Integer.class, "number-flag", "{}");
        assertThat(result.getValue()).isEqualTo(42);
    }

    /** Static flags (answered on the host) and one targeting flag (answered by WASM). */
    private static final String TYPED_CONFIG = "{\"metadata\": {\"team\": \"flags\"}, \"flags\": {"
            + "\"none\": {\"state\": \"ENABLED\", \"defaultVariant\": null, \"variants\": {\"a\": 1}},"
            + "\"two\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": 2.0}},"
            + "\"half\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": 2.5}},"
            + "\"answer\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": 42}},"
            + "\"text\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": \"hello\"}},"
            + "\"obj\": {\"state\": \"ENABLED\", \"defaultVariant\": \"a\", \"variants\": {\"a\": {\"k\": \"v\"}}},"
            + "\"targeted\": {\"state\": \"ENABLED\", \"defaultVariant\": \"frac\","
            + " \"variants\": {\"whole\": 2.0, \"frac\": 2.5},"
            + " \"targeting\": {\"if\": [{\"==\": [{\"var\": \"tier\"}, \"gold\"]}, \"whole\", \"frac\"]}}"
            + "}}";

    /** Runs the check in compile-cache mode (the default) and in stateful mode. */
    private static void inBothModes(TypedCheck check) throws EvaluatorException {
        for (boolean compileCache : new boolean[] {true, false}) {
            try (FlagEvaluator typed = FlagEvaluator.builder().compileCache(compileCache).build()) {
                assertThat(typed.updateState(TYPED_CONFIG).isSuccess()).isTrue();
                check.run(typed);
            }
        }
    }

    private interface TypedCheck {
        void run(FlagEvaluator typed) throws EvaluatorException;
    }

    @Test
    void evaluateFlagConvertsNumbersToTheRequestedType() throws EvaluatorException {
        inBothModes(typed -> {
            // Static flag, both overloads: 2.0 as Integer, 42 as Double
            EvaluationResult<Integer> two = typed.evaluateFlag(Integer.class, "two", "{}");
            Integer twoValue = two.getValue(); // threw ClassCastException before the conversion
            assertThat(twoValue).isEqualTo(2);
            assertThat(two.getVariant()).isEqualTo("a");
            assertThat(two.getReason()).isEqualTo("STATIC");
            assertThat(two.isError()).isFalse();
            Integer twoByContext = typed.evaluateFlag(Integer.class, "two", new MutableContext()).getValue();
            assertThat(twoByContext).isEqualTo(2);
            Double answer = typed.evaluateFlag(Double.class, "answer", "{}").getValue();
            assertThat(answer).isEqualTo(42.0);
            Double answerByContext = typed.evaluateFlag(Double.class, "answer", new MutableContext()).getValue();
            assertThat(answerByContext).isEqualTo(42.0);

            // Targeting flag, both overloads
            EvaluationResult<Integer> whole = typed.evaluateFlag(Integer.class, "targeted", "{\"tier\": \"gold\"}");
            Integer wholeValue = whole.getValue();
            assertThat(wholeValue).isEqualTo(2);
            assertThat(whole.getVariant()).isEqualTo("whole");
            assertThat(whole.getReason()).isEqualTo("TARGETING_MATCH");
            Integer wholeByContext = typed.evaluateFlag(
                    Integer.class, "targeted", new MutableContext().add("tier", "gold")).getValue();
            assertThat(wholeByContext).isEqualTo(2);
        });
    }

    @Test
    void evaluateFlagReportsATypeMismatchInsteadOfThrowing() throws EvaluatorException {
        inBothModes(typed -> {
            List<EvaluationResult<?>> mismatches = new ArrayList<>();
            mismatches.add(typed.evaluateFlag(Integer.class, "half", "{}")); // 2.5 has a fraction
            mismatches.add(typed.evaluateFlag(Integer.class, "half", new MutableContext()));
            mismatches.add(typed.evaluateFlag(Boolean.class, "text", "{}"));
            mismatches.add(typed.evaluateFlag(String.class, "answer", new MutableContext()));
            mismatches.add(typed.evaluateFlag(Integer.class, "targeted", "{\"tier\": \"silver\"}"));
            mismatches.add(typed.evaluateFlag(Map.class, "text", "{}")); // a String is not a Map
            mismatches.add(typed.evaluateFlag(Long.class, "answer", "{}")); // 42 is decoded as an Integer
            for (EvaluationResult<?> result : mismatches) {
                assertThat(result.isError()).isTrue();
                assertThat(result.getReason()).isEqualTo("ERROR");
                assertThat(result.getErrorCode()).isEqualTo("TYPE_MISMATCH");
                assertThat(result.getErrorMessage()).startsWith("expected ");
                assertThat(result.getValue()).isNull();
                assertThat(result.getVariant()).isNull();
                assertThat(result.getFlagMetadata().getString("team")).isEqualTo("flags");
            }
            // An error of the evaluation itself is passed through, whatever the type
            assertThat(typed.evaluateFlag(Integer.class, "missing", "{}").getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
        });
    }

    @Test
    void evaluateFlagWrapsValuesAsValue() throws EvaluatorException {
        inBothModes(typed -> {
            Value obj = typed.evaluateFlag(Value.class, "obj", "{}").getValue();
            assertThat(obj.isStructure()).isTrue();
            assertThat(obj.asStructure().getValue("k").asString()).isEqualTo("v");
            // Only objects are accepted: a primitive is a mismatch
            assertThat(typed.evaluateFlag(Value.class, "text", new MutableContext()).getErrorCode())
                    .isEqualTo("TYPE_MISMATCH");
        });
    }

    @Test
    void evaluateFlagKeepsAMatchingValueAndAnswersWithACopy() throws EvaluatorException {
        inBothModes(typed -> {
            // A matching type needs no conversion; the result is a copy, never the shared instance
            EvaluationResult<Object> raw = typed.evaluateFlag(Object.class, "two", "{}");
            assertThat(raw.getValue()).isEqualTo(2.0);
            assertThat(typed.evaluateFlag(Double.class, "two", "{}")).isNotSameAs(raw);
            assertThat(typed.evaluateFlag(Object.class, "two", "{}")).isNotSameAs(raw);
            String text = typed.evaluateFlag(String.class, "text", "{}").getValue();
            assertThat(text).isEqualTo("hello");
            // Any other class accepts a value that is an instance of it
            Number answer = typed.evaluateFlag(Number.class, "answer", "{}").getValue();
            assertThat(answer).isEqualTo(42);
            // No value (no default variant) is not a mismatch, whatever the type
            for (Class<?> type : new Class<?>[] {Value.class, Boolean.class}) {
                EvaluationResult<?> none = typed.evaluateFlag(type, "none", "{}");
                assertThat(none.getValue()).isNull();
                assertThat(none.isError()).isFalse();
                assertThat(none.getReason()).isEqualTo("DEFAULT");
            }

            // A conversion or a mismatch answers with a copy and leaves the shared result alone
            assertThat(typed.evaluateFlag(Integer.class, "two", "{}")).isNotSameAs(raw);
            assertThat(typed.evaluateFlag(Boolean.class, "two", "{}").getErrorCode()).isEqualTo("TYPE_MISMATCH");
            EvaluationResult<Object> after = typed.evaluateFlag(Object.class, "two", "{}");
            assertThat(after.getValue()).isEqualTo(2.0);
            assertThat(after.getVariant()).isEqualTo("a");
            assertThat(after.isError()).isFalse();
        });
    }

    @Test
    void testContextEnrichment() throws EvaluatorException {
        String config = " {\n" +
                "                  \"flags\": {\n" +
                "                    \"targeting-key-flag\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"default\",\n" +
                "                      \"variants\": {\n" +
                "                        \"default\": \"unknown\",\n" +
                "                        \"known\": \"known-user\"\n" +
                "                      },\n" +
                "                      \"targeting\": {\n" +
                "                        \"if\": [\n" +
                "                          {\n" +
                "                            \"!=\": [\n" +
                "                              { \"var\": \"targetingKey\" },\n" +
                "                              \"\"\n" +
                "                            ]\n" +
                "                          },\n" +
                "                          \"known\",\n" +
                "                          null\n" +
                "                        ]\n" +
                "                      }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult updateResult = evaluator.updateState(config);
        assertThat(updateResult.isSuccess()).isTrue();

        // Test with targeting key
        EvaluationContext context = new MutableContext("user-123");
        EvaluationResult<String> result = evaluator.evaluateFlag(String.class, "targeting-key-flag", context);
        assertThat(result.getValue()).isEqualTo("known-user");
        assertThat(result.getReason()).isEqualTo("TARGETING_MATCH");
    }

    @Test
    void testUpdateStateWithChangedFlags() throws EvaluatorException {
        // Initial config
        String config1 = "{\n" +
                "                  \"flags\": {\n" +
                "                    \"flag-a\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"on\",\n" +
                "                      \"variants\": { \"on\": true }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult result1 = evaluator.updateState(config1);
        assertThat(result1.isSuccess()).isTrue();
        assertThat(result1.getChangedFlags()).containsExactly("flag-a");

        // Update with new and modified flags
        String config2 = "{\n" +
                "                  \"flags\": {\n" +
                "                    \"flag-a\": {\n" +
                "                      \"state\": \"DISABLED\",\n" +
                "                      \"defaultVariant\": \"off\",\n" +
                "                      \"variants\": { \"off\": false }\n" +
                "                    },\n" +
                "                    \"flag-b\": {\n" +
                "                      \"state\": \"ENABLED\",\n" +
                "                      \"defaultVariant\": \"on\",\n" +
                "                      \"variants\": { \"on\": true }\n" +
                "                    }\n" +
                "                  }\n" +
                "                }";

        UpdateStateResult result2 = evaluator.updateState(config2);
        assertThat(result2.isSuccess()).isTrue();
        assertThat(result2.getChangedFlags()).containsExactlyInAnyOrder("flag-a", "flag-b");
    }

    @Test
    void testUpdateStateReturnsRequiredContextKeys() throws EvaluatorException {
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"targeted-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"off\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false },\n" +
                "      \"targeting\": {\n" +
                "        \"if\": [\n" +
                "          { \"==\": [{ \"var\": \"email\" }, \"admin@example.com\"] },\n" +
                "          \"on\", \"off\"\n" +
                "        ]\n" +
                "      }\n" +
                "    },\n" +
                "    \"static-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        UpdateStateResult result = evaluator.updateState(config);
        assertThat(result.isSuccess()).isTrue();

        // The host keeps the required context keys of the targeted flag
        assertThat(evaluator.requiredContextKeys()).containsKey("targeted-flag");
        assertThat(evaluator.requiredContextKeys().get("targeted-flag")).contains("email", "targetingKey");

        // Static flags should not be in required context keys
        assertThat(evaluator.requiredContextKeys()).doesNotContainKey("static-flag");
    }

    @Test
    void testUpdateStateReturnsFlagIndices() throws EvaluatorException {
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"flagB\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true }\n" +
                "    },\n" +
                "    \"flagA\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"off\",\n" +
                "      \"variants\": { \"off\": false }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        // Flag indices are a stateful-mode result: compile-cache mode keys flags by content hash.
        Map<String, Integer> indices;
        try (FlagEvaluator stateful = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .compileCache(false)
                .build()) {
            assertThat(stateful.updateState(config).isSuccess()).isTrue();
            indices = stateful.flagIndices();
        }

        // Should have indices for all flags
        assertThat(indices).containsKey("flagA");
        assertThat(indices).containsKey("flagB");
        // Indices should be assigned in sorted order
        assertThat(indices.get("flagA")).isEqualTo(0);
        assertThat(indices.get("flagB")).isEqualTo(1);
    }

    /** Flags reading the same keys share one set (#365), after a whole and an incremental load. */
    @Test
    void testFlagsReadingTheSameKeysShareOneSet() throws Exception {
        java.util.function.BiFunction<String, String, String> rule = (key, want) ->
                "{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":\"on\",\"off\":\"off\"},"
                        + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"" + key + "\"},\"" + want + "\"]},\"on\",\"off\"]}}";
        java.util.function.Function<String, String> config = changed -> {
            StringBuilder b = new StringBuilder("{\"flags\":{\"email\":").append(rule.apply("email", "a@b.c"));
            for (int i = 0; i < 8; i++) {
                String want = changed != null && i < 2 ? changed : "gold";
                b.append(",\"f").append(i).append("\":").append(rule.apply("tier", want));
            }
            return b.append("}}").toString();
        };
        try (FlagEvaluator stateful = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .compileCache(false)
                .build()) {
            assertThat(stateful.updateState(config.apply(null)).isSuccess()).isTrue();
            Map<String, Set<String>> keys = stateful.requiredContextKeys();
            for (int i = 1; i < 8; i++) {
                assertThat(keys.get("f" + i)).isSameAs(keys.get("f0"));
            }
            assertThat(keys.get("email")).isNotSameAs(keys.get("f0"));
            assertThat(keys.get("f7")).containsExactlyInAnyOrder("targetingKey", "tier");

            // f0 and f1 change: the incremental response lists their keys once.
            assertThat(stateful.updateState(config.apply("silver")).isSuccess()).isTrue();
            keys = stateful.requiredContextKeys();
            assertThat(keys.get("f1")).isSameAs(keys.get("f0"));
            assertThat(keys.get("f1")).containsExactlyInAnyOrder("targetingKey", "tier");
            String ctx = "{\"targetingKey\":\"u\",\"tier\":\"silver\"}";
            assertThat(stateful.evaluateFlag(String.class, "f1", ctx).getValue()).isEqualTo("on");
            assertThat(stateful.evaluateFlag(String.class, "f7", ctx).getValue()).isEqualTo("off");
        }
    }

    @Test
    void testFilteredContextEvaluation() throws EvaluatorException {
        // This test verifies that filtered context serialization produces correct results
        // The flag uses only "email" from the context, but we pass many attributes
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"email-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"default\",\n" +
                "      \"variants\": { \"default\": false, \"premium\": true },\n" +
                "      \"targeting\": {\n" +
                "        \"if\": [\n" +
                "          { \"==\": [{ \"var\": \"email\" }, \"admin@example.com\"] },\n" +
                "          \"premium\", null\n" +
                "        ]\n" +
                "      }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        evaluator.updateState(config);

        // Create a "large" context with many attributes - only email matters
        MutableContext context = new MutableContext("user-123");
        context.add("email", "admin@example.com");
        context.add("name", "Admin User");
        context.add("age", 30);
        context.add("country", "US");
        context.add("tier", "premium");
        context.add("department", "engineering");

        // Should match via filtered context path
        EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "email-flag", context);
        assertThat(result.getValue()).isEqualTo(true);
        assertThat(result.getVariant()).isEqualTo("premium");
        assertThat(result.getReason()).isEqualTo("TARGETING_MATCH");

        // Non-matching email
        MutableContext context2 = new MutableContext("user-456");
        context2.add("email", "regular@example.com");
        context2.add("name", "Regular User");
        context2.add("age", 25);

        result = evaluator.evaluateFlag(Boolean.class, "email-flag", context2);
        assertThat(result.getValue()).isEqualTo(false);
        assertThat(result.getVariant()).isEqualTo("default");
    }

    @Test
    void testPreEvaluatedCacheStillWorks() throws EvaluatorException {
        // Verify that pre-evaluated (static/disabled) flags still use the cache
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"static-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false }\n" +
                "    },\n" +
                "    \"disabled-flag\": {\n" +
                "      \"state\": \"DISABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        evaluator.updateState(config);

        // These should be served from cache (no WASM call)
        MutableContext context = new MutableContext("user-1");
        context.add("anything", "value");

        EvaluationResult<Boolean> staticResult = evaluator.evaluateFlag(Boolean.class, "static-flag", context);
        assertThat(staticResult.getValue()).isEqualTo(true);
        assertThat(staticResult.getReason()).isEqualTo("STATIC");

        EvaluationResult<Boolean> disabledResult = evaluator.evaluateFlag(Boolean.class, "disabled-flag", context);
        assertThat(disabledResult.getValue()).isNull();
        assertThat(disabledResult.getReason()).isEqualTo("DISABLED");
    }

    // ========================================================================
    // Concurrency Tests
    // ========================================================================

    @Test
    void testConcurrentEvaluation() throws Exception {
        // N threads evaluating targeting flags simultaneously — verify correctness
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"user-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"default\",\n" +
                "      \"variants\": { \"default\": false, \"premium\": true },\n" +
                "      \"targeting\": {\n" +
                "        \"if\": [\n" +
                "          { \"==\": [{ \"var\": \"email\" }, \"premium@example.com\"] },\n" +
                "          \"premium\", null\n" +
                "        ]\n" +
                "      }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        evaluator.updateState(config);

        int threadCount = 8;
        int iterationsPerThread = 100;
        ExecutorService executor = Executors.newFixedThreadPool(threadCount);
        CountDownLatch startLatch = new CountDownLatch(1);
        List<Future<?>> futures = new ArrayList<>();
        CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();

        for (int t = 0; t < threadCount; t++) {
            final int threadId = t;
            futures.add(executor.submit(() -> {
                try {
                    startLatch.await();
                    for (int i = 0; i < iterationsPerThread; i++) {
                        // Even threads get matching context, odd threads get non-matching
                        MutableContext ctx;
                        if (threadId % 2 == 0) {
                            ctx = new MutableContext("user-" + threadId);
                            ctx.add("email", "premium@example.com");
                        } else {
                            ctx = new MutableContext("user-" + threadId);
                            ctx.add("email", "regular@example.com");
                        }

                        EvaluationResult<Boolean> result = evaluator.evaluateFlag(
                            Boolean.class, "user-flag", ctx);

                        if (threadId % 2 == 0) {
                            assertThat(result.getValue()).isEqualTo(true);
                            assertThat(result.getVariant()).isEqualTo("premium");
                        } else {
                            assertThat(result.getValue()).isEqualTo(false);
                            assertThat(result.getVariant()).isEqualTo("default");
                        }
                    }
                } catch (Throwable e) {
                    errors.add(e);
                }
            }));
        }

        startLatch.countDown();
        for (Future<?> f : futures) {
            f.get(30, TimeUnit.SECONDS);
        }
        executor.shutdown();

        assertThat(errors).isEmpty();
    }

    @Test
    void testConcurrentUpdateAndEvaluate() throws Exception {
        // 1 writer + N readers running simultaneously — verify no exceptions
        String configA = "{\n" +
                "  \"flags\": {\n" +
                "    \"toggle-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false },\n" +
                "      \"targeting\": {\n" +
                "        \"if\": [\n" +
                "          { \"==\": [{ \"var\": \"role\" }, \"admin\"] },\n" +
                "          \"on\", \"off\"\n" +
                "        ]\n" +
                "      }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        String configB = "{\n" +
                "  \"flags\": {\n" +
                "    \"toggle-flag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"off\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false },\n" +
                "      \"targeting\": {\n" +
                "        \"if\": [\n" +
                "          { \"==\": [{ \"var\": \"role\" }, \"admin\"] },\n" +
                "          \"on\", \"off\"\n" +
                "        ]\n" +
                "      }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        evaluator.updateState(configA);

        int readerCount = 4;
        AtomicBoolean running = new AtomicBoolean(true);
        CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
        ExecutorService executor = Executors.newFixedThreadPool(readerCount + 1);
        List<Future<?>> futures = new ArrayList<>();

        // Writer thread: alternates configs
        futures.add(executor.submit(() -> {
            try {
                for (int i = 0; i < 20; i++) {
                    String config = (i % 2 == 0) ? configB : configA;
                    evaluator.updateState(config);
                    Thread.sleep(5);
                }
            } catch (Throwable e) {
                errors.add(e);
            } finally {
                running.set(false);
            }
        }));

        // Reader threads: evaluate continuously
        for (int t = 0; t < readerCount; t++) {
            futures.add(executor.submit(() -> {
                try {
                    MutableContext ctx = new MutableContext("user-1");
                    ctx.add("role", "admin");
                    while (running.get()) {
                        EvaluationResult<Boolean> result = evaluator.evaluateFlag(
                            Boolean.class, "toggle-flag", ctx);
                        // Value should always be true (targeting matches "admin")
                        assertThat(result.getValue()).isEqualTo(true);
                        assertThat(result.getVariant()).isEqualTo("on");
                    }
                } catch (Throwable e) {
                    errors.add(e);
                }
            }));
        }

        for (Future<?> f : futures) {
            f.get(30, TimeUnit.SECONDS);
        }
        executor.shutdown();

        assertThat(errors).isEmpty();
    }

    @Test
    void testPoolSize1() throws EvaluatorException {
        // Regression: single-instance pool still works correctly
        FlagEvaluator singlePool = FlagEvaluator.builder().validationMode(FlagEvaluator.ValidationMode.PERMISSIVE).poolMin(1).poolMax(1).build();
        try {
            assertThat(singlePool.getPoolSize()).isEqualTo(1);

            String config = "{\n" +
                    "  \"flags\": {\n" +
                    "    \"simple-flag\": {\n" +
                    "      \"state\": \"ENABLED\",\n" +
                    "      \"defaultVariant\": \"on\",\n" +
                    "      \"variants\": { \"on\": true, \"off\": false }\n" +
                    "    }\n" +
                    "  }\n" +
                    "}";

            UpdateStateResult updateResult = singlePool.updateState(config);
            assertThat(updateResult.isSuccess()).isTrue();

            EvaluationResult<Boolean> result = singlePool.evaluateFlag(Boolean.class, "simple-flag", "{}");
            assertThat(result.getValue()).isEqualTo(true);
            assertThat(result.getVariant()).isEqualTo("on");
            assertThat(result.getReason()).isEqualTo("STATIC");
        } finally {
            singlePool.close();
        }
    }

    @Test
    void testPoolSizeMatchesPoolMin() {
        FlagEvaluator customPool = FlagEvaluator.builder().validationMode(FlagEvaluator.ValidationMode.PERMISSIVE).poolMin(4).poolMax(4).build();
        try {
            assertThat(customPool.getPoolSize()).isEqualTo(4);
        } finally {
            customPool.close();
        }
    }

    @Test
    void testUpdateStateReturnsFlagSetMetadata() throws EvaluatorException {
        String config = "{\n" +
                "  \"metadata\": {\n" +
                "    \"flagSet\": \"my-flag-set\",\n" +
                "    \"version\": \"1.0.0\",\n" +
                "    \"environment\": \"production\"\n" +
                "  },\n" +
                "  \"flags\": {\n" +
                "    \"someFlag\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true, \"off\": false }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        UpdateStateResult result = evaluator.updateState(config);
        assertThat(result.isSuccess()).isTrue();
        Map<String, Object> meta = evaluator.getFlagSetMetadata();
        assertThat(meta.get("flagSet")).isEqualTo("my-flag-set");
        assertThat(meta.get("version")).isEqualTo("1.0.0");
        assertThat(meta.get("environment")).isEqualTo("production");
    }

    @Test
    void testGetFlagSetMetadataReturnsCachedValue() throws EvaluatorException {
        String config = "{\n" +
                "  \"metadata\": {\n" +
                "    \"owner\": \"team-a\",\n" +
                "    \"priority\": 42\n" +
                "  },\n" +
                "  \"flags\": {\n" +
                "    \"f\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        evaluator.updateState(config);
        Map<String, Object> meta = evaluator.getFlagSetMetadata();
        assertThat(meta).isNotNull();
        assertThat(meta).containsKey("owner");
        assertThat(meta.get("owner")).isEqualTo("team-a");
    }

    @Test
    void testGetFlagSetMetadataEmptyWhenNotPresent() throws EvaluatorException {
        String config = "{\n" +
                "  \"flags\": {\n" +
                "    \"f\": {\n" +
                "      \"state\": \"ENABLED\",\n" +
                "      \"defaultVariant\": \"on\",\n" +
                "      \"variants\": { \"on\": true }\n" +
                "    }\n" +
                "  }\n" +
                "}";

        UpdateStateResult result = evaluator.updateState(config);
        assertThat(result.isSuccess()).isTrue();
        assertThat(evaluator.getFlagSetMetadata()).isNotNull().isEmpty();
    }
}

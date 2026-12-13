package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import dev.openfeature.sdk.MutableContext;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

/**
 * The update result contract (ARCHITECTURE.md, Update result and Flag-set metadata getter): the
 * public result is success, error and changedFlags; the module's plumbing feeds the host caches only.
 */
class UpdateResultContractTest {

    private static final String CONFIG = "{\"metadata\": {\"flagSet\": \"set-a\", \"$internal\": \"x\"},"
            + " \"flags\": {"
            + " \"static\": {\"state\": \"ENABLED\", \"variants\": {\"on\": true}, \"defaultVariant\": \"on\"},"
            + " \"targeted\": {\"state\": \"ENABLED\", \"variants\": {\"on\": true, \"off\": false},"
            + " \"defaultVariant\": \"off\","
            + " \"targeting\": {\"if\": [{\"==\": [{\"var\": \"tier\"}, \"gold\"]}, \"on\", \"off\"]}}}}";

    private static FlagEvaluator evaluator(boolean compileCache) {
        return FlagEvaluator.builder().compileCache(compileCache).build();
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void theResultHasSuccessErrorAndChangedFlags(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache)) {
            UpdateStateResult result = evaluator.updateState(CONFIG);
            assertThat(result.isSuccess()).isTrue();
            assertThat(result.getError()).isNull();
            assertThat(result.getChangedFlags()).containsExactlyInAnyOrder("static", "targeted");
            assertThatThrownBy(() -> result.getChangedFlags().add("x"))
                    .isInstanceOf(UnsupportedOperationException.class);

            UpdateStateResult unchanged = evaluator.updateState(CONFIG);
            assertThat(unchanged.getChangedFlags()).isNotNull().isEmpty();

            // The host caches are still built from the module's output.
            assertThat(evaluator.preEvaluatedFlags()).containsKey("static");
            assertThat(evaluator.requiredContextKeys().get("targeted")).contains("tier");
            if (!compileCache) {
                assertThat(evaluator.flagIndices()).containsKeys("static", "targeted");
            }
            MutableContext gold = new MutableContext().add("tier", "gold");
            assertThat(evaluator.evaluateFlag(Boolean.class, "targeted", gold).getVariant()).isEqualTo("on");
            assertThat(evaluator.evaluateFlag(Boolean.class, "static", new MutableContext()).getReason())
                    .isEqualTo("STATIC");
        }
    }

    /** Two configurations whose keys include U+FFFD and U+1F600 (UTF-16 order differs from code point order). */
    private static final String EXACT_A = "{\"flags\":{\"keep\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"change\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"gone\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false}},\"rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"a@x\"]},\"on\",\"off\"]}},\"same-rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"s@x\"]},\"on\",\"off\"]}},\"\\uFFFD\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"\\uD83D\\uDE00\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}}}}";
    private static final String EXACT_B = "{\"flags\":{\"keep\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"change\":{\"state\":\"DISABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"new\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"b@x\"]},\"on\",\"off\"]}},\"same-rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"s@x\"]},\"on\",\"off\"]}},\"\\uFFFD\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"\\uD83D\\uDE00\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}}}}";

    /**
     * changedFlags exactly, in both modes: every flag on the first load, sorted by code point; a
     * rejected update changes nothing, so the reload is compared with the configuration that kept
     * serving (modified, added and removed flags, unchanged ones absent); the same configuration
     * again changes nothing.
     */
    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void changedFlagsAreExactAcrossARejectedUpdate(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache)) {
            assertThat(evaluator.updateState(EXACT_A).getChangedFlags())
                    .containsExactly("change", "gone", "keep", "rule", "same-rule", "\uFFFD", "\uD83D\uDE00");
            UpdateStateResult rejected = evaluator.updateState("{\"flags\":{\"keep\":");
            assertThat(rejected.isSuccess()).isFalse();
            assertThat(rejected.getChangedFlags()).isEmpty();
            assertThat(evaluator.updateState(EXACT_B).getChangedFlags())
                    .containsExactly("change", "gone", "new", "rule");
            assertThat(evaluator.updateState(EXACT_B).getChangedFlags()).isEmpty();
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void theMetadataGetterIsReadOnlyWithoutDollarKeys(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache)) {
            assertThat(evaluator.getFlagSetMetadata()).isNotNull().isEmpty();

            evaluator.updateState(CONFIG);
            Map<String, Object> md = evaluator.getFlagSetMetadata();
            assertThat(md).isEqualTo(Map.of("flagSet", "set-a"));
            assertThatThrownBy(() -> md.put("flagSet", "mallory"))
                    .isInstanceOf(UnsupportedOperationException.class);

            // A rejected update keeps the metadata.
            assertThat(evaluator.updateState("{\"flags\": {\"bad\": {\"state\": \"NOPE\"}}}").isSuccess()).isFalse();
            assertThat(evaluator.getFlagSetMetadata()).isEqualTo(Map.of("flagSet", "set-a"));
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    @SuppressWarnings("unchecked")
    void nestedMetadataIsReadOnlyToo(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .compileCache(compileCache)
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .build()) {
            evaluator.updateState("{\"metadata\": {\"tags\": {\"team\": \"a\"}, \"list\": [1, {\"x\": 2}]},"
                    + " \"flags\": {}}");
            Map<String, Object> tags = (Map<String, Object>) evaluator.getFlagSetMetadata().get("tags");
            assertThatThrownBy(() -> tags.put("team", "x")).isInstanceOf(UnsupportedOperationException.class);
            List<Object> list = (List<Object>) evaluator.getFlagSetMetadata().get("list");
            assertThatThrownBy(() -> list.add(3)).isInstanceOf(UnsupportedOperationException.class);
            assertThatThrownBy(() -> ((Map<String, Object>) list.get(1)).put("x", 9))
                    .isInstanceOf(UnsupportedOperationException.class);
            assertThat(evaluator.getFlagSetMetadata().get("tags")).isEqualTo(Map.of("team", "a"));
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void setFlagsAndGetChangedKeysReturnsAList(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache)) {
            assertThat(evaluator.setFlagsAndGetChangedKeys(CONFIG)).containsExactlyInAnyOrder("static", "targeted");
            assertThat(evaluator.setFlagsAndGetChangedKeys(CONFIG)).isEqualTo(List.of());
        }
    }
}

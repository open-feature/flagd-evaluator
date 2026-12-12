package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import dev.openfeature.sdk.ErrorCode;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import java.util.Map;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;

/** The Wrapper API Contract's result-only errors, close semantics and coercion (issue #255). */
class ResultOnlyErrorsTest {

    private static final String CONFIG = "{\"$evaluators\":{},\"metadata\":{\"set\":\"a\"},\"flags\":{"
            + "\"obj\":{\"state\":\"ENABLED\",\"defaultVariant\":\"v\",\"metadata\":{\"m\":1},"
            + "\"variants\":{\"v\":{\"a\":1}}},"
            + "\"arr\":{\"state\":\"ENABLED\",\"defaultVariant\":\"v\",\"metadata\":{\"m\":2},"
            + "\"variants\":{\"v\":[1,2]}},"
            + "\"num\":{\"state\":\"ENABLED\",\"defaultVariant\":\"v\","
            + "\"variants\":{\"v\":1.5,\"w\":2.0,\"big\":3000000000}}}}";

    private static FlagEvaluator evaluator(boolean compileCache) {
        return FlagEvaluator.builder().validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1).compileCache(compileCache).build();
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void aRejectedUpdateIsAResultAndKeepsTheStateServing(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            assertThat(ev.updateState(CONFIG).isSuccess()).isTrue();
            UpdateStateResult bad = ev.updateState("not json {");
            assertThat(bad.isSuccess()).isFalse();
            assertThat(bad.getError()).isNotBlank();
            assertThat(bad.getChangedFlags()).isEmpty();
            assertThat(ev.getFlagSetMetadata()).isEqualTo(Map.of("set", "a"));
            assertThat(ev.evaluateFlag(Object.class, "obj", "{}").getErrorCode()).isNull();
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void noConfigurationIsFlagNotFound(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            EvaluationResult<Object> r = ev.evaluateFlag(Object.class, "x", "{}");
            assertThat(r.getReason()).isEqualTo("ERROR");
            assertThat(r.getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
            assertThat(r.getFlagMetadata()).isNotNull();
            assertThat(ev.resolveBooleanValue("x", true, new MutableContext("u")).getErrorCode())
                    .isEqualTo(ErrorCode.FLAG_NOT_FOUND);
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void valueClassAcceptsOnlyObjectsAndMismatchKeepsMetadata(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            ev.updateState(CONFIG);
            MutableContext ctx = new MutableContext("u");
            assertThat(ev.resolveObjectValue("obj", new Value(), ctx).getErrorCode()).isNull();

            ProviderEvaluation<Value> arr = ev.resolveObjectValue("arr", new Value("dflt"), ctx);
            assertThat(arr.getErrorCode()).isEqualTo(ErrorCode.TYPE_MISMATCH);
            assertThat(arr.getReason()).isEqualTo("ERROR");
            assertThat(arr.getValue()).isEqualTo(new Value("dflt"));
            assertThat(arr.getVariant()).isNull();
            assertThat(arr.getFlagMetadata().getInteger("m")).isEqualTo(2);

            EvaluationResult<Value> viaEvaluate = ev.evaluateFlag(Value.class, "arr", "{}");
            assertThat(viaEvaluate.getErrorCode()).isEqualTo("TYPE_MISMATCH");
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void integerCoercionIsLosslessOrFails(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            ev.updateState(CONFIG);
            MutableContext ctx = new MutableContext("u");
            assertThat(ev.resolveIntegerValue("num", 7, ctx).getErrorCode()).isEqualTo(ErrorCode.TYPE_MISMATCH); // 1.5
            assertThat(ev.resolveDoubleValue("num", 7.0, ctx).getValue()).isEqualTo(1.5);
            assertThat(ev.resolveBooleanValue("num", true, ctx).getErrorCode()).isEqualTo(ErrorCode.TYPE_MISMATCH);
            assertThat(ev.resolveStringValue("num", "s", ctx).getErrorCode()).isEqualTo(ErrorCode.TYPE_MISMATCH);
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void resultsAreFreshCopies(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            ev.updateState(CONFIG);
            EvaluationResult<Object> a = ev.evaluateFlag(Object.class, "obj", "{}");
            EvaluationResult<Object> b = ev.evaluateFlag(Object.class, "obj", "{}");
            assertThat(a).isNotSameAs(b);
            a.setValue("mutated");
            assertThat(b.getValue()).isNotEqualTo("mutated");
            assertThat(ev.evaluateFlag(Object.class, "obj", "{}").getValue()).isEqualTo(b.getValue());
        }
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void closeIsIdempotentAndEverythingThrowsAfterwards(boolean compileCache) {
        FlagEvaluator ev = evaluator(compileCache);
        ev.updateState(CONFIG);
        ev.close();
        ev.close();
        assertThatThrownBy(() -> ev.evaluateFlag(Object.class, "obj", "{}")).isInstanceOf(IllegalStateException.class);
        assertThatThrownBy(() -> ev.resolveBooleanValue("obj", true, new MutableContext("u")))
                .isInstanceOf(IllegalStateException.class);
        assertThatThrownBy(() -> ev.updateState(CONFIG)).isInstanceOf(IllegalStateException.class);
    }

    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void callerMisuseThrows(boolean compileCache) {
        try (FlagEvaluator ev = evaluator(compileCache)) {
            assertThatThrownBy(() -> ev.updateState(null)).isInstanceOf(IllegalArgumentException.class);
            assertThatThrownBy(() -> ev.evaluateFlag(Object.class, null, "{}"))
                    .isInstanceOf(IllegalArgumentException.class);
        }
    }
}

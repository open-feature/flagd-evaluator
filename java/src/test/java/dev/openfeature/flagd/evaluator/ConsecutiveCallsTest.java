package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import dev.openfeature.flagd.evaluator.unified.UnifiedFixtures;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.function.Function;
import org.junit.jupiter.api.Test;

/** Argument reuse on one pool instance (#386), in both artifacts. */
class ConsecutiveCallsTest {

    /**
     * One instance (poolMin = poolMax = 1) reuses its argument array across calls (#386):
     * consecutive calls with different flag indices, hashes and context lengths (including no
     * context) give each call's own result, on both backends (in the redline artifact; in the
     * bytecode artifact both runs use the bytecode) and in both modes. Expected: each call alone on
     * a fresh evaluator.
     */
    @Test
    void consecutiveCallsWithDifferentArgumentsOnOneInstance() {
        List<Function<FlagEvaluator, String>> calls = List.of(
                e -> describe(e.resolveBooleanValue("targeted-access", false, UnifiedFixtures.smallContext())),
                e -> describe(e.resolveStringValue("ab-test", "none", UnifiedFixtures.smallContext())),
                e -> describe(e.resolveBooleanValue("targeted-access", false, UnifiedFixtures.emptyContext())),
                e -> describe(e.resolveBooleanValue("semver-gate", false, UnifiedFixtures.smallWithVersionContext())),
                e -> describe(e.resolveBooleanValue("targeted-access", false, UnifiedFixtures.largeContext())),
                e -> describe(e.resolveBooleanValue("semver-gate", false, UnifiedFixtures.smallContext())));
        for (boolean compileCache : new boolean[] {false, true}) {
            List<String> expected = new ArrayList<>();
            for (Function<FlagEvaluator, String> call : calls) {
                try (FlagEvaluator alone = oneInstance(false, compileCache)) {
                    expected.add(call.apply(alone));
                }
            }
            assertThat(new HashSet<>(expected)).as("the calls differ in their results").hasSizeGreaterThan(1);
            for (boolean bytecode : new boolean[] {false, true}) {
                try (FlagEvaluator evaluator = oneInstance(bytecode, compileCache)) {
                    for (int round = 0; round < 3; round++) {
                        for (int i = 0; i < calls.size(); i++) {
                            // Alternate directions, so each call follows a different one each round.
                            int k = round % 2 == 0 ? i : calls.size() - 1 - i;
                            assertThat(calls.get(k).apply(evaluator))
                                    .as("call %d, round %d, bytecode %s, compile cache %s", k, round, bytecode,
                                            compileCache)
                                    .isEqualTo(expected.get(k));
                        }
                    }
                }
            }
        }
    }

    private static FlagEvaluator oneInstance(boolean bytecode, boolean compileCache) {
        FlagEvaluator evaluator = FlagEvaluator.builder().poolMin(1).poolMax(1).compileCache(compileCache)
                .bytecode(bytecode).build();
        assertThat(evaluator.updateState(UnifiedFixtures.flagsJson()).isSuccess()).isTrue();
        return evaluator;
    }

    private static String describe(dev.openfeature.sdk.ProviderEvaluation<?> r) {
        return r.getValue() + "/" + r.getVariant() + "/" + r.getReason() + "/" + r.getErrorCode();
    }
}

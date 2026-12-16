package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import dev.openfeature.sdk.ImmutableMetadata;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import org.junit.jupiter.api.Test;

/**
 * The direct {@link ProviderEvaluation} of a binary code ({@link BinaryResult#toProviderEvaluation},
 * #386) against the general path it skips (decode, then the typed conversion of
 * {@code resolveTyped}): for every code shape, every value kind and every requested type, the
 * direct path either declines (null) or builds an equal result.
 */
class DirectProviderEvaluationTest {

    private static final Class<?>[] TYPES = {Boolean.class, String.class, Integer.class, Double.class, Value.class};
    private static final Object[] DEFAULTS = {Boolean.FALSE, "default", -1, -1.5, new Value("default")};

    /** Variant tables: two variants each, with and without metadata. */
    private static List<BinaryResult.Flag> flags() {
        Map<String, Object> object = new LinkedHashMap<>();
        object.put("a", 1);
        object.put("b", List.of("x", "y"));
        List<List<Object>> tables = List.of(
                List.of(true, false),
                List.of("on", "off"),
                List.of(1, 2),
                List.of(1.5, 2.0),
                List.<Object>of(1, 2.0),          // Integer and Double: no cross-type shortcut
                List.<Object>of(1L, 3_000_000_000L),
                List.<Object>of(object, List.of(1, 2)),
                Arrays.asList(null, "set"));       // a null value
        ImmutableMetadata metadata = ImmutableMetadata.builder().addString("team", "a").addInteger("n", 1).build();
        Map<String, Object> rawMetadata = new LinkedHashMap<>();
        rawMetadata.put("team", "a");
        rawMetadata.put("n", 1);
        List<BinaryResult.Flag> flags = new ArrayList<>();
        for (List<Object> values : tables) {
            List<String> names = List.of("first", "second");
            flags.add(new BinaryResult.Flag(names, values, null, null));
            flags.add(new BinaryResult.Flag(names, values, metadata, rawMetadata));
        }
        return flags;
    }

    /** Every reason (0–7) × error code (0–7) × variant (0, 1, out of range, none) × message bit × sign bit. */
    private static List<Integer> codes() {
        List<Integer> codes = new ArrayList<>();
        int[] variants = {0, 1, 2, BinaryResult.NO_VARIANT};
        for (int reason = 0; reason < 8; reason++) {
            for (int error = 0; error < 8; error++) {
                for (int variant : variants) {
                    int base = (reason << BinaryResult.REASON_SHIFT) | (error << BinaryResult.ERROR_SHIFT) | variant;
                    codes.add(base);
                    codes.add(base | BinaryResult.HAS_MESSAGE);
                    codes.add(base | 0x8000_0000);
                }
            }
        }
        return codes;
    }

    @Test
    @SuppressWarnings("unchecked")
    void theDirectPathDeclinesOrEqualsTheGeneralPath() {
        int compared = 0;
        int[] directPerType = new int[TYPES.length];
        for (BinaryResult.Flag flag : flags()) {
            for (int code : codes()) {
                for (int t = 0; t < TYPES.length; t++) {
                    Class<Object> type = (Class<Object>) TYPES[t];
                    ProviderEvaluation<Object> direct = BinaryResult.toProviderEvaluation(code, flag, type);
                    if (direct == null) {
                        continue;
                    }
                    // A message would need the module: the direct path must never take such a code.
                    assertThat(BinaryResult.hasMessage(code)).as("code 0x%x", code).isFalse();
                    EvaluationResult<Object> decoded = FlagEvaluator.binaryResultWithMessage(code, flag, null);
                    ProviderEvaluation<Object> general = FlagEvaluator.typedEvaluation(decoded, type, DEFAULTS[t]);
                    assertThat(direct)
                            .as("code 0x%x, type %s, values %s", code, type.getSimpleName(),
                                    Arrays.toString(flag.values))
                            .isEqualTo(general);
                    compared++;
                    directPerType[t]++;
                }
            }
        }
        assertThat(compared).isPositive();
        // Boolean, String, Integer, Double take the shortcut; Value never does (it converts maps).
        assertThat(directPerType[0]).isPositive();
        assertThat(directPerType[1]).isPositive();
        assertThat(directPerType[2]).isPositive();
        assertThat(directPerType[3]).isPositive();
        assertThat(directPerType[4]).isZero();
    }

    @Test
    void theDirectPathTakesTheCommonSuccessShapes() {
        BinaryResult.Flag flag = new BinaryResult.Flag(List.of("on", "off"), List.of(true, false), null, null);
        int targetingMatch = 2 << BinaryResult.REASON_SHIFT;
        ProviderEvaluation<Boolean> direct = BinaryResult.toProviderEvaluation(targetingMatch | 1, flag, Boolean.class);
        assertThat(direct).isNotNull();
        assertThat(direct.getValue()).isFalse();
        assertThat(direct.getVariant()).isEqualTo("off");
        assertThat(direct.getReason()).isEqualTo("TARGETING_MATCH");
        assertThat(direct.getErrorCode()).isNull();
        assertThat(direct.getFlagMetadata()).isSameAs(ImmutableMetadata.EMPTY);
        // FALLBACK with a variant is reported as DEFAULT, as on the general path
        int fallback = 5 << BinaryResult.REASON_SHIFT;
        assertThat(BinaryResult.toProviderEvaluation(fallback, flag, Boolean.class).getReason()).isEqualTo("DEFAULT");
    }
}

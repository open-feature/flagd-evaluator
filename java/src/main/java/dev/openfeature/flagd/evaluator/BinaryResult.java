package dev.openfeature.flagd.evaluator;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.openfeature.sdk.ImmutableMetadata;
import dev.openfeature.sdk.ProviderEvaluation;

import java.util.ArrayList;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

/**
 * The binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md).
 *
 * <p>{@code evaluate_by_index_bin}, {@code eval_cached_bin} and {@code eval_compile_bin} return one
 * non-negative {@code i32} instead of a JSON result: the variant index in bits 0–23, the reason in
 * 24–26, the error code in 27–29 and a has-message flag in bit 30. The host rebuilds the result
 * from the code and the flag's {@link Flag variant table entry}.
 *
 * <p>The message of a code with the flag set is the error message when the code has an error code.
 * Without one, the result came from a {@code resolve} targeting result, and the message is its
 * extras, {@code {"reason":..., "metadata":{...}}} (both optional): the reason replaces the
 * reported reason as is, and the metadata is merged over the table's (see {@link #applyExtras}).
 */
final class BinaryResult {

    static final int VARIANT_MASK = 0xFFFFFF;
    static final int NO_VARIANT = 0xFFFFFF;
    static final int REASON_SHIFT = 24;
    static final int ERROR_SHIFT = 27;
    static final int FIELD_MASK = 0x7;
    static final int HAS_MESSAGE = 1 << 30;
    /** {@code eval_cached_bin}: the hash is not cached (reason field 7, no variant). */
    static final int CACHE_MISS = 0x07FFFFFF;

    /** Reason codes 0–5; 6 is unassigned, 7 is not a reason. */
    private static final String[] REASONS = {
        "STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "ERROR", "FALLBACK", null, null};
    /** Error codes 1–5; 0 is "no error", 6–7 are unassigned. */
    private static final String[] ERROR_CODES = {
        null, "FLAG_NOT_FOUND", "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL", "INVALID_CONTEXT", null, null};

    private BinaryResult() {
    }

    /**
     * A flag's variant table entry: variant names and values in the core's order (byte-wise over
     * UTF-8; never re-sorted on the host) and the merged flag metadata.
     */
    static final class Flag {
        final String[] names;
        final Object[] values;
        /** Per variant: the value is a map or list, handed out as a copy per result. */
        final boolean[] copy;
        /** Null when the flag has no metadata. Immutable, so it is shared. */
        final ImmutableMetadata flagMetadata;
        /** The metadata as bound from JSON, the base of a {@code resolve} result's metadata. */
        final Map<String, Object> rawMetadata;

        Flag(List<String> names, List<Object> values, ImmutableMetadata flagMetadata,
             Map<String, Object> rawMetadata) {
            this.names = names.toArray(new String[0]);
            this.values = values.toArray();
            this.copy = new boolean[this.values.length];
            for (int i = 0; i < this.values.length; i++) {
                copy[i] = this.values[i] instanceof Map || this.values[i] instanceof List;
            }
            this.flagMetadata = flagMetadata;
            this.rawMetadata = rawMetadata;
        }

        /**
         * A flag entry of the {@code load_flags} response: {@code {"key", "variants": [[name, value],
         * ...], "flagMetadata"?, ...}}. Values and metadata are bound exactly as the pre-evaluated
         * results are, so both kinds of result are equal for equal flags.
         */
        static Flag fromTableEntry(ObjectMapper mapper, JsonNode entry) throws JsonProcessingException {
            JsonNode variants = entry.path("variants");
            List<String> names = new ArrayList<>(variants.size());
            List<Object> values = new ArrayList<>(variants.size());
            for (JsonNode pair : variants) {
                names.add(pair.get(0).asText());
                values.add(value(mapper, pair.get(1)));
            }
            JsonNode metadata = entry.get("flagMetadata");
            return new Flag(names, values, metadata(mapper, metadata), rawMetadata(mapper, metadata));
        }

        /**
         * The entry of a compile-cache flag, from its {@code prepare_flags} payload: variants in
         * the order of the payload's {@code variants} object (the core writes it sorted byte-wise
         * over UTF-8; Jackson keeps that order), metadata = the payload's {@code metadata}.
         */
        static Flag fromPayload(ObjectMapper mapper, JsonNode payload) throws JsonProcessingException {
            JsonNode variants = payload.path("variants");
            List<String> names = new ArrayList<>(variants.size());
            List<Object> values = new ArrayList<>(variants.size());
            java.util.Iterator<Map.Entry<String, JsonNode>> it = variants.fields();
            while (it.hasNext()) {
                Map.Entry<String, JsonNode> e = it.next();
                names.add(e.getKey());
                values.add(value(mapper, e.getValue()));
            }
            JsonNode metadata = payload.get("metadata");
            return new Flag(names, values, metadata(mapper, metadata), rawMetadata(mapper, metadata));
        }

        private static Object value(ObjectMapper mapper, JsonNode node) throws JsonProcessingException {
            return node == null || node.isNull() ? null : mapper.treeToValue(node, Object.class);
        }

        private static ImmutableMetadata metadata(ObjectMapper mapper, JsonNode node)
                throws JsonProcessingException {
            if (node == null || node.isNull() || (node.isObject() && node.size() == 0)) {
                return null;
            }
            return mapper.treeToValue(node, ImmutableMetadata.class);
        }

        @SuppressWarnings("unchecked")
        private static Map<String, Object> rawMetadata(ObjectMapper mapper, JsonNode node)
                throws JsonProcessingException {
            if (node == null || node.isNull() || (node.isObject() && node.size() == 0)) {
                return null;
            }
            return java.util.Collections.unmodifiableMap(mapper.treeToValue(node, Map.class));
        }
    }

    /**
     * Rebuilds the result a code stands for, except the error message: when {@link #hasMessage}
     * is true, the caller sets it from {@code binary_result_message}. Returns null for a code that
     * does not fit the layout or the table (the caller then reports a GENERAL error).
     */
    @SuppressWarnings("unchecked")
    static <T> EvaluationResult<T> decode(int code, Flag flag) {
        if (code < 0) {
            return null;
        }
        String reason = REASONS[(code >>> REASON_SHIFT) & FIELD_MASK];
        if (reason == null) {
            return null;
        }
        int errorBits = (code >>> ERROR_SHIFT) & FIELD_MASK;
        String errorCode = ERROR_CODES[errorBits];
        if (errorBits != 0 && errorCode == null) {
            return null;
        }
        int index = code & VARIANT_MASK;
        EvaluationResult<T> result = new EvaluationResult<>();
        if (index != NO_VARIANT) {
            if (index >= flag.names.length) {
                return null;
            }
            Object value = flag.values[index];
            result.setValue((T) (flag.copy[index] ? copyJson(value) : value));
            result.setVariant(flag.names[index]);
        }
        result.setReason(reason);
        if (errorCode != null) {
            result.setErrorCode(errorCode);
        }
        if (flag.flagMetadata != null && carriesMetadata(reason)) {
            result.setFlagMetadata(flag.flagMetadata);
        }
        return result;
    }

    /**
     * The {@link ProviderEvaluation} of a typed resolution built straight from a code, for the
     * common case only (#386): a variant, no error, no message, a reason other than ERROR, and a
     * table value whose class is exactly {@code type} (Boolean, String, Integer, Double: immutable,
     * so shared, never copied). Equal to what the general path (decode, then the typed
     * conversion) builds for such a code. Returns null for anything else; the caller then takes
     * the general path.
     */
    @SuppressWarnings("unchecked")
    static <T> ProviderEvaluation<T> toProviderEvaluation(int code, Flag flag, Class<T> type) {
        if ((code & (0x8000_0000 | HAS_MESSAGE | (FIELD_MASK << ERROR_SHIFT))) != 0) {
            return null;
        }
        String reason = REASONS[(code >>> REASON_SHIFT) & FIELD_MASK];
        if (reason == null || reason == REASONS[4]) {
            return null;
        }
        int index = code & VARIANT_MASK;
        if (index == NO_VARIANT || index >= flag.names.length) {
            return null;
        }
        Object value = flag.values[index];
        if (value == null || value.getClass() != type) {
            return null;
        }
        ImmutableMetadata metadata = flag.flagMetadata != null && carriesMetadata(reason)
                ? flag.flagMetadata : ImmutableMetadata.EMPTY;
        return new ProviderEvaluation<>((T) value, flag.names[index], FlagEvaluator.normalizeReason(reason),
                null, null, metadata);
    }

    static boolean hasMessage(int code) {
        return (code & HAS_MESSAGE) != 0;
    }

    /** Whether the code carries {@code resolve} extras: the message flag without an error code. */
    static boolean hasExtras(int code) {
        return (code & HAS_MESSAGE) != 0 && ((code >>> ERROR_SHIFT) & FIELD_MASK) == 0;
    }

    /**
     * Applies the extras of a {@code resolve} result (the message of a code for which
     * {@link #hasExtras} is true) to the decoded result: the rule's reason replaces the reason as
     * is (no FALLBACK to DEFAULT mapping), and the rule's metadata is merged over a copy of the
     * table's metadata into a new {@link ImmutableMetadata}, numbers bound as the table's are.
     *
     * @return false when the message is not the documented extras JSON
     */
    @SuppressWarnings("unchecked")
    static boolean applyExtras(EvaluationResult<?> result, String message, Flag flag, ObjectMapper mapper) {
        final JsonNode extras;
        try {
            extras = mapper.readTree(message);
        } catch (JsonProcessingException e) {
            return false;
        }
        if (extras == null || !extras.isObject()) {
            return false;
        }
        JsonNode reason = extras.get("reason");
        JsonNode metadata = extras.get("metadata");
        if ((reason != null && !reason.isTextual()) || (metadata != null && !metadata.isObject())) {
            return false;
        }
        if (reason != null) {
            result.setReason(reason.asText());
        }
        if (metadata != null) {
            Map<String, Object> merged = flag.rawMetadata != null
                    ? new LinkedHashMap<>(flag.rawMetadata) : new LinkedHashMap<>();
            try {
                merged.putAll(mapper.treeToValue(metadata, Map.class));
            } catch (JsonProcessingException e) {
                return false;
            }
            result.setFlagMetadata(mapper.convertValue(merged, ImmutableMetadata.class));
        }
        return true;
    }

    private static boolean carriesMetadata(String reason) {
        // Identity comparison: reason is one of the REASONS constants.
        return reason == REASONS[0] || reason == REASONS[1] || reason == REASONS[2] || reason == REASONS[3]
                || reason == REASONS[5];
    }

    /** Deep copy of a JSON value as Jackson binds it (maps, lists, immutable scalars). */
    @SuppressWarnings("unchecked")
    static Object copyJson(Object value) {
        if (value instanceof Map) {
            Map<String, Object> map = (Map<String, Object>) value;
            Map<String, Object> out = new LinkedHashMap<>(Math.max(4, map.size() * 2));
            for (Map.Entry<String, Object> e : map.entrySet()) {
                out.put(e.getKey(), copyJson(e.getValue()));
            }
            return out;
        }
        if (value instanceof List) {
            List<Object> list = (List<Object>) value;
            List<Object> out = new ArrayList<>(list.size());
            for (Object item : list) {
                out.add(copyJson(item));
            }
            return out;
        }
        return value;
    }
}

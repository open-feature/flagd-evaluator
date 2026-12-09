package dev.openfeature.flagd.evaluator;

import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.openfeature.sdk.ImmutableMetadata;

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
    /** Error codes 1–4; 0 is "no error", 5–7 are unassigned. */
    private static final String[] ERROR_CODES = {
        null, "FLAG_NOT_FOUND", "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL", null, null, null};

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

        Flag(List<String> names, List<Object> values, ImmutableMetadata flagMetadata) {
            this.names = names.toArray(new String[0]);
            this.values = values.toArray();
            this.copy = new boolean[this.values.length];
            for (int i = 0; i < this.values.length; i++) {
                copy[i] = this.values[i] instanceof Map || this.values[i] instanceof List;
            }
            this.flagMetadata = flagMetadata;
        }

        /**
         * An entry of the {@code variant_table} export: {@code {"key", "variants": [[name, value],
         * ...], "flagMetadata"?}}. Values and metadata are bound exactly as the JSON result
         * decoder binds them, so both paths return equal results.
         */
        static Flag fromTableEntry(ObjectMapper mapper, JsonNode entry) throws JsonProcessingException {
            JsonNode variants = entry.path("variants");
            List<String> names = new ArrayList<>(variants.size());
            List<Object> values = new ArrayList<>(variants.size());
            for (JsonNode pair : variants) {
                names.add(pair.get(0).asText());
                values.add(value(mapper, pair.get(1)));
            }
            return new Flag(names, values, metadata(mapper, entry.get("flagMetadata")));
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
            return new Flag(names, values, metadata(mapper, payload.get("metadata")));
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
    }

    /**
     * Rebuilds the result a code stands for, equal field for field to the JSON result of the same
     * evaluation, except the error message: when {@link #hasMessage} is true, the caller sets it
     * from {@code binary_result_message}. Returns null for a code that does not fit the layout or
     * the table (the caller then uses the JSON path).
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

    static boolean hasMessage(int code) {
        return (code & HAS_MESSAGE) != 0;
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

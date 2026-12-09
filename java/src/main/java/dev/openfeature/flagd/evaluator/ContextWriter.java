package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.Structure;
import dev.openfeature.sdk.Value;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;
import java.util.Set;

/**
 * Writes the filtered, host-enriched evaluation context as UTF-8 JSON straight into a reusable
 * byte buffer, ready for one bulk copy into WASM memory.
 *
 * <p>Produces the same JSON document as
 * {@link dev.openfeature.flagd.evaluator.jackson.EvaluationContextSerializer#serializeFiltered}
 * (the flag's required keys, then {@code targetingKey}, then {@code $flagd.flagKey} and
 * {@code $flagd.timestamp}), without Jackson, without an intermediate {@code String} and without
 * a second UTF-8 encoding pass. The per-flag parts that never change (the key names and the
 * {@code $flagd} prefix) are encoded once, in {@link Plan}.
 *
 * <p>Not thread-safe: a buffer belongs to one WASM instance, which one thread holds at a time.
 */
final class ContextWriter {

    private static final byte[] TARGETING_KEY_FIELD = "\"targetingKey\":".getBytes(StandardCharsets.UTF_8);
    private static final byte[] NULL = {'n', 'u', 'l', 'l'};
    private static final byte[] TRUE = {'t', 'r', 'u', 'e'};
    private static final byte[] FALSE = {'f', 'a', 'l', 's', 'e'};
    private static final byte[] HEX = "0123456789ABCDEF".getBytes(StandardCharsets.US_ASCII);

    /** The precomputed, immutable part of a flag's context document. */
    static final class Plan {
        final String[] keys;        // required context keys, without $flagd*
        final byte[][] fieldNames;  // "key": for each of keys, UTF-8
        final boolean targetingKeyRequired;
        final byte[] flagdPrefix;   // "$flagd":{"flagKey":"<flagKey>","timestamp":

        Plan(String flagKey, Set<String> requiredKeys) {
            List<String> ks = new ArrayList<>(requiredKeys.size());
            for (String k : requiredKeys) {
                if (!k.startsWith("$flagd")) {
                    ks.add(k);
                }
            }
            this.keys = ks.toArray(new String[0]);
            this.fieldNames = new byte[keys.length][];
            for (int i = 0; i < keys.length; i++) {
                ContextWriter w = new ContextWriter(keys[i].length() + 8);
                w.string(keys[i]);
                w.put((byte) ':');
                fieldNames[i] = w.toByteArray();
            }
            this.targetingKeyRequired = requiredKeys.contains("targetingKey");
            ContextWriter w = new ContextWriter(flagKey.length() + 40);
            w.ascii("\"$flagd\":{\"flagKey\":");
            w.string(flagKey);
            w.ascii(",\"timestamp\":");
            this.flagdPrefix = w.toByteArray();
        }
    }

    private byte[] buf;
    private int len;

    ContextWriter(int initialCapacity) {
        this.buf = new byte[Math.max(16, initialCapacity)];
    }

    /** The internal buffer; valid up to {@link #length()}. */
    byte[] buffer() {
        return buf;
    }

    int length() {
        return len;
    }

    byte[] toByteArray() {
        return Arrays.copyOf(buf, len);
    }

    /**
     * Replaces the buffer content with the flag's context document.
     *
     * @return the document length in bytes
     */
    int write(Plan plan, EvaluationContext ctx, long timestampSeconds) {
        len = 0;
        put((byte) '{');
        String[] keys = plan.keys;
        for (int i = 0; i < keys.length; i++) {
            Value value = ctx.getValue(keys[i]);
            if (value != null) {
                put(plan.fieldNames[i]);
                value(value);
                put((byte) ',');
            } else if ("targetingKey".equals(keys[i])) {
                put(plan.fieldNames[i]);
                targetingKey(ctx);
                put((byte) ',');
            }
        }
        if (!plan.targetingKeyRequired) {
            put(TARGETING_KEY_FIELD);
            targetingKey(ctx);
            put((byte) ',');
        }
        put(plan.flagdPrefix);
        ascii(Long.toString(timestampSeconds));
        put((byte) '}');
        put((byte) '}');
        return len;
    }

    /**
     * Replaces the buffer content with the whole context, enriched like {@link #write}: every
     * attribute except {@code targetingKey} and {@code $flagd} (a caller's {@code $flagd} is
     * replaced, as the WASM module does), then {@code targetingKey} ("" when absent) and
     * {@code $flagd}. For flags whose required context keys are unknown.
     *
     * @return the document length in bytes
     */
    int writeFull(String flagKey, EvaluationContext ctx, long timestampSeconds) {
        len = 0;
        put((byte) '{');
        for (String key : ctx.keySet()) {
            if ("targetingKey".equals(key) || "$flagd".equals(key)) {
                continue;
            }
            string(key);
            put((byte) ':');
            value(ctx.getValue(key));
            put((byte) ',');
        }
        put(TARGETING_KEY_FIELD);
        targetingKey(ctx);
        ascii(",\"$flagd\":{\"flagKey\":");
        string(flagKey);
        ascii(",\"timestamp\":");
        ascii(Long.toString(timestampSeconds));
        put((byte) '}');
        put((byte) '}');
        return len;
    }

    /**
     * Replaces the buffer content with the flag's filtered context <b>without</b> {@code $flagd}
     * and without a defaulted {@code targetingKey} (prototype, #135): the module adds both, with
     * the timestamp passed to {@code evaluate_by_index_bin_ts}. A missing value is left out.
     *
     * @return the document length in bytes (0 when no required key is set: no context)
     */
    int writeNoFlagd(Plan plan, EvaluationContext ctx) {
        len = 0;
        put((byte) '{');
        String[] keys = plan.keys;
        for (int i = 0; i < keys.length; i++) {
            Value value = ctx.getValue(keys[i]);
            if (value != null) {
                put(plan.fieldNames[i]);
                value(value);
                put((byte) ',');
            } else if ("targetingKey".equals(keys[i]) && ctx.getTargetingKey() != null) {
                put(plan.fieldNames[i]);
                targetingKey(ctx);
                put((byte) ',');
            }
        }
        return close();
    }

    /**
     * Replaces the buffer content with the whole context, without {@code $flagd} (prototype, see
     * {@link #writeNoFlagd}).
     *
     * @return the document length in bytes (0 for an empty context)
     */
    int writeFullNoFlagd(EvaluationContext ctx) {
        len = 0;
        put((byte) '{');
        for (String key : ctx.keySet()) {
            if ("$flagd".equals(key)) {
                continue;
            }
            Value value = "targetingKey".equals(key) ? null : ctx.getValue(key);
            string(key);
            put((byte) ':');
            if (value != null) {
                value(value);
            } else {
                targetingKey(ctx);
            }
            put((byte) ',');
        }
        if (!ctx.keySet().contains("targetingKey") && ctx.getTargetingKey() != null) {
            put(TARGETING_KEY_FIELD);
            targetingKey(ctx);
            put((byte) ',');
        }
        return close();
    }

    /** Ends an object written as fields each followed by a comma; empty: no document. */
    private int close() {
        if (len == 1) {
            len = 0;
            return 0;
        }
        buf[len - 1] = '}';
        return len;
    }

    /** Replaces the buffer content with the given bytes. */
    int copyOf(byte[] bytes) {
        len = 0;
        put(bytes);
        return len;
    }

    private void targetingKey(EvaluationContext ctx) {
        String tk = ctx.getTargetingKey();
        string(tk != null ? tk : "");
    }

    // Mirrors EvaluationContextSerializer.writeValue (and Jackson's defaults) exactly.
    private void value(Value value) {
        if (value == null || value.isNull()) {
            put(NULL);
        } else if (value.isBoolean()) {
            put(value.asBoolean() ? TRUE : FALSE);
        } else if (value.isNumber()) {
            double d = value.asDouble();
            if (d == Math.floor(d) && !Double.isInfinite(d)) {
                ascii(Long.toString((long) d));
            } else if (Double.isNaN(d) || Double.isInfinite(d)) {
                // Jackson quotes non-finite numbers by default (QUOTE_NON_NUMERIC_NUMBERS).
                put((byte) '"');
                ascii(Double.toString(d));
                put((byte) '"');
            } else {
                ascii(Double.toString(d));
            }
        } else if (value.isString()) {
            string(value.asString());
        } else if (value.isList()) {
            put((byte) '[');
            boolean first = true;
            for (Value item : value.asList()) {
                if (!first) {
                    put((byte) ',');
                }
                first = false;
                value(item);
            }
            put((byte) ']');
        } else if (value.isStructure()) {
            put((byte) '{');
            boolean first = true;
            Structure structure = value.asStructure();
            for (String key : structure.keySet()) {
                if (!first) {
                    put((byte) ',');
                }
                first = false;
                string(key);
                put((byte) ':');
                value(structure.getValue(key));
            }
            put((byte) '}');
        } else {
            put(NULL);
        }
    }

    private void ensure(int extra) {
        if (len + extra > buf.length) {
            buf = Arrays.copyOf(buf, Math.max(len + extra, buf.length * 2));
        }
    }

    private void put(byte b) {
        ensure(1);
        buf[len++] = b;
    }

    private void put(byte[] bytes) {
        ensure(bytes.length);
        System.arraycopy(bytes, 0, buf, len, bytes.length);
        len += bytes.length;
    }

    /** Appends a string known to be ASCII without characters that need escaping. */
    private void ascii(String s) {
        int n = s.length();
        ensure(n);
        for (int i = 0; i < n; i++) {
            buf[len++] = (byte) s.charAt(i);
        }
    }

    /** Appends a JSON string literal, UTF-8 encoded, escaped like Jackson's default generator. */
    void string(String s) {
        int n = s.length();
        ensure(n * 6 + 2); // worst case: every char escaped as uXXXX
        byte[] a = buf;
        int p = len;
        a[p++] = '"';
        for (int i = 0; i < n; i++) {
            char c = s.charAt(i);
            if (c < 0x80) {
                if (c >= 0x20 && c != '"' && c != '\\') {
                    a[p++] = (byte) c;
                    continue;
                }
                a[p++] = '\\';
                switch (c) {
                    case '"': a[p++] = '"'; break;
                    case '\\': a[p++] = '\\'; break;
                    case '\n': a[p++] = 'n'; break;
                    case '\r': a[p++] = 'r'; break;
                    case '\t': a[p++] = 't'; break;
                    case '\b': a[p++] = 'b'; break;
                    case '\f': a[p++] = 'f'; break;
                    default:
                        a[p++] = 'u';
                        a[p++] = '0';
                        a[p++] = '0';
                        a[p++] = HEX[c >> 4];
                        a[p++] = HEX[c & 0xF];
                }
            } else if (c < 0x800) {
                a[p++] = (byte) (0xC0 | (c >> 6));
                a[p++] = (byte) (0x80 | (c & 0x3F));
            } else if (Character.isSurrogate(c)) {
                if (Character.isHighSurrogate(c) && i + 1 < n && Character.isLowSurrogate(s.charAt(i + 1))) {
                    int cp = Character.toCodePoint(c, s.charAt(++i));
                    a[p++] = (byte) (0xF0 | (cp >> 18));
                    a[p++] = (byte) (0x80 | ((cp >> 12) & 0x3F));
                    a[p++] = (byte) (0x80 | ((cp >> 6) & 0x3F));
                    a[p++] = (byte) (0x80 | (cp & 0x3F));
                } else {
                    // Unpaired surrogate: not encodable as UTF-8; write U+FFFD.
                    a[p++] = (byte) 0xEF;
                    a[p++] = (byte) 0xBF;
                    a[p++] = (byte) 0xBD;
                }
            } else {
                a[p++] = (byte) (0xE0 | (c >> 12));
                a[p++] = (byte) (0x80 | ((c >> 6) & 0x3F));
                a[p++] = (byte) (0x80 | (c & 0x3F));
            }
        }
        a[p++] = '"';
        len = p;
    }
}

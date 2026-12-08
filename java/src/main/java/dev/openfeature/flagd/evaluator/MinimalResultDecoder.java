package dev.openfeature.flagd.evaluator;

import java.nio.charset.StandardCharsets;
import java.util.Arrays;

/**
 * Minimal, allocation-light decoder for the WASM evaluation result JSON, used to bypass
 * Jackson on the hot path.
 *
 * <p>The WASM module serializes a small, flat result object
 * ({@code {"value":..,"variant":"..","reason":".."}} plus optional error/metadata fields).
 * For the common primitive case — a Boolean or String value with only the
 * {@code value}/{@code variant}/{@code reason} fields and no escape sequences — this scans
 * the raw UTF-8 bytes directly and builds the {@link EvaluationResult} without Jackson.
 *
 * <p>It is deliberately conservative: <b>any</b> deviation from that simple shape
 * (object/array values, numeric/{@code Value} types, {@code errorCode}/{@code errorMessage}/
 * {@code flagMetadata} fields, string escapes, or malformed input) returns {@code null}, and
 * the caller falls back to the full Jackson parse over the same bytes. This keeps behavior
 * identical to Jackson for everything it does not handle.
 *
 * <p>Field names are matched as bytes and the {@code reason} is mapped onto shared constants, so
 * no key or reason {@code String} is created. With a per-flag {@link StringCache}, the variant
 * and string values are reused as well, and a decode allocates only the result object.
 */
final class MinimalResultDecoder {

    private static final byte[] VALUE = ascii("value");
    private static final byte[] VARIANT = ascii("variant");
    private static final byte[] REASON = ascii("reason");
    private static final String[] REASONS = {
        "STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "SPLIT", "CACHED", "UNKNOWN", "ERROR",
        "FALLBACK", "FLAG_NOT_FOUND"};
    private static final byte[][] REASON_BYTES = new byte[REASONS.length][];

    static {
        for (int i = 0; i < REASONS.length; i++) {
            REASON_BYTES[i] = ascii(REASONS[i]);
        }
    }

    private MinimalResultDecoder() {
    }

    private static byte[] ascii(String s) {
        return s.getBytes(StandardCharsets.US_ASCII);
    }

    /**
     * A small, append-only, thread-safe cache of the strings a flag's results repeat (variant
     * names, string values), keyed by their UTF-8 bytes. Bounded: past {@link #MAX} entries new
     * strings are decoded but no longer cached.
     */
    static final class StringCache {
        static final int MAX = 16;

        private static final class Entries {
            final byte[][] bytes;
            final String[] strings;

            Entries(byte[][] bytes, String[] strings) {
                this.bytes = bytes;
                this.strings = strings;
            }
        }

        private volatile Entries entries = new Entries(new byte[0][], new String[0]);

        String get(byte[] buf, int off, int len) {
            Entries e = entries;
            for (int i = 0; i < e.bytes.length; i++) {
                byte[] c = e.bytes[i];
                if (c.length == len && Arrays.equals(c, 0, len, buf, off, off + len)) {
                    return e.strings[i];
                }
            }
            String s = new String(buf, off, len, StandardCharsets.UTF_8);
            if (e.bytes.length < MAX) {
                synchronized (this) {
                    Entries cur = entries;
                    if (cur.bytes.length < MAX) {
                        byte[][] nb = Arrays.copyOf(cur.bytes, cur.bytes.length + 1);
                        String[] ns = Arrays.copyOf(cur.strings, cur.strings.length + 1);
                        nb[nb.length - 1] = Arrays.copyOfRange(buf, off, off + len);
                        ns[ns.length - 1] = s;
                        entries = new Entries(nb, ns);
                    }
                }
            }
            return s;
        }
    }

    /**
     * Attempts to decode the result. Returns {@code null} if the caller should fall back to Jackson.
     *
     * @param type the expected value type (only Boolean and String are fast-pathed)
     * @param buf  the buffer holding the result JSON (UTF-8)
     * @param len  the number of valid bytes in {@code buf}
     */
    static <T> EvaluationResult<T> decode(Class<T> type, byte[] buf, int len) {
        return decode(type, buf, len, null);
    }

    /**
     * Like {@link #decode(Class, byte[], int)}, reusing the variant and string-value
     * {@code String}s from {@code cache} (may be null).
     */
    @SuppressWarnings("unchecked")
    static <T> EvaluationResult<T> decode(Class<T> type, byte[] buf, int len, StringCache cache) {
        if (type != Boolean.class && type != String.class) {
            return null;
        }
        try {
            Scanner s = new Scanner(buf, len);
            s.ws();
            if (!s.eat('{')) {
                return null;
            }

            Object value = null;
            boolean haveValue = false;
            String variant = null;
            String reason = null;
            boolean first = true;

            s.ws();
            while (s.peek() != '}') {
                if (!first) {
                    if (!s.eat(',')) {
                        return null;
                    }
                    s.ws();
                }
                first = false;

                if (!s.span()) {
                    return null;
                }
                int keyStart = s.spanStart;
                int keyLen = s.spanLen;
                s.ws();
                if (!s.eat(':')) {
                    return null;
                }
                s.ws();

                if (s.spanEquals(keyStart, keyLen, VALUE)) {
                    if (type == Boolean.class) {
                        Boolean b = s.bool();
                        if (b == null) {
                            return null;
                        }
                        value = b;
                    } else { // String
                        if (s.peek() != '"') {
                            return null;
                        }
                        if (!s.span()) {
                            return null;
                        }
                        value = s.spanString(cache);
                    }
                    haveValue = true;
                } else if (s.spanEquals(keyStart, keyLen, VARIANT)) {
                    if (!s.span()) {
                        return null;
                    }
                    variant = s.spanString(cache);
                } else if (s.spanEquals(keyStart, keyLen, REASON)) {
                    if (!s.span()) {
                        return null;
                    }
                    reason = s.spanReason();
                } else {
                    // errorCode / errorMessage / flagMetadata / unknown -> Jackson fallback
                    return null;
                }
                s.ws();
            }
            s.next(); // consume '}'
            s.ws();
            if (!s.atEnd()) {
                return null;
            }

            EvaluationResult<T> result = new EvaluationResult<>();
            if (haveValue) {
                result.setValue((T) value);
            }
            if (variant != null) {
                result.setVariant(variant);
            }
            if (reason != null) {
                result.setReason(reason);
            }
            return result;
        } catch (RuntimeException e) {
            // Any unexpected input shape -> fall back to Jackson.
            return null;
        }
    }

    /** Tiny forward-only byte scanner over a UTF-8 JSON buffer. */
    private static final class Scanner {
        private final byte[] buf;
        private final int len;
        private int pos;

        Scanner(byte[] buf, int len) {
            this.buf = buf;
            this.len = len;
        }

        boolean atEnd() {
            return pos >= len;
        }

        int peek() {
            return pos < len ? (buf[pos] & 0xFF) : -1;
        }

        void next() {
            pos++;
        }

        boolean eat(char c) {
            if (pos < len && buf[pos] == (byte) c) {
                pos++;
                return true;
            }
            return false;
        }

        void ws() {
            while (pos < len) {
                byte b = buf[pos];
                if (b == ' ' || b == '\t' || b == '\n' || b == '\r') {
                    pos++;
                } else {
                    break;
                }
            }
        }

        int spanStart;
        int spanLen;

        /**
         * Scans a JSON string with no escape sequences and records its content span; returns
         * false on escapes or malformed input.
         */
        boolean span() {
            if (pos >= len || buf[pos] != '"') {
                return false;
            }
            int start = ++pos;
            while (pos < len) {
                byte b = buf[pos];
                if (b == '"') {
                    spanStart = start;
                    spanLen = pos - start;
                    pos++;
                    return true;
                }
                if (b == '\\') {
                    return false; // escapes -> fall back to Jackson
                }
                pos++;
            }
            return false; // unterminated
        }

        boolean spanEquals(int start, int length, byte[] literal) {
            return length == literal.length && Arrays.equals(buf, start, start + length, literal, 0, length);
        }

        String spanString(StringCache cache) {
            return cache != null
                    ? cache.get(buf, spanStart, spanLen)
                    : new String(buf, spanStart, spanLen, StandardCharsets.UTF_8);
        }

        /** The reason as a shared constant when it is a known one. */
        String spanReason() {
            for (int i = 0; i < REASON_BYTES.length; i++) {
                if (spanEquals(spanStart, spanLen, REASON_BYTES[i])) {
                    return REASONS[i];
                }
            }
            return new String(buf, spanStart, spanLen, StandardCharsets.UTF_8);
        }

        /** Reads a JSON boolean literal; returns null if the next token is not true/false. */
        Boolean bool() {
            if (matches("true")) {
                pos += 4;
                return Boolean.TRUE;
            }
            if (matches("false")) {
                pos += 5;
                return Boolean.FALSE;
            }
            return null;
        }

        private boolean matches(String literal) {
            int n = literal.length();
            if (pos + n > len) {
                return false;
            }
            for (int i = 0; i < n; i++) {
                if (buf[pos + i] != (byte) literal.charAt(i)) {
                    return false;
                }
            }
            return true;
        }
    }
}

package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.LayeredEvaluationContext;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.Structure;
import dev.openfeature.sdk.Value;

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Comparator;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.stream.IntStream;

/**
 * Writes the (filtered) evaluation context as UTF-8 JSON straight into a reusable byte buffer,
 * ready for one bulk copy into WASM memory: without Jackson, without an intermediate
 * {@code String} and without a second UTF-8 encoding pass. The per-flag key names are encoded
 * once, in {@link Plan}.
 *
 * <p>No {@code $flagd} and no default {@code targetingKey} are written: the WASM module adds
 * {@code $flagd.flagKey} and {@code $flagd.timestamp} (passed as an export argument), replacing
 * a caller's {@code $flagd}; an absent {@code targetingKey} stays absent.
 *
 * <p>Not thread-safe: a buffer belongs to one WASM instance, which one thread holds at a time.
 */
final class ContextWriter {

    private static final byte[] TARGETING_KEY_FIELD = "\"targetingKey\":".getBytes(StandardCharsets.UTF_8);
    private static final byte[] NULL = {'n', 'u', 'l', 'l'};
    private static final byte[] TRUE = {'t', 'r', 'u', 'e'};
    private static final byte[] FALSE = {'f', 'a', 'l', 's', 'e'};
    private static final byte[] HEX = "0123456789ABCDEF".getBytes(StandardCharsets.US_ASCII);

    /**
     * The fewest plan keys for which the context is ever walked instead of the plan (#343): under
     * it, the plan walk costs well under a microsecond.
     */
    static final int MIN_WALK_PLAN = 32;

    /**
     * Walk the context when it has at most 1/CONTEXT_WALK_FACTOR of the plan's keys (#343). Each
     * context key costs a binary search with {@code String.compareTo}, and the walk an
     * {@code int[]} and a sort, against one map lookup a plan key: ContextWalkBenchmark puts the
     * break-even at about 64/4, 256/64 and 4096/512, and 16 stays under it for every plan size.
     */
    static final int CONTEXT_WALK_FACTOR = 16;

    /**
     * The fewest plan keys for which a {@link LayeredEvaluationContext} (what the SDK's client
     * hands a provider) is walked. It has no cheap size: its {@code keySet()} copies every layer's
     * keys into a new set, paid whether or not the walk is then taken. Only from this plan size
     * does the plan walk cost enough for that to be a good bet; a context too large for the walk
     * pays the merge on top of the plan walk (see ContextWalkBenchmark's layered cases).
     */
    static final int MIN_WALK_PLAN_LAYERED = 1024;

    /** The precomputed, immutable part of a flag's context document. */
    static final class Plan {
        final String[] keys;        // the flag's required context keys
        final byte[][] fieldNames;  // "key": for each of keys, UTF-8
        /**
         * The positions of keys sorted by key, for plans of at least {@link #MIN_WALK_PLAN} keys:
         * a context much smaller than the plan is walked instead of the plan, binary-searching
         * keys through it (#343). Four bytes a key; null for smaller plans.
         */
        final int[] byKey;
        final int targetingKeyIndex;  // the position of "targetingKey" in keys, or -1

        Plan(Set<String> requiredKeys) {
            List<String> ks = new ArrayList<>(requiredKeys.size());
            for (String k : requiredKeys) {
                // The core never lists $flagd itself; keys that merely start with "$flagd"
                // (e.g. "$flagdUser") are user keys and are sent.
                if (!"$flagd".equals(k)) {
                    ks.add(k);
                }
            }
            this.keys = ks.toArray(new String[0]);
            this.fieldNames = new byte[keys.length][];
            int tk = -1;
            for (int i = 0; i < keys.length; i++) {
                ContextWriter w = new ContextWriter(keys[i].length() + 8);
                w.string(keys[i]);
                w.put((byte) ':');
                fieldNames[i] = w.toByteArray();
                if ("targetingKey".equals(keys[i])) {
                    tk = i;
                }
            }
            this.targetingKeyIndex = tk;
            this.byKey = keys.length >= MIN_WALK_PLAN
                    ? IntStream.range(0, keys.length).boxed()
                            .sorted(Comparator.comparing(i -> keys[i]))
                            .mapToInt(Integer::intValue).toArray()
                    : null;
        }

        /** Whether a context of {@code n} keys is cheaper to walk than the plan. */
        boolean walkContext(int n) {
            return byKey != null && (long) n * CONTEXT_WALK_FACTOR <= keys.length;
        }

        /** The position of {@code key} in keys, or -1. */
        int indexOf(String key) {
            int lo = 0;
            int hi = byKey.length - 1;
            while (lo <= hi) {
                int mid = (lo + hi) >>> 1;
                int c = keys[byKey[mid]].compareTo(key);
                if (c < 0) {
                    lo = mid + 1;
                } else if (c > 0) {
                    hi = mid - 1;
                } else {
                    return byKey[mid];
                }
            }
            return -1;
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
     * Replaces the buffer content with the flag's required keys of the context. A missing value
     * is left out.
     *
     * @return the document length in bytes (0 when no required key is set: no context)
     */
    int write(Plan plan, EvaluationContext ctx) {
        Set<String> present = contextWalkKeys(plan, ctx);
        return present != null ? writeContextWalk(plan, ctx, present) : writePlanWalk(plan, ctx);
    }

    /**
     * The context's keys when walking them is cheaper than the plan walk (#343), else null. Only
     * for contexts whose keys are cheap to get: the SDK's {@code ImmutableContext} and
     * {@code MutableContext} (a view of their attributes), and a {@code LayeredEvaluationContext}
     * for plans of at least {@link #MIN_WALK_PLAN_LAYERED} keys (it merges its layers' keys once).
     * Any other context is walked through the plan, as {@code keySet()} may copy.
     */
    static Set<String> contextWalkKeys(Plan plan, EvaluationContext ctx) {
        if (plan.byKey == null) {
            return null;
        }
        Set<String> present;
        if (ctx instanceof ImmutableContext || ctx instanceof MutableContext) {
            present = ctx.asUnmodifiableMap().keySet();
        } else if (ctx instanceof LayeredEvaluationContext && plan.keys.length >= MIN_WALK_PLAN_LAYERED) {
            present = ctx.keySet();
        } else {
            return null;
        }
        return plan.walkContext(present.size()) ? present : null;
    }

    /** The filtered context, looking up each plan key in the context. */
    int writePlanWalk(Plan plan, EvaluationContext ctx) {
        len = 0;
        put((byte) '{');
        Map<String, Value> attributes = attributes(ctx);
        for (int i = 0; i < plan.keys.length; i++) {
            field(plan, i, ctx, attributes);
        }
        return close();
    }

    /**
     * The attributes of the SDK's {@code ImmutableContext} and {@code MutableContext} as a view,
     * else null (#386). {@code ImmutableContext.getValue} clones the value (deep for structures)
     * on every lookup; the view hands out the stored one, which is only read here. A
     * {@code LayeredEvaluationContext} cannot be read past {@code getValue}: its layers are
     * private.
     */
    private static Map<String, Value> attributes(EvaluationContext ctx) {
        return ctx instanceof ImmutableContext || ctx instanceof MutableContext ? ctx.asUnmodifiableMap() : null;
    }

    /**
     * The same document as {@link #writePlanWalk}, walking the context's keys {@code present}
     * (#343): a rule may read thousands of keys of a context that has two. The plan positions of
     * the context's keys (and of targetingKey, which the context may hold outside its
     * attributes), sorted, give the plan walk's order. The plan needs {@code byKey}.
     */
    int writeContextWalk(Plan plan, EvaluationContext ctx, Set<String> present) {
        len = 0;
        put((byte) '{');
        int[] found = new int[present.size() + 1];
        int n = 0;
        for (String key : present) {
            int i = plan.indexOf(key);
            if (i >= 0) {
                found[n++] = i;
            }
        }
        int tk = plan.targetingKeyIndex;
        if (tk >= 0 && !present.contains("targetingKey")) {
            found[n++] = tk;
        }
        Arrays.sort(found, 0, n);
        Map<String, Value> attributes = attributes(ctx);
        for (int j = 0; j < n; j++) {
            field(plan, found[j], ctx, attributes);
        }
        return close();
    }

    /**
     * Writes the plan's i-th key with its value and a comma, if the context has a value; looked
     * up in {@code attributes} when given (see {@link #attributes}), else with {@code getValue}.
     */
    private void field(Plan plan, int i, EvaluationContext ctx, Map<String, Value> attributes) {
        String key = plan.keys[i];
        Value value = attributes != null ? attributes.get(key) : ctx.getValue(key);
        if (value != null) {
            put(plan.fieldNames[i]);
            value(value);
            put((byte) ',');
        } else if ("targetingKey".equals(key) && ctx.getTargetingKey() != null) {
            put(plan.fieldNames[i]);
            targetingKey(ctx);
            put((byte) ',');
        }
    }

    /**
     * Replaces the buffer content with the whole context, without a caller's {@code $flagd} (the
     * module replaces it anyway). For flags whose required context keys are unknown.
     *
     * @return the document length in bytes (0 for an empty context)
     */
    int writeFull(EvaluationContext ctx) {
        len = 0;
        put((byte) '{');
        for (String key : ctx.keySet()) {
            if ("$flagd".equals(key)) {
                continue;
            }
            // As the filtered path: the attribute as it is, else the context's targeting key,
            // else nothing (the module adds no default targetingKey, #280).
            Value value = ctx.getValue(key);
            if (value == null && "targetingKey".equals(key)) {
                if (ctx.getTargetingKey() == null) {
                    continue;
                }
                put(TARGETING_KEY_FIELD);
                targetingKey(ctx);
                put((byte) ',');
                continue;
            }
            string(key);
            put((byte) ':');
            value(value);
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

    /** Writes the context's targeting key; callers check that it is set. */
    private void targetingKey(EvaluationContext ctx) {
        string(ctx.getTargetingKey());
    }

    // Mirrors Jackson's defaults exactly: WasmBoundaryTest and EvaluationContextSerializerTest assert
    // equality with the reference EvaluationContextSerializer in src/test.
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

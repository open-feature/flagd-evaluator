package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.SerializationFeature;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.MutableContext;
import java.lang.ref.WeakReference;
import java.util.ArrayList;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.Set;
import java.util.TreeMap;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;

/**
 * Incremental compile-cache updates (#329, the Java port of #274/#328): {@code updateState} prepares
 * only the flags that changed, and the instances keep the compiled flags that did not. Mirrors Go's
 * {@code incremental_test.go}.
 */
class IncrementalUpdateTest {

    /** A flag set for these tests: flag i exists unless removed, and its definition depends on ver[i]. */
    static final class Flags {
        final int[] ver;
        final Set<Integer> removed = new HashSet<>();
        String evaluator = "admin"; // the $evaluators rule's value
        String set = "s1"; // flag-set metadata

        Flags(int n) {
            ver = new int[n];
        }

        String config() {
            StringBuilder b = new StringBuilder();
            b.append("{\"$evaluators\":{\"isAdmin\":{\"==\":[{\"var\":\"role\"},\"").append(evaluator)
                    .append("\"]}},\"flags\":{");
            boolean first = true;
            for (int i = 0; i < ver.length; i++) {
                if (removed.contains(i)) {
                    continue;
                }
                if (!first) {
                    b.append(',');
                }
                first = false;
                int v = ver[i];
                switch (i % 6) {
                    case 0:
                        b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":%d,\"off\":0}}", i, v + 1));
                        break;
                    case 1:
                        b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"in\":[{\"var\":\"email\"},[\"a%d@x.io\",\"b@x.io\"]]},\"on\",\"off\"]},\"metadata\":{\"v\":%d}}", i, v, v));
                        break;
                    case 2:
                        b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"red\",\"variants\":{\"red\":\"#f00\",\"green\":\"#0f0\"},\"targeting\":{\"fractional\":[{\"cat\":[{\"var\":\"$flagd.flagKey\"},{\"var\":\"targetingKey\"}]},[\"red\",%d],[\"green\",50]]}}", i, 10 + v));
                        break;
                    case 3:
                        b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"no\",\"variants\":{\"yes\":\"Y\",\"no\":\"N\"},\"targeting\":{\"if\":[{\"$ref\":\"isAdmin\"},\"yes\",{\"sem_ver\":[{\"var\":\"version\"},\">=\",\"1.%d.0\"]},\"yes\",null]}}", i, v));
                        break;
                    case 4:
                        b.append(String.format("\"flag-%d\":{\"state\":\"DISABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":%d,\"off\":0}}", i, v + 1));
                        break;
                    default:
                        b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"a\",\"variants\":{\"a\":\"A\",\"b\":\"B\"},\"targeting\":{\"if\":[{\"==\":[%d,%d]},\"b\",\"a\"]}}", i, v % 2, 0));
                        break;
                }
            }
            b.append("},\"metadata\":{\"flagSetId\":\"").append(set).append("\"}}");
            return b.toString();
        }

        List<String> keys() {
            List<String> keys = new ArrayList<>();
            keys.add("missing");
            for (int i = 0; i < ver.length; i++) {
                keys.add("flag-" + i);
            }
            return keys;
        }

        /** Changes the flag set the way a sync does: some definitions, a removed or restored flag, now and then the $evaluators or the metadata. */
        void mutate(Random r) {
            for (int n = r.nextInt(4); n >= 0; n--) {
                ver[r.nextInt(ver.length)]++;
            }
            if (r.nextInt(3) == 0) {
                int i = r.nextInt(ver.length);
                if (!removed.remove(i)) {
                    removed.add(i);
                }
            }
            switch (r.nextInt(8)) {
                case 0:
                    evaluator += "x";
                    break;
                case 1:
                    set += "x";
                    break;
                default:
                    break;
            }
        }
    }

    static final EvaluationContext[] CONTEXTS = {
        new ImmutableContext(),
        new MutableContext("u-1").add("role", "admin").add("email", "a3@x.io").add("version", "1.4.0"),
        new MutableContext("u-2").add("email", "b@x.io").add("version", "1.0.1"),
    };

    private static final ObjectMapper CANONICAL = new ObjectMapper()
            .configure(SerializationFeature.ORDER_MAP_ENTRIES_BY_KEYS, true);

    private static FlagEvaluator evaluator(boolean compileCache, int pool) {
        return FlagEvaluator.builder().poolMin(pool).poolMax(pool).compileCache(compileCache).build();
    }

    /** JSON of a result with object keys sorted, for deep comparison. */
    private static String canonical(EvaluationResult<?> r) throws Exception {
        Map<String, Object> m = new TreeMap<>();
        m.put("value", r.getValue());
        m.put("variant", r.getVariant());
        m.put("reason", r.getReason());
        m.put("errorCode", r.getErrorCode());
        m.put("errorMessage", r.getErrorMessage());
        m.put("flagMetadata", r.getFlagMetadata() == null ? null : r.getFlagMetadata().asUnmodifiableMap());
        return CANONICAL.writeValueAsString(m);
    }

    private static String canonical(Map<String, EvaluationResult<Object>> all) throws Exception {
        Map<String, String> m = new TreeMap<>();
        for (Map.Entry<String, EvaluationResult<Object>> e : all.entrySet()) {
            m.put(e.getKey(), canonical(e.getValue()));
        }
        return CANONICAL.writeValueAsString(m);
    }

    private static void update(FlagEvaluator e, String config) {
        UpdateStateResult r = e.updateState(config);
        assertThat(r.isSuccess()).as(r.getError()).isTrue();
    }

    /**
     * An evaluator updated incrementally answers every flag as a fresh one loaded with the same
     * configuration, and reports the changed flags stateful mode reports.
     */
    @Test
    void incrementalUpdatesMatchAFreshEvaluator() throws Exception {
        try (FlagEvaluator e = evaluator(true, 2); FlagEvaluator stateful = evaluator(false, 1)) {
            Random r = new Random(274);
            Flags f = new Flags(40);
            for (int step = 0; step < 14; step++) {
                if (step > 0) {
                    f.mutate(r);
                }
                String cfg = f.config();
                UpdateStateResult got = e.updateState(cfg);
                UpdateStateResult want = stateful.updateState(cfg);
                assertThat(got.isSuccess()).as(got.getError()).isTrue();
                assertThat(want.isSuccess()).as(want.getError()).isTrue();
                assertThat(got.getChangedFlags()).as("step %d", step).isEqualTo(want.getChangedFlags());
                try (FlagEvaluator fresh = evaluator(true, 1)) {
                    update(fresh, cfg);
                    for (EvaluationContext ctx : CONTEXTS) {
                        for (String k : f.keys()) {
                            assertThat(canonical(e.evaluateFlag(Object.class, k, ctx)))
                                    .as("step %d, flag %s", step, k)
                                    .isEqualTo(canonical(fresh.evaluateFlag(Object.class, k, ctx)));
                        }
                        assertThat(canonical(e.evaluateAll(ctx))).as("step %d: evaluateAll", step)
                                .isEqualTo(canonical(fresh.evaluateAll(ctx)));
                    }
                    assertThat(e.getFlagSetMetadata()).as("step %d", step).isEqualTo(fresh.getFlagSetMetadata());
                }
            }
        }
    }

    /**
     * After an update that changes one flag, the instance keeps the compiled flags that did not
     * change: only that one compiles again. A removed flag is forgotten.
     */
    @Test
    void anUpdateKeepsTheUnchangedCompiledFlags() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1)) {
            Flags f = new Flags(60);
            update(e, f.config());
            List<String> keys = f.keys();
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            int cached = e.compileCacheCount();
            assertThat(cached).isEqualTo(e.cachedFlagCount()).isPositive();

            f.ver[1]++; // a targeting flag
            UpdateStateResult res = e.updateState(f.config());
            assertThat(res.getChangedFlags()).containsExactly("flag-1");
            // The old flag-1 is forgotten on the instance's next use; the rest stays compiled.
            e.evaluateOnEveryInstance(List.of("flag-2"), CONTEXTS[1]); // an unchanged targeting flag
            assertThat(e.compileCacheCount()).isEqualTo(cached - 1);
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached);

            // A removed flag is forgotten.
            f.removed.add(1);
            update(e, f.config());
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached - 1);
        }
    }

    /** An update that changes nothing keeps the snapshot and the generation. */
    @Test
    void anUpdateThatChangesNothingKeepsTheGeneration() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1)) {
            Flags f = new Flags(50);
            update(e, f.config());
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            int cached = e.compileCacheCount();
            Object snap = e.currentSnapshot();
            long gen = e.generationId();
            long epoch = e.forgetEpoch();

            UpdateStateResult res = e.updateState(f.config());
            assertThat(res.isSuccess()).isTrue();
            assertThat(res.getChangedFlags()).isNotNull().isEmpty();
            assertThat(e.currentSnapshot()).isSameAs(snap);
            assertThat(e.generationId()).isEqualTo(gen);
            assertThat(e.forgetEpoch()).isEqualTo(epoch);
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached);

            // Any change does replace it.
            f.ver[1]++;
            assertThat(e.updateState(f.config()).getChangedFlags()).hasSize(1);
            assertThat(e.currentSnapshot()).isNotSameAs(snap);
            assertThat(e.generationId()).isEqualTo(gen + 1);
        }
    }

    /**
     * An update that changes 30% of the compiled flags logs each of their hashes once for the
     * instances to forget, and does not reset the log; one that changes most of them does.
     */
    @Test
    void anUpdateLogsEachChangedHashOnce() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1)) {
            Flags f = new Flags(300);
            update(e, f.config());
            Set<String> compiled = e.cachedFlagKeys();
            int changed = 0;
            for (int i = 0; i < f.ver.length; i++) {
                if (compiled.contains("flag-" + i) && changed * 10 < 3 * compiled.size()) {
                    f.ver[i]++;
                    changed++;
                }
            }
            long epoch = e.forgetEpoch();
            UpdateStateResult res = e.updateState(f.config());
            assertThat(res.getChangedFlags()).hasSize(changed);
            assertThat(e.forgetEpoch() - epoch).as("hashes logged").isEqualTo(changed);

            // Most of them: the log resets (epoch + 1 past the hashes logged), every instance clears.
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            for (int i = 0; i < f.ver.length; i++) {
                f.ver[i]++;
            }
            epoch = e.forgetEpoch();
            update(e, f.config());
            assertThat(e.forgetEpoch() - epoch).as("a reset").isEqualTo(1);
            assertThat(e.evaluateFlag(Boolean.class, "flag-1", CONTEXTS[1]).getErrorCode()).isNull();
            assertThat(e.compileCacheCount()).isEqualTo(1);
        }
    }

    /**
     * Evaluations during incremental updates see one generation or the other (never an error),
     * and leave no compiled flag of an old generation behind.
     */
    @Test
    void evaluationsDuringUpdates() throws Exception {
        int pool = 4;
        try (FlagEvaluator e = evaluator(true, pool)) {
            Flags f = new Flags(60);
            update(e, f.config());
            List<String> keys = f.keys();
            AtomicBoolean stop = new AtomicBoolean();
            AtomicInteger failures = new AtomicInteger();
            AtomicInteger evaluations = new AtomicInteger();
            ExecutorService threads = Executors.newFixedThreadPool(8);
            List<Future<?>> running = new ArrayList<>();
            for (int g = 0; g < 8; g++) {
                int t = g;
                running.add(threads.submit(() -> {
                    for (int i = 0; !stop.get(); i++) {
                        EvaluationContext ctx = CONTEXTS[i % CONTEXTS.length];
                        if (t % 2 == 0) {
                            for (EvaluationResult<Object> res : e.evaluateAll(ctx).values()) {
                                if (res.getErrorCode() != null && !"FLAG_NOT_FOUND".equals(res.getErrorCode())) {
                                    failures.incrementAndGet();
                                }
                            }
                        } else {
                            EvaluationResult<Object> res = e.evaluateFlag(Object.class, keys.get(i % keys.size()), ctx);
                            if (res.getErrorCode() != null && !"FLAG_NOT_FOUND".equals(res.getErrorCode())) {
                                failures.incrementAndGet();
                            }
                        }
                        evaluations.incrementAndGet();
                    }
                    return null;
                }));
            }
            Random r = new Random(1);
            long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(2);
            int updates = 0;
            try {
                while (System.nanoTime() < deadline) {
                    f.mutate(r);
                    update(e, f.config());
                    updates++;
                }
            } finally {
                stop.set(true);
                for (Future<?> fut : running) {
                    fut.get(30, TimeUnit.SECONDS);
                }
                threads.shutdown();
            }
            assertThat(failures.get()).as("failed evaluations of %d during %d updates", evaluations.get(), updates)
                    .isZero();
            assertThat(updates).isGreaterThan(1);

            // Every instance compiles every current flag once more: what its cache then holds is
            // exactly the current flags.
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(e.getPoolSize() * e.cachedFlagCount());
            try (FlagEvaluator fresh = evaluator(true, 1)) {
                update(fresh, f.config());
                for (String k : keys) {
                    assertThat(canonical(e.evaluateFlag(Object.class, k, CONTEXTS[1])))
                            .isEqualTo(canonical(fresh.evaluateFlag(Object.class, k, CONTEXTS[1])));
                }
            }
        }
    }

    /**
     * The recycle reference follows the flag set through incremental updates: it grows with it (an
     * instance with every flag compiled is not recycled) and shrinks back, within a factor of what
     * a whole prepare of the same set gives (prepare memory is not linear in the flags).
     */
    @Test
    void theRecycleReferenceScalesWithTheMergedSet() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1)) {
            int step = 1000;
            int steps = 5;
            Flags f = new Flags(step * steps);
            for (int i = step; i < f.ver.length; i++) {
                f.removed.add(i);
            }
            String small = f.config();
            update(e, small);
            for (int s = 2; s <= steps; s++) {
                for (int i = (s - 1) * step; i < s * step; i++) {
                    f.removed.remove(i);
                }
                assertThat(e.updateState(f.config()).getChangedFlags()).hasSize(step);
            }
            assertWithin("grown", e.recyclePages(), wholePrepare(f.config()));
            // Every flag compiled on the instance: it stays within the reference, so it is kept.
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            assertThat(e.maxInstancePages())
                    .isLessThanOrEqualTo(2 * e.recyclePages() + FlagEvaluator.VALIDATION_ALLOWANCE_PAGES);
            update(e, small);
            assertWithin("shrunk", e.recyclePages(), wholePrepare(small));
        }
    }

    private static int wholePrepare(String config) {
        try (FlagEvaluator fresh = evaluator(true, 1)) {
            update(fresh, config);
            return fresh.recyclePages();
        }
    }

    private static void assertWithin(String what, int got, int want) {
        assertThat((double) got).as("%s: recycle reference %d pages, a whole prepare %d", what, got, want)
                .isBetween(0.6 * want, 1.5 * want);
    }

    /**
     * Instances outlive the generation they were spawned at, but do not keep its snapshot alive:
     * after updates, an old snapshot is collectable while those instances still serve.
     */
    @Test
    void instancesDoNotKeepAnOldSnapshotAlive() throws Exception {
        try (FlagEvaluator e = FlagEvaluator.builder().poolMin(1).poolMax(4).build()) {
            Flags f = new Flags(60);
            update(e, f.config());
            f.ver[1]++;
            update(e, f.config());
            WeakReference<Object> old = new WeakReference<>(e.currentSnapshot());
            // Grow the pool: these instances are spawned at the generation of that snapshot.
            List<?> held = e.checkOut(3);
            for (Object inst : held) {
                e.checkIn(inst);
            }
            held = null;
            int pool = e.getPoolSize();
            assertThat(pool).isGreaterThan(1);
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            for (int i = 0; i < 20; i++) {
                f.ver[(6 * i + 1) % f.ver.length]++;
                update(e, f.config());
            }
            assertThat(e.getPoolSize()).as("the instances still serve").isEqualTo(pool);
            for (int i = 0; i < 100 && old.get() != null; i++) {
                System.gc();
                Thread.sleep(10);
            }
            assertThat(old.get()).as("the snapshot of the instances' spawn generation").isNull();
        }
    }

    /** A config whose flag "deep" resolves too deep: it gets no reuse token (permissive only). */
    private static String withDeepFlag(String a) {
        String nest1 = "{\"!\":".repeat(100);
        String close = "}".repeat(100);
        String flag = "{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},"
                + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"k\"},\"%s\"]},\"on\",\"off\"]}}";
        return "{\"$evaluators\":{"
                + "\"e0\":" + nest1 + "{\"$ref\":\"e1\"}" + close + ","
                + "\"e1\":" + nest1 + "{\"$ref\":\"e2\"}" + close + ","
                + "\"e2\":" + nest1 + "{\"var\":\"x\"}" + close + "},"
                + "\"flags\":{\"deep\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\","
                + "\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"$ref\":\"e0\"},\"on\",\"off\"]}},"
                + "\"a\":" + String.format(flag, a) + ",\"b\":" + String.format(flag, "b") + "}}";
    }

    /**
     * A flag without a reuse token is prepared on every update, so an update of an unchanged
     * configuration is not a no-op; the flags with tokens stay incremental and compiled.
     */
    @Test
    void aFlagWithoutATokenIsPreparedOnEveryUpdate() throws Exception {
        try (FlagEvaluator e = FlagEvaluator.builder().poolMin(1).poolMax(1)
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE).build()) {
            update(e, withDeepFlag("1"));
            List<String> keys = List.of("a", "b", "deep");
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            int cached = e.compileCacheCount();
            long gen = e.generationId();

            UpdateStateResult res = e.updateState(withDeepFlag("1"));
            assertThat(res.isSuccess()).as(res.getError()).isTrue();
            assertThat(res.getChangedFlags()).isEmpty();
            assertThat(e.lastUpdateIncremental()).isTrue();
            assertThat(e.generationId()).as("the untokened flag was prepared again").isEqualTo(gen + 1);
            e.evaluateOnEveryInstance(keys, CONTEXTS[1]);
            assertThat(e.compileCacheCount()).as("same payloads: nothing forgotten").isEqualTo(cached);

            res = e.updateState(withDeepFlag("2"));
            assertThat(res.getChangedFlags()).containsExactly("a");
            assertThat(e.lastUpdateIncremental()).isTrue();
            assertThat(e.evaluateFlag(Boolean.class, "a", new MutableContext().add("k", "2")).getValue()).isTrue();
        }
    }

    /**
     * A change to {@code $evaluators} makes every token stale: the whole configuration is prepared
     * (not incremental), yet only the flags whose payload changed are reported and forgotten.
     */
    @Test
    void aChangedEvaluatorFallsBackToAWholePrepare() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1); FlagEvaluator stateful = evaluator(false, 1)) {
            Flags f = new Flags(30);
            update(e, f.config());
            update(stateful, f.config());
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            int cached = e.compileCacheCount();
            f.ver[1]++;
            update(e, f.config());
            update(stateful, f.config());
            assertThat(e.lastUpdateIncremental()).isTrue();

            f.evaluator += "x"; // only the $ref flags (i % 6 == 3) change
            long epoch = e.forgetEpoch();
            UpdateStateResult res = e.updateState(f.config());
            assertThat(e.lastUpdateIncremental()).as("a whole prepare").isFalse();
            assertThat(res.getChangedFlags()).isEqualTo(stateful.updateState(f.config()).getChangedFlags())
                    .containsExactly("flag-15", "flag-21", "flag-27", "flag-3", "flag-9");
            assertThat(e.forgetEpoch() - epoch).as("only the changed payloads are forgotten, no reset").isEqualTo(5);
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached);
            try (FlagEvaluator fresh = evaluator(true, 1)) {
                update(fresh, f.config());
                for (String k : f.keys()) {
                    assertThat(canonical(e.evaluateFlag(Object.class, k, CONTEXTS[1])))
                            .isEqualTo(canonical(fresh.evaluateFlag(Object.class, k, CONTEXTS[1])));
                }
            }
        }
    }

    /**
     * An evaluation that read the snapshot before an update and compiles after its instance
     * applied the update's forget log leaves the old payload compiled; the instance drops it on its
     * next use (noteCompiled).
     */
    @Test
    void anEvaluationRacingAnUpdateDropsWhatItCompiledFromTheOldSnapshot() throws Exception {
        try (FlagEvaluator e = evaluator(true, 1)) {
            Flags f = new Flags(30);
            update(e, f.config());
            e.evaluateOnEveryInstance(f.keys(), CONTEXTS[1]);
            int cached = e.compileCacheCount();

            // Between reading the snapshot and taking the instance: flag-1 changes.
            e.beforeTakeHook = () -> {
                f.ver[1]++;
                update(e, f.config());
            };
            e.evaluateFlag(Object.class, "flag-1", CONTEXTS[1]);
            // The instance forgot the old flag-1, then compiled it again from the old snapshot.
            assertThat(e.compileCacheCount()).isEqualTo(cached);
            // Its next use drops it.
            e.evaluateFlag(Object.class, "flag-2", CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached - 1);
            e.evaluateFlag(Object.class, "flag-1", CONTEXTS[1]);
            assertThat(e.compileCacheCount()).isEqualTo(cached);
        }
    }
}

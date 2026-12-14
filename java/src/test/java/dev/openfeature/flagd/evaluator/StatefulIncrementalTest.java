package dev.openfeature.flagd.evaluator;

import static dev.openfeature.flagd.evaluator.IncrementalUpdateTest.CONTEXTS;
import static dev.openfeature.flagd.evaluator.IncrementalUpdateTest.canonical;
import static org.assertj.core.api.Assertions.assertThat;

import dev.openfeature.flagd.evaluator.IncrementalUpdateTest.Flags;
import dev.openfeature.sdk.EvaluationContext;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import org.junit.jupiter.api.Test;

/**
 * Incremental stateful updates ({@code load_flags_since}, #330 / #331): an update loads only the
 * flags that changed, in an instance spawned from the current generation, and gives what a whole
 * load gives. Mirrors Go's {@code stateful_incremental_test.go}.
 */
class StatefulIncrementalTest {

    private static FlagEvaluator evaluator(int poolMin, int poolMax, boolean permissive) {
        return FlagEvaluator.builder()
                .poolMin(poolMin)
                .poolMax(poolMax)
                .compileCache(false)
                .validationMode(permissive ? FlagEvaluator.ValidationMode.PERMISSIVE
                        : FlagEvaluator.ValidationMode.STRICT)
                .build();
    }

    private static UpdateStateResult update(FlagEvaluator e, String config) {
        UpdateStateResult r = e.updateState(config);
        assertThat(r.isSuccess()).as(r.getError()).isTrue();
        return r;
    }

    /**
     * An evaluator updated incrementally reports the changed flags a whole load reports and answers
     * every flag as a fresh evaluator loaded with the same configuration; a rejected update keeps the
     * generation serving.
     */
    @ParameterizedTest
    @ValueSource(booleans = {false, true})
    void incrementalMatchesWhole(boolean permissive) throws Exception {
        try (FlagEvaluator e = evaluator(2, 2, permissive); FlagEvaluator whole = evaluator(2, 2, permissive)) {
            Random r = new Random(330);
            Flags f = new Flags(60);
            f.removed.add(59);
            for (int step = 0; step < 24; step++) {
                if (step > 0) {
                    f.mutate(r);
                }
                if (step == 10) {
                    // A rename: one flag removed and another added in the same sync.
                    f.removed.add(3);
                    f.removed.remove(59);
                }
                // An empty flag set, and back.
                String cfg = step == 16 ? "{\"flags\":{}}" : f.config();
                if (step % 7 == 6) {
                    // A rejected configuration (an unknown default variant).
                    String bad = "{\"flags\":{\"x\":{\"state\":\"ENABLED\",\"defaultVariant\":\"nope\",\"variants\":{\"a\":1}}}}";
                    long gen = e.generationId();
                    assertThat(e.updateState(bad).isSuccess()).as("step %d: a bad configuration loaded", step).isFalse();
                    assertThat(e.generationId()).as("step %d: a rejection changed the generation", step).isEqualTo(gen);
                }
                whole.wholeOnly();
                UpdateStateResult got = e.updateState(cfg);
                UpdateStateResult want = whole.updateState(cfg);
                assertThat(got.isSuccess()).as(got.getError()).isTrue();
                assertThat(want.isSuccess()).as(want.getError()).isTrue();
                assertThat(got.getChangedFlags()).as("step %d", step).isEqualTo(want.getChangedFlags());

                try (FlagEvaluator fresh = evaluator(1, 1, permissive)) {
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
            assertThat(e.incrementalLoads()).isGreaterThanOrEqualTo(10);
            assertThat(e.incrementalErrors()).as(e.lastIncrementalError()).isZero();
            assertThat(whole.incrementalLoads()).isZero();
        }
    }

    /**
     * A failure in the incremental attempt leaves the current generation serving while the update
     * goes on, and the update succeeds through the whole load; the next update is incremental
     * again.
     */
    @Test
    void incrementalFailureFallsBackToTheWholeLoad() {
        try (FlagEvaluator e = evaluator(2, 2, false)) {
            Flags f = new Flags(50);
            update(e, f.config());
            List<Object> served = new ArrayList<>();
            e.incrementalFault = () -> {
                served.add(e.evaluateFlag(Object.class, "flag-12", CONTEXTS[0]).getValue());
                throw new IllegalStateException("injected");
            };
            f.ver[12]++;
            assertThat(update(e, f.config()).getChangedFlags()).containsExactly("flag-12");
            assertThat(served).hasSize(1);
            assertThat(((Number) served.get(0)).intValue()).as("the current generation serves").isEqualTo(1);
            assertThat(e.incrementalErrors()).isEqualTo(1);
            assertThat(e.lastIncrementalError()).isEqualTo("injected");
            assertThat(e.incrementalLoads()).isZero();
            assertThat(((Number) e.evaluateFlag(Object.class, "flag-12", CONTEXTS[0]).getValue()).intValue())
                    .isEqualTo(2);

            e.incrementalFault = null;
            f.ver[18]++;
            assertThat(update(e, f.config()).getChangedFlags()).containsExactly("flag-18");
            assertThat(e.incrementalLoads()).isEqualTo(1);
            assertThat(e.incrementalErrors()).isEqualTo(1);
        }
    }

    /**
     * An incremental load whose memory would be larger than the last whole load's is dropped: the
     * update loads the whole configuration, so a generation never holds more than a whole load.
     */
    @Test
    void pageGuard() {
        try (FlagEvaluator e = evaluator(1, 1, false)) {
            Flags f = new Flags(50);
            update(e, f.config());
            int whole = e.wholePages();
            f.ver[7]++;
            assertThat(update(e, f.config()).getChangedFlags()).containsExactly("flag-7");
            assertThat(e.incrementalLoads()).isEqualTo(1);
            assertThat(e.generationPages()).isLessThanOrEqualTo(whole);

            // Pretend the last whole load was smaller than any image.
            e.wholePages(1);
            f.ver[8]++;
            assertThat(update(e, f.config()).getChangedFlags()).containsExactly("flag-8");
            assertThat(e.incrementalLoads()).as("the guard kept an incremental load").isEqualTo(1);
            assertThat(e.wholePages()).isEqualTo(e.generationPages());
            assertThat(e.incrementalErrors()).as(e.lastIncrementalError()).isZero();
        }
    }

    /**
     * A sync that removes most flags is loaded whole: WASM memory never shrinks, so an incremental
     * copy would keep the larger set's size. The generation then takes what a whole load of the
     * remaining flags takes.
     */
    @Test
    void shrinkingSet() throws Exception {
        try (FlagEvaluator e = evaluator(1, 1, false)) {
            Flags f = new Flags(3000);
            update(e, f.config());
            int big = e.generationPages();
            // A few removals stay incremental.
            for (int i = 0; i < 30; i++) {
                f.removed.add(i);
            }
            assertThat(update(e, f.config()).getChangedFlags()).hasSize(30);
            assertThat(e.incrementalLoads()).isEqualTo(1);
            // Then 90% go: below 3/4 of the whole load's count, loaded whole.
            for (int i = 300; i < 3000; i++) {
                f.removed.add(i);
            }
            update(e, f.config());
            assertThat(e.incrementalLoads()).isEqualTo(1);

            try (FlagEvaluator fresh = evaluator(1, 1, false)) {
                update(fresh, f.config());
                int got = e.generationPages();
                assertThat(got).isLessThan(big);
                assertThat(got).isLessThanOrEqualTo(fresh.generationPages());
                for (EvaluationContext ctx : CONTEXTS) {
                    assertThat(canonical(e.evaluateAll(ctx))).isEqualTo(canonical(fresh.evaluateAll(ctx)));
                }
            }
            assertThat(e.incrementalErrors()).as(e.lastIncrementalError()).isZero();
        }
    }

    /**
     * Evaluations running during incremental syncs ({@code evaluateFlag} on four threads,
     * {@code evaluateAll} on two) see one generation or the other: none is an error, and
     * {@code evaluateAll} always has every flag.
     */
    @Test
    void concurrent() throws Exception {
        try (FlagEvaluator e = evaluator(2, 4, false)) {
            // flag-0 (static) carries the version: each sync changes it and a few other flags.
            Flags f = new Flags(200);
            update(e, f.config());
            AtomicBoolean stop = new AtomicBoolean();
            AtomicInteger failures = new AtomicInteger();
            AtomicReference<String> first = new AtomicReference<>();
            AtomicLong evals = new AtomicLong();
            ExecutorService pool = Executors.newFixedThreadPool(6);
            List<Future<?>> workers = new ArrayList<>();
            for (int g = 0; g < 6; g++) {
                final int worker = g;
                workers.add(pool.submit(() -> {
                    EvaluationContext ctx = CONTEXTS[worker % CONTEXTS.length];
                    while (!stop.get()) {
                        if (worker >= 4) {
                            Map<String, EvaluationResult<Object>> all = e.evaluateAll(ctx);
                            if (all.size() != 200) {
                                fail(failures, first, "evaluateAll: " + all.size() + " flags");
                            }
                            for (Map.Entry<String, EvaluationResult<Object>> res : all.entrySet()) {
                                if ("ERROR".equals(res.getValue().getReason())) {
                                    fail(failures, first, "evaluateAll " + res.getKey() + ": "
                                            + res.getValue().getErrorMessage());
                                }
                            }
                            evals.addAndGet(all.size());
                            continue;
                        }
                        for (String k : new String[] {"flag-0", "flag-1", "flag-3", "flag-7", "flag-199"}) {
                            EvaluationResult<Object> res = e.evaluateFlag(Object.class, k, ctx);
                            if ("ERROR".equals(res.getReason())) {
                                fail(failures, first, k + ": " + res.getErrorMessage());
                            }
                            evals.incrementAndGet();
                        }
                    }
                }));
            }
            Random r = new Random(7);
            try {
                for (int step = 0; step < 40; step++) {
                    f.ver[0]++;
                    for (int n = 0; n < 3; n++) {
                        f.ver[1 + r.nextInt(199)]++;
                    }
                    update(e, f.config());
                }
            } finally {
                stop.set(true);
                for (Future<?> w : workers) {
                    w.get(30, TimeUnit.SECONDS);
                }
                pool.shutdown();
            }
            assertThat(failures.get()).as(first.get()).isZero();
            assertThat(e.incrementalLoads()).isGreaterThanOrEqualTo(35);
            assertThat(e.evaluateFlag(Object.class, "flag-0", CONTEXTS[0]).getValue()).isEqualTo(41);
            assertThat(evals.get()).isPositive();
        }
    }

    private static void fail(AtomicInteger failures, AtomicReference<String> first, String message) {
        if (failures.incrementAndGet() == 1) {
            first.set(message);
        }
    }
}

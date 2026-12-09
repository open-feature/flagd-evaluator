package dev.openfeature.flagd.evaluator.unified;

import dev.openfeature.flagd.evaluator.CompileCacheBenchSupport;
import dev.openfeature.flagd.evaluator.EvaluationResult;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.sdk.EvaluationContext;

import java.util.Locale;

/**
 * Compile-cache miss latency: with 10,000 generated flags loaded (pool size 1), evaluates each of
 * the 5,000 targeting flags once (every call a miss: eval_cached_bin miss + eval_compile_bin of the payload
 * + evaluate), then again (every call a hit), SMALL context. Repeats several rounds (re-loading to
 * bump the generation, which clears the instance cache on next use) and reports the per-call means
 * of the best round. The early rounds warm up the JIT. Fresh JVM; one JSON object on stdout.
 */
public final class CompileCacheMiss {

    private static final int FLAG_COUNT = 10_000;
    private static final int ROUNDS = 15;

    private CompileCacheMiss() {
    }

    public static void main(String[] args) throws Exception {
        String config = UnifiedFixtures.generatedFlagsJson(FLAG_COUNT);
        EvaluationContext ctx = UnifiedFixtures.smallContext();
        String[] keys = new String[FLAG_COUNT / 2];
        for (int i = 0; i < keys.length; i++) {
            keys[i] = "flag-" + (2 * i + 1); // odd = targeted-access copies
        }
        UnifiedFixtures.evaluatorBackend();
        double bestMiss = Double.MAX_VALUE;
        double bestHit = Double.MAX_VALUE;
        try (FlagEvaluator ev = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1)
                .compileCache(true)
                .build()) {
            for (int r = 0; r < ROUNDS; r++) {
                ev.updateState(config);

                long t0 = System.nanoTime();
                for (String k : keys) {
                    check(ev.evaluateFlag(Boolean.class, k, ctx), k);
                }
                double miss = (System.nanoTime() - t0) / (double) keys.length;
                if (CompileCacheBenchSupport.compileCacheCount(ev) != keys.length) {
                    throw new AssertionError("expected every call to miss");
                }

                t0 = System.nanoTime();
                for (String k : keys) {
                    check(ev.evaluateFlag(Boolean.class, k, ctx), k);
                }
                double hit = (System.nanoTime() - t0) / (double) keys.length;

                bestMiss = Math.min(bestMiss, miss);
                bestHit = Math.min(bestHit, hit);
            }
        }
        System.out.printf(Locale.ROOT, "{\"flags\":%d,\"rounds\":%d,\"miss_ns\":%.1f,\"hit_ns\":%.1f}%n",
                keys.length, ROUNDS, bestMiss, bestHit);
    }

    private static void check(EvaluationResult<Boolean> r, String k) {
        if (r.isError() || !"granted".equals(r.getVariant())) {
            throw new AssertionError(k + ": " + r);
        }
    }
}

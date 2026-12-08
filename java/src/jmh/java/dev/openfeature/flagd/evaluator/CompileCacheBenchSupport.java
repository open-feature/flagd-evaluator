package dev.openfeature.flagd.evaluator;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.sdk.EvaluationContext;

/**
 * Benchmark-only access to the compile-cache diagnostics of {@link FlagEvaluator}, which are
 * package-private (test source set, not part of the published jar).
 */
public final class CompileCacheBenchSupport {

    private CompileCacheBenchSupport() {
    }

    /** Evaluates each flag once on every pool instance: the worst-case compile-cache fill. */
    public static void evaluateOnEveryInstance(Evaluator evaluator, Iterable<String> flagKeys,
            EvaluationContext context) throws EvaluatorException {
        ((FlagEvaluator) evaluator).evaluateOnEveryInstance(flagKeys, context);
    }

    /** Total number of flags compiled across all pool instances. */
    public static int compileCacheCount(Evaluator evaluator) throws EvaluatorException {
        return ((FlagEvaluator) evaluator).compileCacheCount();
    }
}

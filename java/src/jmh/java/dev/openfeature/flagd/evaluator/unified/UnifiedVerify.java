package dev.openfeature.flagd.evaluator.unified;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ProviderEvaluation;

import java.util.ArrayList;
import java.util.List;
import java.util.Objects;

/**
 * Pre-flight correctness check for the unified benchmark: evaluates every U-scenario on every
 * implementation, prints the results side by side, and exits non-zero if any implementation
 * deviates from the spec's expected value or disagrees with flagd-core on value, variant or reason.
 *
 * <pre>java -cp target/benchmarks.jar dev.openfeature.flagd.evaluator.unified.UnifiedVerify</pre>
 */
public final class UnifiedVerify {

    private UnifiedVerify() {
    }

    public static void main(String[] args) throws Exception {
        // flagd-core last: every other implementation is compared against it.
        String[] impls = {UnifiedFixtures.IMPL_EVALUATOR, UnifiedFixtures.IMPL_EVALUATOR_CACHE,
            UnifiedFixtures.IMPL_FLAGD_CORE};
        int ref = impls.length - 1;
        List<List<ProviderEvaluation<?>>> results = new ArrayList<>();
        for (String impl : impls) {
            Evaluator e = UnifiedFixtures.create(impl);
            try {
                e.setFlagsAndGetChangedKeys(UnifiedFixtures.flagsJson());
                EvaluationContext empty = UnifiedFixtures.emptyContext();
                EvaluationContext small = UnifiedFixtures.smallContext();
                EvaluationContext large = UnifiedFixtures.largeContext();
                EvaluationContext smallVer = UnifiedFixtures.smallWithVersionContext();
                List<ProviderEvaluation<?>> r = new ArrayList<>();
                r.add(e.resolveBooleanValue("simple-bool", false, empty));
                r.add(e.resolveBooleanValue("targeted-access", false, small));
                r.add(e.resolveBooleanValue("targeted-access", false, large));
                r.add(e.resolveStringValue("ab-test", "default", small));
                r.add(e.resolveBooleanValue("semver-gate", false, smallVer));
                results.add(r);
            } finally {
                UnifiedFixtures.close(e);
            }
        }

        String[] names = {"U1", "U2/U6", "U3/U7", "U4", "U5"};
        boolean agree = true;
        System.out.println("evaluator wasm backend: " + UnifiedFixtures.evaluatorBackend());
        System.out.println("flagd-core compileTargeting (provider AUTO mode): "
                + UnifiedFixtures.flagdCoreCompileTargeting());
        for (int i = 0; i < names.length; i++) {
            ProviderEvaluation<?> b = results.get(ref).get(i);
            for (int j = 0; j < ref; j++) {
                ProviderEvaluation<?> a = results.get(j).get(i);
                boolean same = Objects.equals(a.getValue(), b.getValue())
                        && Objects.equals(a.getVariant(), b.getVariant())
                        && Objects.equals(a.getReason(), b.getReason());
                agree &= same;
                System.out.printf("%-6s %-15s %s%s%n", j == 0 ? names[i] : "", impls[j], UnifiedFixtures.describe(a),
                        same ? "" : "   <-- MISMATCH vs " + impls[ref] + " (value/variant/reason)");
            }
            System.out.printf("%-6s %-15s %s%n", "", impls[ref], UnifiedFixtures.describe(b));
        }

        boolean ok = agree;
        for (int i = 0; i < impls.length; i++) {
            Evaluator e = UnifiedFixtures.create(impls[i]);
            try {
                e.setFlagsAndGetChangedKeys(UnifiedFixtures.flagsJson());
                UnifiedFixtures.assertExpected(impls[i], e);
            } catch (AssertionError err) {
                ok = false;
                System.out.println("EXPECTED-VALUE FAILURE: " + err.getMessage());
            } finally {
                UnifiedFixtures.close(e);
            }
        }
        if (!ok) {
            System.out.println("UNIFIED VERIFY: FAILED");
            System.exit(1);
        }
        System.out.println("UNIFIED VERIFY: OK");
    }
}

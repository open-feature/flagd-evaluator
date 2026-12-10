package dev.openfeature.flagd.evaluator.e2e;

import org.junit.platform.suite.api.AfterSuite;
import org.junit.platform.suite.api.BeforeSuite;
import org.junit.platform.suite.api.ExcludeTags;

/**
 * The {@link FlagdEvaluatorComplianceTest} scenarios in stateful mode
 * ({@code FlagEvaluator.builder().compileCache(false)}). The testkit creates evaluators through
 * the SPI-registered {@link FlagdEvaluatorComplianceTest}, which this suite switches to stateful
 * mode while it runs.
 */
@ExcludeTags({"fractional-v1", "fractional-v2"})
public class FlagdEvaluatorStatefulComplianceTest extends FlagdEvaluatorComplianceTest {

    @BeforeSuite
    static void statefulMode() {
        System.out.println("flagd-api-testkit compliance mode: stateful");
        stateful = true;
    }

    @AfterSuite
    static void defaultMode() {
        stateful = false;
    }
}

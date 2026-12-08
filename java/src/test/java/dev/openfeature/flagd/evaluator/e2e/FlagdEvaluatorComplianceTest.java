package dev.openfeature.flagd.evaluator.e2e;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.contrib.tools.flagd.api.testkit.AbstractEvaluatorTest;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.WasmRuntime;
import org.junit.platform.suite.api.ExcludeTags;

/**
 * Compliance test suite running the bundled {@code flagd-api-testkit} Gherkin
 * scenarios against the WASM-backed {@link FlagEvaluator}, which already implements
 * the flagd-api {@link Evaluator} interface directly — no adapter required.
 *
 * <p>All Cucumber runner configuration is provided by {@link AbstractEvaluatorTest}.
 * This class is discovered via Java SPI — see
 * {@code src/test/resources/META-INF/services/dev.openfeature.contrib.tools.flagd.api.testkit.EvaluatorFactory}.
 *
 * <p>Excluded tags:
 * <ul>
 *   <li>{@code fractional-v1}, {@code fractional-v2}: bucketing vectors of superseded
 *       algorithms (v1: float, v2: hash of the raw string bytes). The core hashes the
 *       deterministic CBOR encoding of the bucketing value (flagd#2011); the testkit's
 *       evaluator features carry no CBOR ({@code fractional-v3}) vectors yet. The core's
 *       own Gherkin suite excludes the same tags.</li>
 * </ul>
 */
@ExcludeTags({"fractional-v1", "fractional-v2"})
public class FlagdEvaluatorComplianceTest extends AbstractEvaluatorTest {

    static {
        // Record which WASM backend (Redline native or bytecode) the scenarios ran on.
        System.out.println("flagd-api-testkit compliance backend: " + WasmRuntime.backend());
    }

    @Override
    public Evaluator create(String flagsJson) throws Exception {
        // Load permissively, like the reference FlagdCore and flagd's in-process providers:
        // the testkit flag set deliberately contains schema-invalid targeting (operator-error
        // scenarios) whose failures must surface at evaluation time, not reject the whole set.
        FlagEvaluator evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
        evaluator.setFlags(flagsJson);
        return evaluator;
    }
}

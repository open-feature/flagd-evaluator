package dev.openfeature.flagd.evaluator.e2e;

import static io.cucumber.junit.platform.engine.Constants.FILTER_NAME_PROPERTY_NAME;

import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.contrib.tools.flagd.api.testkit.AbstractEvaluatorTest;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.WasmRuntime;
import org.junit.platform.suite.api.ConfigurationParameter;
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
 *   <li>{@code non-existent-evaluator-ref}: the core rejects the whole flag set when a
 *       {@code $ref} names a missing evaluator, instead of failing only that flag with
 *       {@code PARSE_ERROR} at evaluation time. Core issue; see {@link #UNLOADABLE_FLAGS}.</li>
 * </ul>
 *
 * <p>Scenarios excluded by name ({@link #EXCLUDED_CORE_GAPS}) fail on custom-operator behaviour of
 * the core, which deviates from the flagd custom-operations specification. They are not
 * fixable in this wrapper and are listed one by one so the rest of their tags still run.
 */
@ExcludeTags({"fractional-v1", "fractional-v2", "non-existent-evaluator-ref"})
@ConfigurationParameter(key = FILTER_NAME_PROPERTY_NAME, value = FlagdEvaluatorComplianceTest.EXCLUDED_CORE_GAPS)
public class FlagdEvaluatorComplianceTest extends AbstractEvaluatorTest {

    /**
     * Testkit flags the core cannot load at all. They are removed before loading so that one
     * flag does not fail every scenario; the scenarios using them are excluded above.
     */
    private static final String[] UNLOADABLE_FLAGS = {"ref-to-nonexistent-evaluator-flag"};

    /**
     * Excludes, by scenario name, the scenarios that fail on core custom-operator gaps:
     * <ul>
     *   <li>{@code Fractional as condition*}: the core rejects non-string bucket names
     *       ({@code [[false, 0], [true, 100]]}) with "Bucket name at index 0 must be a string".</li>
     *   <li>{@code fractional with all-zero bucket weights}: the core errors (PARSE_ERROR)
     *       instead of returning null, so the caller default is returned, not the default
     *       variant.</li>
     *   <li>{@code fractional negative bucket weight is clamped to zero}: the core errors
     *       instead of treating negative weights as 0 (fractional spec).</li>
     *   <li>{@code sem_ver returns null for invalid input}: the core returns {@code false}
     *       for an unparsable version instead of null (sem_ver spec).</li>
     *   <li>{@code sem_ver returns null for wrong argument count},
     *       {@code starts_with and ends_with return null for wrong argument count}: the core
     *       errors (PARSE_ERROR) instead of returning null.</li>
     *   <li>{@code starts_with and ends_with return null for non-string input}: the core
     *       returns {@code false} instead of null (string comparison spec).</li>
     * </ul>
     */
    static final String EXCLUDED_CORE_GAPS = "^(?!(?:"
            + "Fractional as condition"
            + "|Fractional as condition evaluates false path"
            + "|fractional with all-zero bucket weights falls back to default variant"
            + "|fractional negative bucket weight is clamped to zero"
            + "|sem_ver returns null for invalid input and falls back to default variant"
            + "|sem_ver returns null for wrong argument count"
            + "|starts_with and ends_with return null for non-string input"
            + "|starts_with and ends_with return null for wrong argument count"
            + ")$).*$";

    private static final ObjectMapper MAPPER = new ObjectMapper();

    static {
        // Record which WASM backend (Redline native or bytecode) the scenarios ran on.
        System.out.println("flagd-api-testkit compliance backend: " + WasmRuntime.backend());
    }

    @Override
    public Evaluator create(String flagsJson) throws Exception {
        ObjectNode config = (ObjectNode) MAPPER.readTree(flagsJson);
        ObjectNode flags = (ObjectNode) config.get("flags");
        for (String key : UNLOADABLE_FLAGS) {
            flags.remove(key);
        }

        // Load permissively, like the reference FlagdCore and flagd's in-process providers:
        // the testkit flag set deliberately contains schema-invalid targeting (operator-error
        // scenarios) whose failures must surface at evaluation time, not reject the whole set.
        FlagEvaluator evaluator = new FlagEvaluator(FlagEvaluator.ValidationMode.PERMISSIVE);
        evaluator.setFlags(MAPPER.writeValueAsString(config));
        return evaluator;
    }
}

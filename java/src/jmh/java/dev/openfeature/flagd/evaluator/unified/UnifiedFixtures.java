package dev.openfeature.flagd.evaluator.unified;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.contrib.tools.flagd.core.FlagdCore;
import dev.openfeature.flagd.evaluator.FlagEvaluator;
import dev.openfeature.flagd.evaluator.WasmRuntime;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.LayeredEvaluationContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import io.github.jamsesso.jsonlogic.compiler.JsonLogicCompiler;

import java.io.IOException;
import java.io.InputStream;
import java.io.UncheckedIOException;
import java.nio.charset.StandardCharsets;
import java.util.HashMap;
import java.util.Map;
import java.util.Objects;

/**
 * Shared fixtures for the unified cross-language comparison benchmark
 * ({@code benchmarks/shared/SPEC.md}).
 *
 * <p>Both implementations are driven exclusively through the common
 * {@code dev.openfeature.contrib.tools.flagd.api.Evaluator} interface (flagd-api), which is the
 * interface the flagd in-process provider calls ({@code setFlagsAndGetChangedKeys},
 * {@code resolveXxxValue}). That keeps the call path identical for both sides.
 *
 * <ul>
 *   <li>{@code evaluator}: this repo's WASM {@link FlagEvaluator} in stateful mode, PERMISSIVE validation (matching
 *       flagd-core's {@code throwIfInvalid=false}), pool min 2 / max available processors, at least 2 (set explicitly).
 *       Uses the pre-evaluated cache, context-key filtering and index-based evaluation internally.</li>
 *   <li>{@code evaluator-cache}: the same evaluator in compile-cache mode (the default): the host keeps
 *       the flag definitions, each pool instance compiles a targeting flag on first use.</li>
 *   <li>{@code flagd-core}: published {@link FlagdCore}, constructed exactly like the in-process
 *       provider does by default: {@code new FlagdCore(false, compile)} where {@code compile}
 *       follows the provider's AUTO mode (a JsonLogic compiler provider is discoverable).</li>
 * </ul>
 */
public final class UnifiedFixtures {

    /** The evaluator in stateful mode ({@code FlagEvaluator.builder().compileCache(false)}). */
    public static final String IMPL_EVALUATOR = "evaluator";
    /** The same evaluator in compile-cache mode, the default ({@code FlagEvaluator.builder().compileCache(true)}). */
    public static final String IMPL_EVALUATOR_CACHE = "evaluator-cache";
    public static final String IMPL_FLAGD_CORE = "flagd-core";

    /** Bucket the fractional rule assigns to "ab-test" + "user-123" (verified identical for both impls). */
    public static final String U4_EXPECTED = "control";

    private static final ObjectMapper MAPPER = new ObjectMapper();
    private static final String FLAGS_RESOURCE = "/unified-bench/flags.json";

    private UnifiedFixtures() {
    }

    // ------------------------------------------------------------------
    // Flag configuration
    // ------------------------------------------------------------------

    /** The shared fixture, byte-for-byte as in benchmarks/shared/flags.json (copied to the classpath by Maven). */
    public static String flagsJson() {
        try (InputStream in = UnifiedFixtures.class.getResourceAsStream(FLAGS_RESOURCE)) {
            if (in == null) {
                throw new IllegalStateException("Missing classpath resource " + FLAGS_RESOURCE
                        + " (copied from benchmarks/shared/flags.json at build time)");
            }
            return new String(in.readAllBytes(), StandardCharsets.UTF_8);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
    }

    /**
     * Generated config for L1/M1: {@code flag-<i>} for i in 0..n-1; even i = copy of simple-bool,
     * odd i = copy of targeted-access.
     */
    public static String generatedFlagsJson(int n) {
        try {
            JsonNode flags = MAPPER.readTree(flagsJson()).get("flags");
            JsonNode simple = Objects.requireNonNull(flags.get("simple-bool"));
            JsonNode targeted = Objects.requireNonNull(flags.get("targeted-access"));
            ObjectNode root = MAPPER.createObjectNode();
            ObjectNode out = root.putObject("flags");
            for (int i = 0; i < n; i++) {
                out.set("flag-" + i, (i % 2 == 0 ? simple : targeted).deepCopy());
            }
            return MAPPER.writeValueAsString(root);
        } catch (IOException e) {
            throw new UncheckedIOException(e);
        }
    }

    // ------------------------------------------------------------------
    // Implementations
    // ------------------------------------------------------------------

    /** Creates an implementation (no flags loaded). */
    public static Evaluator create(String impl) {
        switch (impl) {
            case IMPL_EVALUATOR:
                evaluatorBackend();
                return FlagEvaluator.builder()
                        .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                        .poolMin(2)
                        .poolMax(Math.max(2, Runtime.getRuntime().availableProcessors()))
                        .compileCache(false)
                        .build();
            case IMPL_EVALUATOR_CACHE:
                evaluatorBackend();
                return FlagEvaluator.builder()
                        .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                        .poolMin(2)
                        .poolMax(Math.max(2, Runtime.getRuntime().availableProcessors()))
                        .compileCache(true)
                        .build();
            case IMPL_FLAGD_CORE:
                return new FlagdCore(false, flagdCoreCompileTargeting());
            default:
                throw new IllegalArgumentException("Unknown impl: " + impl);
        }
    }

    /**
     * The evaluator's WASM backend (Redline native code or bytecode), logged to stderr.
     * With {@code -Dflagd.expectBackend=redline-native|bytecode} a different backend fails the run.
     */
    public static String evaluatorBackend() {
        String backend = WasmRuntime.backend();
        System.err.println("[evaluator] wasm backend: " + backend);
        String expected = System.getProperty("flagd.expectBackend");
        if (expected != null && !backend.startsWith(expected)) {
            throw new IllegalStateException("expected wasm backend " + expected + " but got " + backend);
        }
        return backend;
    }

    /** Mirrors the flagd provider's CompileTargetingMode.AUTO resolution (InProcessResolver). */
    public static boolean flagdCoreCompileTargeting() {
        return JsonLogicCompiler.selectProvider(JsonLogicCompiler.discoverProviders()).isPresent();
    }

    public static void close(Evaluator evaluator) {
        if (evaluator instanceof AutoCloseable) {
            try {
                ((AutoCloseable) evaluator).close();
            } catch (Exception e) {
                throw new RuntimeException(e);
            }
        }
    }

    // ------------------------------------------------------------------
    // Contexts (built once, outside timed code)
    // ------------------------------------------------------------------

    /** API-level attributes a provider would merge into every evaluation. */
    public static ImmutableContext apiContext() {
        Map<String, Value> api = new HashMap<>();
        api.put("environment", new Value("production"));
        api.put("service", new Value("checkout"));
        return new ImmutableContext(api);
    }

    private static EvaluationContext layered(EvaluationContext invocation) {
        return new LayeredEvaluationContext(apiContext(), ImmutableContext.EMPTY, invocation, ImmutableContext.EMPTY);
    }

    private static Map<String, Value> smallAttrs() {
        Map<String, Value> attrs = new HashMap<>();
        attrs.put("tier", new Value("premium"));
        attrs.put("role", new Value("admin"));
        attrs.put("region", new Value("us-east"));
        attrs.put("score", new Value(85));
        return attrs;
    }

    /** EMPTY: only API attrs, no targetingKey. */
    public static EvaluationContext emptyContext() {
        return layered(ImmutableContext.EMPTY);
    }

    /** SMALL: API attrs + targetingKey + 4 user attributes. */
    public static EvaluationContext smallContext() {
        return layered(new ImmutableContext("user-123", smallAttrs()));
    }

    /** SMALL + appVersion="2.4.1" (U5). */
    public static EvaluationContext smallWithVersionContext() {
        Map<String, Value> attrs = smallAttrs();
        attrs.put("appVersion", new Value("2.4.1"));
        return layered(new ImmutableContext("user-123", attrs));
    }

    /** LARGE: SMALL + attr_0..attr_99 (string / int / bool / float by i % 4). */
    public static EvaluationContext largeContext() {
        Map<String, Value> attrs = smallAttrs();
        for (int i = 0; i < 100; i++) {
            Value v;
            switch (i % 4) {
                case 0:
                    v = new Value("value-" + i);
                    break;
                case 1:
                    v = new Value(i * 7);
                    break;
                case 2:
                    v = new Value(i % 2 == 0);
                    break;
                default:
                    v = new Value(i * 1.5);
                    break;
            }
            attrs.put("attr_" + i, v);
        }
        return layered(new ImmutableContext("user-123", attrs));
    }

    // ------------------------------------------------------------------
    // Expected-value checks
    // ------------------------------------------------------------------

    /**
     * Evaluates every U-scenario once and fails loudly if the result differs from the spec's
     * expected value (or carries an error code).
     */
    public static void assertExpected(String impl, Evaluator e) {
        EvaluationContext empty = emptyContext();
        EvaluationContext small = smallContext();
        EvaluationContext large = largeContext();
        EvaluationContext smallVer = smallWithVersionContext();
        check(impl, "U1", e.resolveBooleanValue("simple-bool", false, empty), true);
        check(impl, "U2/U6", e.resolveBooleanValue("targeted-access", false, small), true);
        check(impl, "U3/U7", e.resolveBooleanValue("targeted-access", false, large), true);
        check(impl, "U4", e.resolveStringValue("ab-test", "default", small), U4_EXPECTED);
        check(impl, "U5", e.resolveBooleanValue("semver-gate", false, smallVer), true);
    }

    private static void check(String impl, String scenario, ProviderEvaluation<?> r, Object expected) {
        if (r.getErrorCode() != null || !expected.equals(r.getValue())) {
            throw new AssertionError(String.format(
                    "[%s] %s: expected value=%s, got value=%s variant=%s reason=%s errorCode=%s errorMessage=%s",
                    impl, scenario, expected, r.getValue(), r.getVariant(), r.getReason(),
                    r.getErrorCode(), r.getErrorMessage()));
        }
    }

    /** Human-readable one-line description of a result, for the verification report. */
    public static String describe(ProviderEvaluation<?> r) {
        return String.format("value=%s variant=%s reason=%s errorCode=%s",
                r.getValue(), r.getVariant(), r.getReason(), r.getErrorCode());
    }
}

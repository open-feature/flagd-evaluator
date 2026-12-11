package dev.openfeature.flagd.evaluator;

import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ArrayNode;
import com.fasterxml.jackson.databind.node.ObjectNode;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableMetadata;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.MutableStructure;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.HashMap;
import java.util.Iterator;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeSet;
import java.util.stream.Stream;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * Evaluation results against the golden results of the Rust core (see "Golden results, per
 * wrapper" in ARCHITECTURE.md), and the binary result decoder.
 *
 * <p>Every flag of every configuration in {@code tests/fixtures/evaluation-golden.jsonl} (testbed
 * flag files, the evaluator flag files, {@code tests/fixtures/binary-result-edge-flags.json},
 * plus an unknown key) is evaluated against no context and every context of the golden file, in
 * both evaluation modes (index and compile cache) and on both backends (Redline native code and
 * the bytecode fallback), on the instance that loaded the configuration and on one spawned from
 * the generation's memory copy, through the {@link EvaluationContext} and the raw-JSON entry points. The
 * results must equal the core's field for field; metadata is compared as a map. The testbed
 * configurations need the flagd-testbed submodule ({@code git submodule update --init testbed});
 * without it, the test runs over the edge-case fixture alone locally and fails in CI (when the
 * {@code CI} environment variable is {@code true}).
 */
class GoldenResultsTest {

    private static final ObjectMapper MAPPER = new ObjectMapper();
    /** The reasons the core itself reports (as this wrapper reports them). */
    private static final Set<Object> CORE_REASONS = Set.of(
            "STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "ERROR", "FALLBACK");
    private static final Path ROOT = Paths.get("..").toAbsolutePath().normalize();

    @ParameterizedTest(name = "compileCache={0}, bytecode={1}, spawned={2}")
    @CsvSource({"false, false, false", "true, false, false", "false, true, false", "true, true, false",
            "false, false, true", "true, false, true"})
    void matchesTheGoldenResultForEveryFlagAndContext(boolean compileCache, boolean bytecode, boolean spawned)
            throws Exception {
        JsonNode golden = loadGolden();
        List<Map<String, Object>> contexts = MAPPER.convertValue(golden.get("contexts"),
                new TypeReference<List<Map<String, Object>>>() { });
        Set<String> outcomes = new TreeSet<>();
        int checked = 0;
        boolean skipped = false;
        try (FlagEvaluator evaluator = evaluator(compileCache, bytecode)) {
            for (JsonNode config : golden.get("configs")) {
                Path path = ROOT.resolve(config.get("path").asText());
                if (!Files.exists(path)) {
                    skipped = true;
                    continue;
                }
                byte[] bytes = Files.readAllBytes(path);
                JsonNode definitions = MAPPER.readTree(bytes).path("flags");
                evaluator.updateState(new String(bytes, StandardCharsets.UTF_8));
                if (spawned) {
                    // Serve from an instance spawned from the generation's memory copy, not from
                    // the instance that loaded the configuration.
                    evaluator.respawnAll();
                }
                Iterator<Map.Entry<String, JsonNode>> flags = config.get("results").fields();
                while (flags.hasNext()) {
                    Map.Entry<String, JsonNode> flag = flags.next();
                    String key = flag.getKey();
                    for (int i = 0; i < contexts.size(); i++) {
                        Map<String, Object> context = contexts.get(i);
                        Map<String, Object> want = normalized(MAPPER.convertValue(flag.getValue().get(i),
                                new TypeReference<Map<String, Object>>() { }));
                        EvaluationContext ctx = context == null ? null : toContext(context);
                        assertThat(canonical(evaluator.evaluateFlag(Object.class, key, ctx)))
                                .as("%s %s %s", path.getFileName(), key, context).isEqualTo(want);
                        String raw = context == null ? null : MAPPER.writeValueAsString(context);
                        assertThat(canonical(evaluator.evaluateFlag(Object.class, key, raw)))
                                .as("raw %s %s %s", path.getFileName(), key, context).isEqualTo(want);
                        Object reason = want.get("reason");
                        // A resolve rule's own reason, decoded from the binary result's extras.
                        boolean custom = !CORE_REASONS.contains(reason)
                                || ("FALLBACK".equals(reason) && want.get("variant") != null)
                                // The core's DISABLED comes from a disabled flag only; any other
                                // DISABLED is a resolve rule's reason, with or without a variant.
                                || ("DISABLED".equals(reason)
                                        && !"DISABLED".equals(definitions.path(key).path("state").asText()))
                                || ("ERROR".equals(reason) && want.get("errorCode") == null);
                        outcomes.add((custom ? "CUSTOM" : reason) + "/" + want.get("errorCode") + "/"
                                + (want.get("variant") != null));
                        checked++;
                    }
                }
            }
        }
        if (skipped) {
            // In CI a missing testbed means a broken checkout, not a reduced local run.
            assertThat(System.getenv("CI"))
                    .as("testbed submodule not checked out in CI: check out with submodules")
                    .isNotEqualTo("true");
            System.err.println("GoldenResultsTest: testbed submodule not checked out, "
                    + "running over tests/fixtures only (git submodule update --init testbed)");
        } else {
            assertThat(outcomes).contains("STATIC/null/true"); // no static flag in the edge fixture
        }
        assertThat(outcomes).contains(
                "DEFAULT/null/true",
                "DEFAULT/null/false",
                "TARGETING_MATCH/null/true",
                "DISABLED/null/false",
                "ERROR/PARSE_ERROR/false",
                "ERROR/GENERAL/false",
                "ERROR/FLAG_NOT_FOUND/false",
                // resolve extras: rule reasons with and without a variant.
                "CUSTOM/null/true",
                "CUSTOM/null/false");
        assertThat(checked).isGreaterThan(skipped ? 100 : 1000);
    }

    /**
     * Reads the JSON Lines golden file (a header with the contexts, then one result per line, in
     * configuration order) into {@code {"contexts": [...], "configs": [{"path", "results": {flag:
     * [result per context]}}]}}.
     */
    private static JsonNode loadGolden() throws IOException {
        List<String> lines = Files.readAllLines(ROOT.resolve("tests/fixtures/evaluation-golden.jsonl"),
                StandardCharsets.UTF_8);
        ObjectNode golden = MAPPER.createObjectNode();
        golden.set("contexts", MAPPER.readTree(lines.get(0)).get("contexts"));
        ArrayNode configs = golden.putArray("configs");
        ObjectNode results = null;
        String path = null;
        for (String text : lines.subList(1, lines.size())) {
            JsonNode line = MAPPER.readTree(text);
            if (!line.get("path").asText().equals(path)) {
                path = line.get("path").asText();
                ObjectNode config = configs.addObject();
                config.put("path", path);
                results = config.putObject("results");
            }
            String flag = line.get("flag").asText();
            if (!results.has(flag)) {
                results.putArray(flag);
            }
            ((ArrayNode) results.get(flag)).add(line.get("result"));
        }
        return golden;
    }

    /**
     * A disabled flag is answered on the host from {@code preEvaluated}, without WASM, in both modes:
     * the cached entry and every evaluation of it equal the golden result (DISABLED, no error code,
     * no variant, the flag's metadata), and {@code resolve*} returns the caller default.
     */
    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void answersADisabledFlagOnTheHostWithTheGoldenResult(boolean compileCache) throws Exception {
        String file = "tests/fixtures/binary-result-edge-flags.json";
        JsonNode golden = loadGolden();
        List<Map<String, Object>> contexts = MAPPER.convertValue(golden.get("contexts"),
                new TypeReference<List<Map<String, Object>>>() { });
        JsonNode want = null;
        for (JsonNode config : golden.get("configs")) {
            if (config.get("path").asText().equals(file)) {
                want = config.get("results").get("disabled");
            }
        }
        assertThat(want).hasSize(contexts.size());
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            UpdateStateResult update = evaluator.updateState(
                    new String(Files.readAllBytes(ROOT.resolve(file)), StandardCharsets.UTF_8));
            assertThat(update.isSuccess()).isTrue();
            EvaluationResult<Object> pre = update.getPreEvaluated().get("disabled");
            assertThat(pre).as("disabled is answered on the host").isNotNull();
            assertThat(canonical(pre)).isEqualTo(normalized(MAPPER.convertValue(want.get(0),
                    new TypeReference<Map<String, Object>>() { })));
            for (int i = 0; i < contexts.size(); i++) {
                Map<String, Object> expected = normalized(MAPPER.convertValue(want.get(i),
                        new TypeReference<Map<String, Object>>() { }));
                assertThat(expected.get("reason")).isEqualTo("DISABLED");
                assertThat(expected.get("errorCode")).isNull();
                assertThat(expected.get("errorMessage")).isNull();
                assertThat(expected.get("variant")).isNull();
                Map<String, Object> context = contexts.get(i);
                assertThat(canonical(evaluator.evaluateFlag(Object.class, "disabled",
                        context == null ? null : toContext(context)))).isEqualTo(expected);
            }
            ProviderEvaluation<Boolean> resolved = evaluator.resolveBooleanValue("disabled", false, new MutableContext());
            assertThat(resolved.getReason()).isEqualTo("DISABLED");
            assertThat(resolved.getValue()).isFalse();
            assertThat(resolved.getVariant()).isNull();
            assertThat(resolved.getErrorCode()).isNull();
            assertThat(resolved.getFlagMetadata().getString("owner")).isEqualTo("a");

            // Proof that the host answered: a sentinel planted in the host cache (the update
            // result's preEvaluated is the cache's map) comes back; WASM could not produce it.
            EvaluationResult<Object> sentinel = new EvaluationResult<>();
            sentinel.setReason("HOST_SENTINEL");
            update.getPreEvaluated().put("disabled", sentinel);
            assertThat(evaluator.evaluateFlag(Object.class, "disabled", new MutableContext()).getReason())
                    .isEqualTo("HOST_SENTINEL");
            assertThat(evaluator.evaluateFlag(Object.class, "disabled", "{}").getReason())
                    .isEqualTo("HOST_SENTINEL");
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void reportsAStaticFlagWithoutDefaultVariantAsDefault(boolean compileCache) throws Exception {
        String config = "{\"flags\": {\"nodef\": {\"state\": \"ENABLED\","
                + " \"variants\": {\"on\": true, \"off\": false}}}}";
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            UpdateStateResult update = evaluator.updateState(config);
            // The core reports FALLBACK; the wrapper reports DEFAULT on its whole public surface.
            EvaluationResult<Object> pre = update.getPreEvaluated().get("nodef");
            assertThat(pre.getReason()).isEqualTo("DEFAULT");
            assertThat(pre.getValue()).isNull();
            for (EvaluationResult<Boolean> r : List.of(
                    evaluator.evaluateFlag(Boolean.class, "nodef", "{}"),
                    evaluator.evaluateFlag(Boolean.class, "nodef", new MutableContext()))) {
                assertThat(r.getReason()).isEqualTo("DEFAULT");
                assertThat(r.getValue()).isNull();
                assertThat(r.getVariant()).isNull();
                assertThat(r.getErrorCode()).isNull();
            }
            ProviderEvaluation<Boolean> resolved = evaluator.resolveBooleanValue("nodef", true, new MutableContext());
            assertThat(resolved.getReason()).isEqualTo("DEFAULT");
            assertThat(resolved.getValue()).isTrue();
            assertThat(resolved.getVariant()).isNull();
            assertThat(resolved.getErrorCode()).isNull();
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void answersEveryFlagBeforeTheFirstUpdateWithAnError(boolean compileCache) throws Exception {
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            for (EvaluationResult<Object> r : List.of(
                    evaluator.evaluateFlag(Object.class, "any", toContext(Map.of("targetingKey", "u"))),
                    evaluator.evaluateFlag(Object.class, "any", "{}"))) {
                assertThat(r.getReason()).isEqualTo("ERROR");
                assertThat(r.getErrorCode()).isEqualTo("FLAG_NOT_FOUND");
                assertThat(r.getErrorMessage()).isEqualTo("Flag state not initialized. Call update_state first.");
            }
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void replacesACallersFlagdForFlagsWithUnknownContextKeys(boolean compileCache) throws Exception {
        String config = "{\"flags\": {\"whole\": {\"state\": \"ENABLED\", \"defaultVariant\": \"no\","
                + " \"variants\": {\"yes\": true, \"no\": false},"
                + " \"targeting\": {\"if\": [{\"and\": ["
                + " {\"==\": [{\"var\": \"$flagd.flagKey\"}, \"whole\"]},"
                + " {\"==\": [{\"var\": \"targetingKey\"}, \"\"]},"
                + " {\"==\": [{\"var\": {\"cat\": [\"x\"]}}, \"\\\"q\\\"\"]}]}, \"yes\", \"no\"]}}}}";
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            UpdateStateResult update = evaluator.updateState(config);
            assertThat(update.getRequiredContextKeys() == null
                    || !update.getRequiredContextKeys().containsKey("whole")).isTrue();
            Map<String, Object> spoofed = Map.of("$flagd", Map.of("flagKey", "spoofed"), "x", "\"q\"");
            assertThat(evaluator.evaluateFlag(Boolean.class, "whole", toContext(spoofed)).getVariant())
                    .isEqualTo("yes");
            assertThat(evaluator.evaluateFlag(Boolean.class, "whole", MAPPER.writeValueAsString(spoofed))
                    .getVariant()).isEqualTo("yes");
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void replacesACallersFlagdAndSendsKeysThatStartWithFlagd(boolean compileCache) throws Exception {
        // Known required keys (the filtered path). "$flagdUser" is a user key, sent like any
        // other.
        String config = "{\"flags\": {\"f\": {\"state\": \"ENABLED\", \"defaultVariant\": \"no\","
                + " \"variants\": {\"yes\": true, \"no\": false},"
                + " \"targeting\": {\"if\": [{\"and\": ["
                + " {\"==\": [{\"var\": \"$flagd.flagKey\"}, \"f\"]},"
                + " {\">\": [{\"var\": \"$flagd.timestamp\"}, 1700000000]},"
                + " {\"==\": [{\"var\": \"targetingKey\"}, \"\"]},"
                + " {\"==\": [{\"var\": \"$flagdUser\"}, \"u\"]}]}, \"yes\", \"no\"]}}}}";
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            UpdateStateResult update = evaluator.updateState(config);
            if (update.getRequiredContextKeys() != null) {
                assertThat(update.getRequiredContextKeys().get("f")).contains("$flagdUser");
            }
            Map<String, Object> spoofed = Map.of("$flagd", Map.of("flagKey", "spoofed", "timestamp", 1),
                    "$flagdUser", "u");
            assertThat(evaluator.evaluateFlag(Boolean.class, "f", toContext(spoofed)).getVariant())
                    .isEqualTo("yes");
            assertThat(evaluator.evaluateFlag(Boolean.class, "f", MAPPER.writeValueAsString(spoofed))
                    .getVariant()).isEqualTo("yes");
            assertThat(evaluator.evaluateFlag(Boolean.class, "f", toContext(Map.of("$flagdUser", "v")))
                    .getVariant()).isEqualTo("no");
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void handsOutFreshObjectValues(boolean compileCache) throws Exception {
        try (FlagEvaluator binary = evaluator(compileCache, false)) {
            binary.updateState(new String(Files.readAllBytes(
                    ROOT.resolve("tests/fixtures/binary-result-edge-flags.json")), StandardCharsets.UTF_8));
            EvaluationContext premium = toContext(Map.of("tier", "premium"));
            EvaluationResult<Object> first = binary.evaluateFlag(Object.class, "objects-and-metadata", premium);
            assertThat(first.getValue()).isEqualTo(Arrays.asList(1, 2, 3));
            @SuppressWarnings("unchecked")
            List<Object> list = (List<Object>) first.getValue();
            list.add(4);
            EvaluationResult<Object> again = binary.evaluateFlag(Object.class, "objects-and-metadata", premium);
            assertThat(again.getValue()).isEqualTo(Arrays.asList(1, 2, 3));
            assertThat(again.getFlagMetadata().getString("owner")).isEqualTo("b");
        }
    }

    @Test
    void decodesTheDocumentedBitLayout() throws Exception {
        BinaryResult.Flag flag = BinaryResult.Flag.fromTableEntry(FlagEvaluator.OBJECT_MAPPER, MAPPER.readTree(
                "{\"key\":\"f\",\"variants\":[[\"off\",false],[\"on\",{\"a\":1}]],\"flagMetadata\":{\"team\":\"x\"}}"));

        EvaluationResult<Object> match = BinaryResult.decode(1 | (2 << 24), flag);
        assertThat(match.getValue()).isEqualTo(Map.of("a", 1));
        assertThat(match.getVariant()).isEqualTo("on");
        assertThat(match.getReason()).isEqualTo("TARGETING_MATCH");
        assertThat(match.getErrorCode()).isNull();
        assertThat(match.getFlagMetadata().getString("team")).isEqualTo("x");

        EvaluationResult<Object> noVariant = BinaryResult.decode(BinaryResult.NO_VARIANT | (5 << 24), flag);
        assertThat(noVariant.getValue()).isNull();
        assertThat(noVariant.getVariant()).isNull();
        assertThat(noVariant.getReason()).isEqualTo("FALLBACK");
        assertThat(noVariant.getFlagMetadata()).isNotNull();

        int error = BinaryResult.NO_VARIANT | (4 << 24) | (2 << 27) | BinaryResult.HAS_MESSAGE;
        EvaluationResult<Object> parseError = BinaryResult.decode(error, flag);
        assertThat(parseError.getReason()).isEqualTo("ERROR");
        assertThat(parseError.getErrorCode()).isEqualTo("PARSE_ERROR");
        assertThat(parseError.getFlagMetadata()).isNull();
        assertThat(BinaryResult.hasMessage(error)).isTrue();

        // A disabled flag evaluated in WASM: no variant, no error, no message, the table metadata.
        int disabledCode = BinaryResult.NO_VARIANT | (3 << 24);
        EvaluationResult<Object> disabled = BinaryResult.decode(disabledCode, flag);
        assertThat(disabled.getValue()).isNull();
        assertThat(disabled.getVariant()).isNull();
        assertThat(disabled.getReason()).isEqualTo("DISABLED");
        assertThat(disabled.getErrorCode()).isNull();
        assertThat(disabled.getErrorMessage()).isNull();
        assertThat(disabled.getFlagMetadata().getString("team")).isEqualTo("x");
        assertThat(BinaryResult.hasMessage(disabledCode)).isFalse();

        int invalidContextCode = BinaryResult.NO_VARIANT | (4 << 24) | (5 << 27) | BinaryResult.HAS_MESSAGE;
        EvaluationResult<Object> invalidContext = BinaryResult.decode(invalidContextCode, flag);
        assertThat(invalidContext.getValue()).isNull();
        assertThat(invalidContext.getReason()).isEqualTo("ERROR");
        assertThat(invalidContext.getErrorCode()).isEqualTo("INVALID_CONTEXT");
        assertThat(invalidContext.getFlagMetadata()).isNull();
        assertThat(BinaryResult.hasMessage(invalidContextCode)).isTrue();

        assertThat(BinaryResult.<Object>decode(BinaryResult.CACHE_MISS, flag)).isNull();
        assertThat(BinaryResult.<Object>decode(5, flag)).isNull(); // index past the table
        assertThat(BinaryResult.<Object>decode(-1, flag)).isNull();
        assertThat(BinaryResult.<Object>decode(6 << 27 | BinaryResult.NO_VARIANT, flag)).isNull(); // unassigned error
    }

    @Test
    void decodesResolveExtras() throws Exception {
        BinaryResult.Flag flag = BinaryResult.Flag.fromTableEntry(FlagEvaluator.OBJECT_MAPPER, MAPPER.readTree(
                "{\"key\":\"f\",\"variants\":[[\"off\",false],[\"on\",true]],"
                        + "\"flagMetadata\":{\"team\":\"x\",\"details\":\"flag\",\"version\":3}}"));
        int code = 1 | (2 << 24) | BinaryResult.HAS_MESSAGE;
        assertThat(BinaryResult.hasExtras(code)).isTrue();
        EvaluationResult<Object> r = BinaryResult.decode(code, flag);
        assertThat(BinaryResult.applyExtras(r,
                "{\"reason\":\"FALLBACK\",\"metadata\":{\"details\":\"rule\",\"share\":0.25,\"n\":7,\"b\":true}}",
                flag, FlagEvaluator.OBJECT_MAPPER)).isTrue();
        assertThat(r.getValue()).isEqualTo(true);
        assertThat(r.getVariant()).isEqualTo("on");
        assertThat(r.getReason()).isEqualTo("FALLBACK");
        assertThat(r.getErrorCode()).isNull();
        assertThat(r.getErrorMessage()).isNull();
        ImmutableMetadata md = r.getFlagMetadata();
        assertThat(md.getString("details")).isEqualTo("rule");
        assertThat(md.getString("team")).isEqualTo("x");
        assertThat(md.getInteger("version")).isEqualTo(3);
        assertThat(md.getDouble("share")).isEqualTo(0.25);
        assertThat(md.getInteger("n")).isEqualTo(7);
        assertThat(md.getBoolean("b")).isTrue();
        // The table's metadata is unchanged.
        assertThat(flag.flagMetadata.getString("details")).isEqualTo("flag");
        assertThat(flag.flagMetadata.asUnmodifiableMap()).doesNotContainKey("share");

        // Metadata only: the base reason stays.
        EvaluationResult<Object> mdOnly = BinaryResult.decode(code, flag);
        assertThat(BinaryResult.applyExtras(mdOnly, "{\"metadata\":{\"details\":\"x\"}}", flag,
                FlagEvaluator.OBJECT_MAPPER)).isTrue();
        assertThat(mdOnly.getReason()).isEqualTo("TARGETING_MATCH");
        assertThat(mdOnly.getFlagMetadata().getString("details")).isEqualTo("x");

        // An error code with the message flag is an error message, not extras.
        int error = BinaryResult.NO_VARIANT | (4 << 24) | (4 << 27) | BinaryResult.HAS_MESSAGE;
        assertThat(BinaryResult.hasExtras(error)).isFalse();
        assertThat(BinaryResult.applyExtras(BinaryResult.decode(code, flag), "not json", flag,
                FlagEvaluator.OBJECT_MAPPER)).isFalse();
        assertThat(BinaryResult.applyExtras(BinaryResult.decode(code, flag), "{\"reason\":1}", flag,
                FlagEvaluator.OBJECT_MAPPER)).isFalse();
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void passesResolveReasonsThroughWithoutChangingTheOutcome(boolean compileCache) throws Exception {
        String config = "{\"metadata\": {\"flagSetId\": \"set\"}, \"flags\": {"
                + "\"f\": {\"state\": \"ENABLED\", \"defaultVariant\": \"off\","
                + " \"variants\": {\"on\": true, \"off\": false},"
                + " \"targeting\": {\"resolve\": [\"on\", {\"var\": \"reason\"}, [[\"details\", \"rule\"]]]}},"
                + "\"nodef\": {\"state\": \"ENABLED\", \"variants\": {\"on\": true},"
                + " \"targeting\": {\"resolve\": [null, {\"var\": \"reason\"}]}}}}";
        try (FlagEvaluator evaluator = evaluator(compileCache, false)) {
            evaluator.updateState(config);
            for (String reason : List.of("FALLBACK", "DISABLED", "ERROR", "DEFAULT", "STATIC", "UNKNOWN")) {
                EvaluationContext ctx = toContext(Map.of("reason", reason));
                ProviderEvaluation<Boolean> typed = evaluator.resolveBooleanValue("f", false, ctx);
                assertThat(typed.getValue()).as(reason).isTrue();
                assertThat(typed.getVariant()).as(reason).isEqualTo("on");
                assertThat(typed.getReason()).as(reason).isEqualTo(reason);
                assertThat(typed.getErrorCode()).as(reason).isNull();
                assertThat(typed.getFlagMetadata().getString("details")).isEqualTo("rule");
                assertThat(typed.getFlagMetadata().getString("flagSetId")).isEqualTo("set");
                EvaluationResult<Boolean> r = evaluator.evaluateFlag(Boolean.class, "f", ctx);
                assertThat(r.getReason()).as(reason).isEqualTo(reason);
                assertThat(r.getErrorMessage()).isNull();

                // A null variant without a default variant: no value, the rule's reason as is.
                ProviderEvaluation<Boolean> none = evaluator.resolveBooleanValue("nodef", false, ctx);
                assertThat(none.getValue()).as(reason).isFalse();
                assertThat(none.getVariant()).isNull();
                assertThat(none.getReason()).as(reason).isEqualTo(reason);
                assertThat(none.getErrorCode()).isNull();
            }
            // Without a rule reason, the core's FALLBACK is still reported as DEFAULT.
            ProviderEvaluation<Boolean> base = evaluator.resolveBooleanValue("nodef", false, new MutableContext());
            assertThat(base.getReason()).isEqualTo("DEFAULT");
            // The type check still applies to a rule reason spelled DISABLED.
            ProviderEvaluation<String> mismatch = evaluator.resolveStringValue("f", "x",
                    toContext(Map.of("reason", "DISABLED")));
            assertThat(mismatch.getErrorCode()).isEqualTo(dev.openfeature.sdk.ErrorCode.TYPE_MISMATCH);
        }
    }

    @Test
    void readsPayloadVariantsInPayloadOrder() throws Exception {
        BinaryResult.Flag flag = BinaryResult.Flag.fromPayload(FlagEvaluator.OBJECT_MAPPER, MAPPER.readTree(
                "{\"state\":\"ENABLED\",\"variants\":{\"B\":1,\"a\":2.5,\"é\":null},\"metadata\":{}}"));
        assertThat(flag.names).containsExactly("B", "a", "é");
        assertThat(flag.values).containsExactly(1, 2.5, null);
        assertThat(flag.flagMetadata).isNull();
    }

    private static FlagEvaluator evaluator(boolean compileCache, boolean bytecode) {
        return FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1)
                .compileCache(compileCache)
                .bytecode(bytecode)
                .build();
    }

    /** The result's fields, metadata as a plain map, numbers as JSON reads them. */
    private static Map<String, Object> canonical(EvaluationResult<?> r) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("value", r.getValue());
        m.put("variant", r.getVariant());
        m.put("reason", r.getReason());
        m.put("errorCode", r.getErrorCode());
        m.put("errorMessage", r.getErrorMessage());
        ImmutableMetadata md = r.getFlagMetadata();
        m.put("flagMetadata", md == null || md.asUnmodifiableMap().isEmpty() ? null : new HashMap<>(md.asUnmodifiableMap()));
        return normalized(m);
    }

    /** All fields present (absent: null), and every number as JSON text reads back. */
    private static Map<String, Object> normalized(Map<String, Object> result) {
        Map<String, Object> m = new LinkedHashMap<>();
        for (String field : List.of("value", "variant", "reason", "errorCode", "errorMessage", "flagMetadata")) {
            m.put(field, result.get(field));
        }
        // The wrapper reports the core's FALLBACK as DEFAULT (FlagEvaluator.normalizeReason). The
        // core's own FALLBACK never has a variant; a FALLBACK with one is a resolve rule's reason,
        // passed through as is.
        if ("FALLBACK".equals(m.get("reason")) && m.get("variant") == null) {
            m.put("reason", "DEFAULT");
        }
        try {
            return MAPPER.readValue(MAPPER.writeValueAsString(m), new TypeReference<LinkedHashMap<String, Object>>() { });
        } catch (IOException e) {
            throw new IllegalStateException(e);
        }
    }

    private static EvaluationContext toContext(Map<String, Object> json) {
        Map<String, Value> attributes = new HashMap<>();
        String targetingKey = null;
        for (Map.Entry<String, Object> e : json.entrySet()) {
            if ("targetingKey".equals(e.getKey()) && e.getValue() instanceof String) {
                targetingKey = (String) e.getValue();
            } else {
                attributes.put(e.getKey(), toValue(e.getValue()));
            }
        }
        return new MutableContext(targetingKey, attributes);
    }

    @SuppressWarnings("unchecked")
    private static Value toValue(Object o) {
        if (o == null) {
            return new Value();
        }
        if (o instanceof Map) {
            Map<String, Value> fields = new HashMap<>();
            ((Map<String, Object>) o).forEach((k, v) -> fields.put(k, toValue(v)));
            return new Value(new MutableStructure(fields));
        }
        if (o instanceof List) {
            List<Value> items = new ArrayList<>();
            for (Object item : (List<Object>) o) {
                items.add(toValue(item));
            }
            return new Value(items);
        }
        if (o instanceof Number) {
            Number n = (Number) o;
            if ((o instanceof Integer || o instanceof Long) && n.longValue() == n.intValue()) {
                return new Value(n.intValue());
            }
            return new Value(n.doubleValue());
        }
        if (o instanceof Boolean) {
            return new Value((Boolean) o);
        }
        return new Value(o.toString());
    }
}

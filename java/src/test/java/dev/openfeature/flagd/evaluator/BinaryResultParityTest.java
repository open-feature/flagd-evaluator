package dev.openfeature.flagd.evaluator;

import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableMetadata;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.MutableStructure;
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
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.TreeSet;
import java.util.stream.Stream;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * Parity of the binary evaluation result with the JSON result (see "Binary Evaluation Result" in
 * ARCHITECTURE.md).
 *
 * <p>Every flag of every testbed flag file, the evaluator testkit flags and
 * {@code tests/fixtures/binary-result-edge-flags.json} (plus an unknown key) is evaluated against
 * no context and every context in {@code tests/fixtures/binary-result-contexts.json}, by an
 * evaluator on the binary path and one forced onto the JSON path, in both evaluation modes (index
 * and compile cache) and on both backends (Redline native code and the bytecode fallback). The
 * results must be equal field for field; metadata is compared as a map. The testbed flags need
 * the flagd-testbed submodule ({@code git submodule update --init testbed}); without it, the
 * test runs over the edge-case fixture alone.
 */
class BinaryResultParityTest {

    private static final ObjectMapper MAPPER = new ObjectMapper();
    private static final Path ROOT = Paths.get("..").toAbsolutePath().normalize();

    /** The flagd-testbed submodule's flags, when it is checked out. */
    private static boolean hasTestbed() {
        return Files.isDirectory(ROOT.resolve("testbed/flags"));
    }

    private static List<Path> configs() throws IOException {
        List<Path> files = new ArrayList<>();
        if (hasTestbed()) {
            try (Stream<Path> s = Files.list(ROOT.resolve("testbed/flags"))) {
                s.filter(p -> p.toString().endsWith(".json")).sorted().forEach(files::add);
            }
            files.add(ROOT.resolve("testbed/evaluator/flags/testkit-flags.json"));
        } else {
            System.err.println("BinaryResultParityTest: testbed submodule not checked out, "
                    + "running over tests/fixtures only (git submodule update --init testbed)");
        }
        files.add(ROOT.resolve("tests/fixtures/binary-result-edge-flags.json"));
        return files;
    }

    private static List<Map<String, Object>> contexts() throws IOException {
        List<Map<String, Object>> contexts = new ArrayList<>();
        contexts.add(null);
        contexts.addAll(MAPPER.readValue(ROOT.resolve("tests/fixtures/binary-result-contexts.json").toFile(),
                new TypeReference<List<Map<String, Object>>>() { }));
        return contexts;
    }

    @ParameterizedTest(name = "compileCache={0}, bytecode={1}")
    @CsvSource({"false, false", "true, false", "false, true", "true, true"})
    void matchesTheJsonResultForEveryTestbedFlagAndContext(boolean compileCache, boolean bytecode)
            throws Exception {
        List<Map<String, Object>> contexts = contexts();
        Set<String> outcomes = new TreeSet<>();
        int checked = 0;
        try (FlagEvaluator binary = evaluator(compileCache, bytecode, true);
             FlagEvaluator json = evaluator(compileCache, bytecode, false)) {
            for (Path config : configs()) {
                String text = new String(Files.readAllBytes(config), StandardCharsets.UTF_8);
                UpdateStateResult a = binary.updateState(text);
                UpdateStateResult b = json.updateState(text);
                assertThat(a.getFlagIndices()).isEqualTo(b.getFlagIndices());
                assertThat(binary.binaryResultInUse()).as(config.toString()).isTrue();
                assertThat(json.binaryResultInUse()).isFalse();

                List<String> keys = new ArrayList<>();
                MAPPER.readTree(text).get("flags").fieldNames().forEachRemaining(keys::add);
                keys.add("no-such-flag");
                for (String key : keys) {
                    for (Map<String, Object> context : contexts) {
                        EvaluationContext ctx = context == null ? null : toContext(context);
                        Map<String, Object> fromJson = canonical(json.evaluateFlag(Object.class, key, ctx));
                        Map<String, Object> fromBinary = canonical(binary.evaluateFlag(Object.class, key, ctx));
                        assertThat(fromBinary).as("%s %s %s", config.getFileName(), key, context)
                                .isEqualTo(fromJson);
                        if (compileCache) {
                            // The raw-JSON entry point shares the compile-cache path.
                            String raw = context == null ? null : MAPPER.writeValueAsString(context);
                            assertThat(canonical(binary.evaluateFlag(Object.class, key, raw)))
                                    .as("raw %s %s %s", config.getFileName(), key, context)
                                    .isEqualTo(canonical(json.evaluateFlag(Object.class, key, raw)));
                        }
                        outcomes.add(fromJson.get("reason") + "/" + fromJson.get("errorCode") + "/"
                                + (fromJson.get("variant") != null));
                        checked++;
                    }
                }
            }
        }
        // The core answers static and disabled flags in preEvaluated, so DISABLED and STATIC come
        // from the host cache on both paths; every outcome the WASM boundary returns must occur.
        if (hasTestbed()) {
            assertThat(outcomes).contains("STATIC/null/true"); // no static flag in the edge fixture
        }
        assertThat(outcomes).contains(
                "DEFAULT/null/true",
                "DEFAULT/null/false",
                "TARGETING_MATCH/null/true",
                "DISABLED/FLAG_NOT_FOUND/false",
                "ERROR/PARSE_ERROR/false",
                "ERROR/GENERAL/false",
                "FLAG_NOT_FOUND/FLAG_NOT_FOUND/false");
        assertThat(checked).isGreaterThan(hasTestbed() ? 1000 : 100);
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void handsOutFreshObjectValues(boolean compileCache) throws Exception {
        try (FlagEvaluator binary = evaluator(compileCache, false, true)) {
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

        EvaluationResult<Object> noVariant = BinaryResult.decode(BinaryResult.NO_VARIANT | (1 << 24), flag);
        assertThat(noVariant.getValue()).isNull();
        assertThat(noVariant.getVariant()).isNull();
        assertThat(noVariant.getReason()).isEqualTo("DEFAULT");
        assertThat(noVariant.getFlagMetadata()).isNotNull();

        int error = BinaryResult.NO_VARIANT | (4 << 24) | (2 << 27) | BinaryResult.HAS_MESSAGE;
        EvaluationResult<Object> parseError = BinaryResult.decode(error, flag);
        assertThat(parseError.getReason()).isEqualTo("ERROR");
        assertThat(parseError.getErrorCode()).isEqualTo("PARSE_ERROR");
        assertThat(parseError.getFlagMetadata()).isNull();
        assertThat(BinaryResult.hasMessage(error)).isTrue();

        assertThat(BinaryResult.<Object>decode(BinaryResult.CACHE_MISS, flag)).isNull();
        assertThat(BinaryResult.<Object>decode(5, flag)).isNull(); // index past the table
        assertThat(BinaryResult.<Object>decode(-1, flag)).isNull();
        assertThat(BinaryResult.<Object>decode(5 << 27 | BinaryResult.NO_VARIANT, flag)).isNull(); // unassigned error
    }

    @Test
    void readsPayloadVariantsInPayloadOrder() throws Exception {
        BinaryResult.Flag flag = BinaryResult.Flag.fromPayload(FlagEvaluator.OBJECT_MAPPER, MAPPER.readTree(
                "{\"state\":\"ENABLED\",\"variants\":{\"B\":1,\"a\":2.5,\"é\":null},\"metadata\":{}}"));
        assertThat(flag.names).containsExactly("B", "a", "é");
        assertThat(flag.values).containsExactly(1, 2.5, null);
        assertThat(flag.flagMetadata).isNull();
    }

    private static FlagEvaluator evaluator(boolean compileCache, boolean bytecode, boolean binaryResult) {
        return FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolSize(1)
                .compileCache(compileCache)
                .binaryResult(binaryResult)
                .bytecode(bytecode)
                .build();
    }

    /** The result's fields, metadata as a plain map. */
    private static Map<String, Object> canonical(EvaluationResult<?> r) {
        Map<String, Object> m = new LinkedHashMap<>();
        m.put("value", r.getValue());
        m.put("variant", r.getVariant());
        m.put("reason", r.getReason());
        m.put("errorCode", r.getErrorCode());
        m.put("errorMessage", r.getErrorMessage());
        ImmutableMetadata md = r.getFlagMetadata();
        m.put("flagMetadata", md == null ? null : new HashMap<>(md.asUnmodifiableMap()));
        return m;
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

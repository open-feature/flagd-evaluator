package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.openfeature.sdk.MutableContext;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;
import java.io.IOException;
import java.math.BigDecimal;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
import java.util.Map;
import java.util.stream.Stream;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.Arguments;
import org.junit.jupiter.params.provider.MethodSource;

/**
 * Runs {@code tests/fixtures/typed-golden.jsonl} (see ARCHITECTURE.md, "Typed-evaluation golden
 * fixture"): the details each {@code resolve*} method returns for every flag and requested type,
 * as the Rust core computes them. Java's integer is 32-bit, so an integer line outside the
 * {@code int} range expects {@code TYPE_MISMATCH} with the caller's default.
 */
class TypedGoldenTest {

    private static final ObjectMapper MAPPER = new ObjectMapper();
    private static final Path ROOT = Paths.get("..").toAbsolutePath().normalize();
    private static final BigDecimal INT_MIN = BigDecimal.valueOf(Integer.MIN_VALUE);
    private static final BigDecimal INT_MAX = BigDecimal.valueOf(Integer.MAX_VALUE);

    private static final List<String> TYPES = List.of("boolean", "string", "integer", "float", "object");
    private static final JsonNode header;
    private static final List<String> lines;

    static {
        try {
            lines = Files.readAllLines(ROOT.resolve("tests/fixtures/typed-golden.jsonl"), StandardCharsets.UTF_8);
            header = MAPPER.readTree(lines.get(0));
        } catch (IOException e) {
            throw new ExceptionInInitializerError(e);
        }
    }

    static Stream<Arguments> cases() throws IOException {
        List<Arguments> cases = new ArrayList<>();
        for (String line : lines.subList(1, lines.size())) {
            if (line.isBlank()) {
                continue;
            }
            JsonNode c = MAPPER.readTree(line);
            cases.add(Arguments.of(c.get("flag").asText() + " as " + c.get("type").asText(), c));
        }
        // Guard against an empty or truncated fixture: every flag of the configuration (plus the
        // missing one) has a line for each of the five types
        JsonNode flags = MAPPER.readTree(Files.readAllBytes(ROOT.resolve(header.get("path").asText()))).get("flags");
        assertThat(cases).hasSize(TYPES.size() * (flags.size() + 1));
        return cases.stream();
    }

    private static FlagEvaluator evaluator(boolean compileCache) throws IOException {
        // the array variant is not valid flagd schema: permissive mode, as the fixture documents
        FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .poolMin(1).poolMax(1).compileCache(compileCache).build();
        String config = new String(Files.readAllBytes(ROOT.resolve(header.get("path").asText())),
                StandardCharsets.UTF_8);
        assertThat(evaluator.updateState(config).isSuccess()).isTrue();
        return evaluator;
    }

    @ParameterizedTest(name = "{0}")
    @MethodSource("cases")
    void statefulMatchesTheFixture(String name, JsonNode c) throws Exception {
        try (FlagEvaluator evaluator = evaluator(false)) {
            check(evaluator, c);
        }
    }

    @ParameterizedTest(name = "{0}")
    @MethodSource("cases")
    void compileCacheMatchesTheFixture(String name, JsonNode c) throws Exception {
        try (FlagEvaluator evaluator = evaluator(true)) {
            check(evaluator, c);
        }
    }

    private static void check(FlagEvaluator evaluator, JsonNode c) {
        String flag = c.get("flag").asText();
        String type = c.get("type").asText();
        JsonNode def = c.get("default");
        assertThat(def).isEqualTo(header.get("defaults").get(type));
        assertThat(TYPES).contains(type);
        JsonNode expected = c.get("expected").deepCopy();
        MutableContext ctx = new MutableContext();

        // Narrower integer: derive the expectation for a value outside int32
        if ("integer".equals(type) && !expected.has("errorCode")) {
            BigDecimal v = expected.get("value").decimalValue();
            if (v.compareTo(INT_MIN) < 0 || v.compareTo(INT_MAX) > 0) {
                com.fasterxml.jackson.databind.node.ObjectNode e = (com.fasterxml.jackson.databind.node.ObjectNode) expected;
                e.set("value", def);
                e.put("reason", "ERROR");
                e.put("errorCode", "TYPE_MISMATCH");
                e.remove("variant");
            }
        }

        ProviderEvaluation<?> actual;
        switch (type) {
            case "boolean":
                actual = evaluator.resolveBooleanValue(flag, def.asBoolean(), ctx);
                break;
            case "string":
                actual = evaluator.resolveStringValue(flag, def.asText(), ctx);
                break;
            case "integer":
                actual = evaluator.resolveIntegerValue(flag, def.asInt(), ctx);
                break;
            case "float":
                actual = evaluator.resolveDoubleValue(flag, def.asDouble(), ctx);
                break;
            case "object":
                actual = evaluator.resolveObjectValue(flag, Value.objectToValue(toJava(def)), ctx);
                break;
            default:
                throw new IllegalArgumentException("unknown type " + type);
        }

        JsonNode value = MAPPER.valueToTree(
                actual.getValue() instanceof Value ? ((Value) actual.getValue()).asStructure().asObjectMap()
                        : actual.getValue());
        assertThat(sameNumbers(value, expected.get("value")))
                .as("value: expected %s but was %s", expected.get("value"), value).isTrue();
        if ("integer".equals(type)) {
            assertThat(actual.getValue()).isInstanceOf(Integer.class);
        }
        assertThat(actual.getVariant()).isEqualTo(text(expected, "variant"));
        assertThat(actual.getReason()).isEqualTo(expected.get("reason").asText());
        assertThat(actual.getErrorCode() == null ? null : actual.getErrorCode().name())
                .isEqualTo(text(expected, "errorCode"));
        Map<String, Object> metadata = actual.getFlagMetadata() == null
                ? Map.of() : actual.getFlagMetadata().asUnmodifiableMap();
        JsonNode expectedMetadata = expected.has("flagMetadata") ? expected.get("flagMetadata")
                : MAPPER.createObjectNode();
        assertThat(sameNumbers(MAPPER.valueToTree(metadata), expectedMetadata))
                .as("flagMetadata: expected %s but was %s", expectedMetadata, metadata).isTrue();
    }

    private static String text(JsonNode node, String field) {
        return node.has(field) && !node.get(field).isNull() ? node.get(field).asText() : null;
    }

    private static Object toJava(JsonNode node) {
        return MAPPER.convertValue(node, Object.class);
    }

    /** Deep equality where numbers compare by value ({@code 1} equals {@code 1.0}). */
    private static boolean sameNumbers(JsonNode a, JsonNode b) {
        if (a.isNumber() && b.isNumber()) {
            return a.decimalValue().compareTo(b.decimalValue()) == 0;
        }
        if (a.isObject() && b.isObject()) {
            if (a.size() != b.size()) {
                return false;
            }
            for (Iterator<String> it = a.fieldNames(); it.hasNext();) {
                String key = it.next();
                if (!b.has(key) || !sameNumbers(a.get(key), b.get(key))) {
                    return false;
                }
            }
            return true;
        }
        if (a.isArray() && b.isArray()) {
            if (a.size() != b.size()) {
                return false;
            }
            for (int i = 0; i < a.size(); i++) {
                if (!sameNumbers(a.get(i), b.get(i))) {
                    return false;
                }
            }
            return true;
        }
        return a.equals(b);
    }
}

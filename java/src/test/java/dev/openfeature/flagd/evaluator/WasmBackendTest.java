package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import dev.openfeature.flagd.evaluator.unified.UnifiedFixtures;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Locale;
import org.junit.jupiter.api.Test;
import run.endive.runtime.ExportFunction;
import run.endive.runtime.Instance;
import run.endive.runtime.Memory;

/**
 * Redline native code versus the bytecode fallback: the default backend must be native code on
 * the platforms Redline targets, and both backends must return byte-identical results.
 */
class WasmBackendTest {

    private static final String SMALL = "{\"targetingKey\":\"user-123\",\"environment\":\"production\","
            + "\"service\":\"checkout\",\"tier\":\"premium\",\"role\":\"admin\",\"region\":\"us-east\",\"score\":85}";

    @Test
    void usesRedlineNativeCodeOnSupportedPlatforms() {
        String os = System.getProperty("os.name").toLowerCase(Locale.ROOT);
        String arch = System.getProperty("os.arch").toLowerCase(Locale.ROOT);
        boolean supportedOs = os.contains("linux") || os.contains("mac") || os.contains("windows");
        boolean supportedArch = arch.equals("amd64") || arch.equals("x86_64") || arch.equals("aarch64");
        String backend = WasmRuntime.backend();
        System.out.println("wasm backend on Java " + System.getProperty("java.version") + ": " + backend);
        if (supportedOs && supportedArch) {
            assertThat(backend).startsWith("redline-native");
        }
    }

    @Test
    void backendPropertySelectsBytecode() throws Exception {
        String previous = System.getProperty(WasmRuntime.BACKEND_PROPERTY);
        try {
            System.setProperty(WasmRuntime.BACKEND_PROPERTY, "bytecode");
            assertThat(WasmRuntime.backend()).startsWith("bytecode");
            assertThat(evaluateAll(WasmRuntime.createInstance()))
                    .isEqualTo(evaluateAll(WasmRuntime.createBytecodeInstance()));
            assertThat(WasmRuntime.createValidatorInstance()).isNotNull();

            System.setProperty(WasmRuntime.BACKEND_PROPERTY, "redline");
            assertThat(WasmRuntime.forceBytecode()).isFalse();

            System.setProperty(WasmRuntime.BACKEND_PROPERTY, "native");
            assertThatThrownBy(WasmRuntime::createInstance)
                    .isInstanceOf(IllegalArgumentException.class)
                    .hasMessageContaining(WasmRuntime.BACKEND_PROPERTY);
        } finally {
            if (previous == null) {
                System.clearProperty(WasmRuntime.BACKEND_PROPERTY);
            } else {
                System.setProperty(WasmRuntime.BACKEND_PROPERTY, previous);
            }
        }
    }

    @Test
    void bytecodeFallbackReturnsSameResultsAsDefaultBackend() throws Exception {
        assertThat(evaluateAll(WasmRuntime.createBytecodeInstance()))
                .isEqualTo(evaluateAll(WasmRuntime.createInstance()));
    }

    @Test
    void bytecodeFallbackServesTheCompileCache() throws Exception {
        assertThat(evaluateAllCached(WasmRuntime.createBytecodeInstance()))
                .isEqualTo(evaluateAllCached(WasmRuntime.createInstance()));
    }

    /**
     * prepare_flags, then per targeting flag eval_cached_bin (miss), eval_compile_bin,
     * eval_cached_bin (hit), with the error message of each code.
     */
    private static List<String> evaluateAllCached(Instance instance) throws Exception {
        List<String> results = new ArrayList<>();
        String prepared = call(instance, "prepare_flags", UnifiedFixtures.flagsJson());
        results.add(prepared);
        JsonNode cacheFlags = new ObjectMapper().readTree(prepared).get("cacheFlags");
        for (String flag : new String[] {"targeted-access", "ab-test", "semver-gate"}) {
            JsonNode f = cacheFlags.get(flag);
            long hash = f.get("hash").bigIntegerValue().longValue();
            results.add(callCode(instance, "eval_cached_bin", new long[] {hash}, SMALL));
            results.add(callCode(instance, "eval_compile_bin", new long[] {hash}, f.get("payload").asText(), SMALL));
            results.add(callCode(instance, "eval_cached_bin", new long[] {hash}, SMALL));
        }
        results.add(callCode(instance, "eval_compile_bin", new long[] {1}, "{not a flag", SMALL));
        results.add(String.valueOf(instance.export("cache_len").apply()[0]));
        results.add(String.valueOf(instance.export("clear_cache").apply()[0]));
        results.add(String.valueOf(instance.export("cache_len").apply()[0]));
        return results;
    }

    /**
     * Calls a binary-result export with the leading arguments, then a (ptr, len) pair per string
     * argument, then the {@code $flagd.timestamp} argument; returns the code and, when the code has
     * one, the error message.
     */
    /** A fixed {@code $flagd.timestamp}, so both backends evaluate the same context. */
    private static final long TIMESTAMP = 1_765_000_000L;

    private static String callCode(Instance instance, String export, long[] leading, String... args) {
        ExportFunction alloc = instance.export("alloc");
        ExportFunction dealloc = instance.export("dealloc");
        Memory memory = instance.memory();
        long[] params = new long[leading.length + args.length * 2 + 1];
        params[params.length - 1] = TIMESTAMP;
        System.arraycopy(leading, 0, params, 0, leading.length);
        for (int i = 0; i < args.length; i++) {
            byte[] bytes = args[i].getBytes(StandardCharsets.UTF_8);
            long ptr = alloc.apply(bytes.length)[0];
            memory.write((int) ptr, bytes);
            params[leading.length + 2 * i] = ptr;
            params[leading.length + 2 * i + 1] = bytes.length;
        }
        int code = (int) instance.export(export).apply(params)[0];
        String result = Integer.toHexString(code);
        if (BinaryResult.hasMessage(code)) {
            // A module-owned buffer: not freed.
            long packed = instance.export("binary_result_message").apply()[0];
            result += " " + memory.readString((int) (packed >>> 32), (int) (packed & 0xFFFFFFFFL));
        }
        for (int i = 0; i < args.length; i++) {
            dealloc.apply(params[leading.length + 2 * i], params[leading.length + 2 * i + 1]);
        }
        return result;
    }

    /** load_flags, then evaluate_by_index_bin for every index and one past them. */
    private static List<String> evaluateAll(Instance instance) throws Exception {
        List<String> results = new ArrayList<>();
        String update = call(instance, "load_flags", UnifiedFixtures.flagsJson());
        results.add(update);
        int flags = new ObjectMapper().readTree(update).get("flags").size();
        for (int index = 0; index <= flags; index++) {
            results.add(callCode(instance, "evaluate_by_index_bin", new long[] {index}, SMALL));
        }
        results.add(callCode(instance, "evaluate_by_index_bin", new long[] {0}, "{not json"));
        return results;
    }

    /** Writes each argument into linear memory, calls the export with (ptr, len) pairs, reads the packed result. */
    private static String call(Instance instance, String export, String... args) {
        ExportFunction alloc = instance.export("alloc");
        ExportFunction dealloc = instance.export("dealloc");
        Memory memory = instance.memory();
        long[] params = new long[args.length * 2];
        for (int i = 0; i < args.length; i++) {
            byte[] bytes = args[i].getBytes(StandardCharsets.UTF_8);
            long ptr = alloc.apply(bytes.length)[0];
            memory.write((int) ptr, bytes);
            params[2 * i] = ptr;
            params[2 * i + 1] = bytes.length;
        }
        long packed = instance.export(export).apply(params)[0];
        int ptr = (int) (packed >>> 32);
        int len = (int) (packed & 0xFFFFFFFFL);
        String result = memory.readString(ptr, len);
        dealloc.apply(ptr, len);
        for (int i = 0; i < args.length; i++) {
            dealloc.apply(params[2 * i], params[2 * i + 1]);
        }
        return result;
    }
}

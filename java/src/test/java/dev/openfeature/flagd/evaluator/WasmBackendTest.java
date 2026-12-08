package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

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
    void bytecodeFallbackReturnsSameResultsAsDefaultBackend() {
        assertThat(evaluateAll(WasmRuntime.createBytecodeInstance()))
                .isEqualTo(evaluateAll(WasmRuntime.createInstance()));
    }

    private static List<String> evaluateAll(Instance instance) {
        List<String> results = new ArrayList<>();
        results.add(call(instance, "update_state", UnifiedFixtures.flagsJson()));
        for (String flag : new String[] {"simple-bool", "targeted-access", "ab-test", "semver-gate", "missing"}) {
            results.add(call(instance, "evaluate_reusable", flag, SMALL));
        }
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

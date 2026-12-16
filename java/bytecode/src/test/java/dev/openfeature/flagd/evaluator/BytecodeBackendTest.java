package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.ValueSource;
import run.endive.runtime.ByteArrayMemory;
import run.endive.runtime.Instance;

/**
 * The bytecode artifact runs on Endive's generated JVM bytecode with a {@link ByteArrayMemory},
 * and has neither Redline nor jffi on its classpath.
 */
class BytecodeBackendTest {

    @Test
    void runsOnTheGeneratedBytecode() {
        assertThat(WasmRuntime.backend()).isEqualTo("bytecode");
    }

    @Test
    void instancesUseByteArrayMemory() {
        Instance evaluator = WasmRuntime.createInstance();
        Instance validator = WasmRuntime.createValidatorInstance();
        try {
            assertThat(evaluator.memory()).isInstanceOf(ByteArrayMemory.class);
            assertThat(validator.memory()).isInstanceOf(ByteArrayMemory.class);
        } finally {
            evaluator.close();
            validator.close();
        }
    }

    @ParameterizedTest
    @ValueSource(strings = {
        "run.endive.redline.experimental.api.NativeMachineFactoryProvider",
        "run.endive.redline.experimental.runner.PanamaMachineFactoryProvider",
        "run.endive.redline.experimental.runner.jffi.JffiMachineFactoryProvider",
        "com.kenai.jffi.Foreign",
    })
    void hasNoNativeRunnerOnTheClasspath(String className) {
        assertThatThrownBy(() -> Class.forName(className)).isInstanceOf(ClassNotFoundException.class);
    }
}

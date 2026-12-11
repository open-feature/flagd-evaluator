package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;

class WasmRuntimeTest {

    /** {@link WasmRuntime} provides no import values, so the module must not import anything. */
    @Test
    void theModuleImportsNothing() {
        assertThat(CompiledEvaluator.load().importSection().stream()).isEmpty();
    }
}

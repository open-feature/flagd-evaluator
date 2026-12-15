package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import java.util.ArrayList;
import java.util.List;
import org.junit.jupiter.api.Test;
import run.endive.wasm.WasmModule;
import run.endive.wasm.types.ExportSection;

class WasmRuntimeTest {

    /** {@link WasmRuntime} provides no import values, so the module must not import anything. */
    @Test
    void theModuleImportsNothing() {
        assertThat(CompiledEvaluator.load().importSection().stream()).isEmpty();
    }

    @Test
    void theValidatorModuleImportsNothing() {
        assertThat(CompiledValidator.load().importSection().stream()).isEmpty();
    }

    /** The evaluator module does not validate (#348). */
    @Test
    void theEvaluatorModuleHasNoValidationExports() {
        assertThat(exports(CompiledEvaluator.load()))
                .doesNotContain("validate_flags", "validate_flags_since", "set_validation_mode")
                .contains("memory", "alloc", "dealloc", "load_flags", "prepare_flags_since");
    }

    @Test
    void theValidatorModuleExportsTheValidationApi() {
        assertThat(exports(CompiledValidator.load()))
                .containsAll(FlagEvaluator.VALIDATOR_EXPORTS)
                .doesNotContain("set_validation_mode", "load_flags", "prepare_flags_since");
    }

    private static List<String> exports(WasmModule module) {
        ExportSection section = module.exportSection();
        List<String> names = new ArrayList<>();
        for (int i = 0; i < section.exportCount(); i++) {
            names.add(section.getExport(i).name());
        }
        return names;
    }
}

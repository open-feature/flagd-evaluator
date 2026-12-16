package dev.openfeature.flagd.evaluator;

import run.endive.runtime.ByteArrayMemory;
import run.endive.runtime.Instance;

/**
 * Runtime environment for the flagd-evaluator WASM modules, on Endive's generated JVM bytecode
 * (the {@code flagd-evaluator-java-bytecode} artifact).
 *
 * <p>Creates instances of the two modules that Endive's build-time compiler turned into classes:
 * the evaluator ({@code flagd_evaluator.wasm}, {@code CompiledEvaluator}) and the schema validator
 * ({@code flagd_validator.wasm}, {@code CompiledValidator}, #348). The compiler splits functions
 * too large for the JIT into smaller methods, and linear memory is a {@link ByteArrayMemory}
 * (#384). There is no native code: no Redline, no jffi or Panama, no
 * {@code --enable-native-access}. Neither module imports anything, so an instance is built
 * without import values. {@code CompiledValidator} is touched only by the validator methods, so
 * an evaluator that never validates never loads it.
 *
 * <p>Same API as the {@code flagd-evaluator-java-redline} artifact's {@code WasmRuntime}; the
 * bytecode variants there are the defaults here.
 */
public final class WasmRuntime {

    private WasmRuntime() {
        // Utility class - prevent instantiation
    }

    /**
     * Create a configured WASM instance ready for flag evaluation, on the generated JVM bytecode.
     *
     * @return a WASM instance ready for use
     */
    public static Instance createInstance() {
        return Instance.builder(CompiledEvaluator.load())
                .withMachineFactory(CompiledEvaluator::create)
                .withMemoryFactory(ByteArrayMemory::new)
                .build();
    }

    /** {@link #createInstance()}: this artifact runs on the bytecode only (tests). */
    static Instance createBytecodeInstance() {
        return createInstance();
    }

    /**
     * Create an instance of the schema validator module ({@code flagd_validator.wasm}), on the
     * generated JVM bytecode.
     *
     * @return a validator WASM instance
     */
    public static Instance createValidatorInstance() {
        return Instance.builder(CompiledValidator.load())
                .withMachineFactory(CompiledValidator::create)
                .withMemoryFactory(ByteArrayMemory::new)
                .build();
    }

    /** {@link #createValidatorInstance()}: this artifact runs on the bytecode only (tests). */
    static Instance createValidatorBytecodeInstance() {
        return createValidatorInstance();
    }

    /** Name of the backend {@link #createInstance()} uses: always {@code "bytecode"}. */
    public static String backend() {
        return "bytecode";
    }
}

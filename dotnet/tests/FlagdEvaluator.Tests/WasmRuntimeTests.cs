using FluentAssertions;
using Wasmtime;
using Xunit;

namespace FlagdEvaluator.Tests;

public class WasmRuntimeTests
{
    private static byte[] Resource(string name)
    {
        using var stream = typeof(FlagEvaluator).Assembly.GetManifestResourceStream(name);
        stream.Should().NotBeNull(
            $"the library embeds {name}: build it with scripts/build-wasm.sh and copy it to dotnet/src/FlagdEvaluator/");
        using var ms = new MemoryStream();
        stream!.CopyTo(ms);
        return ms.ToArray();
    }

    /// WasmRuntime creates instances without imports, so neither module may import anything.
    [Theory]
    [InlineData("flagd_evaluator.wasm")]
    [InlineData("flagd_validator.wasm")]
    public void TheModulesImportNothing(string name)
    {
        using var engine = new Engine();
        using var module = Module.FromBytes(engine, name, Resource(name));

        module.Imports.Should().BeEmpty();
    }

    /// The evaluator module never validates (#348): validation is the validator module's.
    [Fact]
    public void TheEvaluatorModuleHasNoValidationExports()
    {
        using var engine = new Engine();
        using var module = Module.FromBytes(engine, "flagd_evaluator", Resource("flagd_evaluator.wasm"));
        var names = module.Exports.Select(e => e.Name).ToList();

        names.Should().NotContain(new[] { "validate_flags", "validate_flags_since", "set_validation_mode" });
        names.Should().Contain(new[] { "memory", "alloc", "dealloc", "load_flags", "prepare_flags_since", "take_load_tokens", "take_load_reduced" });
    }

    [Fact]
    public void TheValidatorModuleExportsTheValidationSet()
    {
        using var engine = new Engine();
        using var module = Module.FromBytes(engine, "flagd_validator", Resource("flagd_validator.wasm"));
        var names = module.Exports.Select(e => e.Name).ToList();

        names.Should().Contain(WasmRuntime.ValidatorExports);
        names.Should().Contain(new[] { "memory", "alloc", "dealloc", "validate_flags" });
        // Strict validates what a load loaded (#362): the validator has no validate_flags_since.
        names.Should().NotContain(new[] { "validate_flags_since", "load_flags", "set_validation_mode", "evaluate_by_index_bin" });
    }

    [Theory]
    [InlineData(ValidationMode.Strict, true)]
    [InlineData(ValidationMode.Permissive, false)]
    [InlineData(ValidationMode.Off, false)]
    public void OnlyStrictCompilesTheValidatorAtConstruction(ValidationMode mode, bool compiled)
    {
        using var runtime = new WasmRuntime(mode);
        runtime.AwaitValidator();
        runtime.ValidatorCompiled.Should().Be(compiled);
    }

    [Fact]
    public void AValidatorInstanceSpawnedFromTheImageValidates()
    {
        using var runtime = new WasmRuntime(ValidationMode.Permissive);
        Snapshot image;
        using (var first = ValidatorInstance.Create(runtime))
        {
            first.CallValidateFlags("{\"flags\":{}}").Should().Contain("\"valid\":true");
            image = first.CaptureImage();
        }
        using var inst = ValidatorInstance.Spawn(runtime, image);
        inst.CallValidateFlags("{\"flags\":{\"x\":{\"state\":\"BROKEN\"}}}").Should().Contain("\"valid\":false");
        inst.CallValidateFlags("{\"flags\":{}}"u8.ToArray()).Should().Contain("\"valid\":true");
    }
}

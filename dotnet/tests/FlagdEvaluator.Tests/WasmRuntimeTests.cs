using FluentAssertions;
using Wasmtime;
using Xunit;

namespace FlagdEvaluator.Tests;

public class WasmRuntimeTests
{
    /// WasmRuntime creates instances without imports, so the module must not import anything.
    [Fact]
    public void TheModuleImportsNothing()
    {
        using var stream = typeof(FlagEvaluator).Assembly.GetManifestResourceStream("flagd_evaluator.wasm");
        stream.Should().NotBeNull(
            "the library embeds flagd_evaluator.wasm: build it with scripts/build-wasm.sh and copy it to dotnet/src/FlagdEvaluator/");
        using var ms = new MemoryStream();
        stream!.CopyTo(ms);

        using var engine = new Engine();
        using var module = Module.FromBytes(engine, "flagd_evaluator", ms.ToArray());

        module.Imports.Should().BeEmpty();
    }
}

using System.Reflection;
using Wasmtime;

namespace FlagdEvaluator;

/// <summary>
/// Manages the shared Wasmtime Engine and the compiled Module.
/// Thread-safe: Engine and Module are compiled once and shared by every instance.
/// The module imports nothing, so instances are created without imports.
/// </summary>
internal sealed class WasmRuntime : IDisposable
{
    private readonly Engine _engine;
    private readonly Wasmtime.Module _module;

    /// <summary>The size of a freshly instantiated module's memory, in bytes.</summary>
    internal long InitialMemoryBytes { get; }

    internal WasmRuntime() : this(EmbeddedModule())
    {
    }

    /// <summary>A runtime of the given module bytes (tests: a modified module).</summary>
    internal WasmRuntime(byte[] module)
    {
        _engine = new Engine();
        _module = Wasmtime.Module.FromBytes(_engine, "flagd_evaluator", module);

        InitialMemoryBytes = _module.Exports.OfType<MemoryExport>().FirstOrDefault()?.Minimum * 65536 ?? 0;
    }

    /// <summary>The embedded module's bytes.</summary>
    internal static byte[] EmbeddedModule()
    {
        var assembly = Assembly.GetExecutingAssembly();
        using var stream = assembly.GetManifestResourceStream("flagd_evaluator.wasm")
            ?? throw new EvaluatorException("Embedded WASM resource 'flagd_evaluator.wasm' not found");
        using var ms = new MemoryStream();
        stream.CopyTo(ms);
        return ms.ToArray();
    }

    /// <summary>
    /// Creates a new WASM instance (Store + Instance pair).
    /// Each instance has its own linear memory and can evaluate independently.
    /// No imports are passed: a module that imported something would fail to instantiate.
    /// </summary>
    internal (Store Store, Instance Instance) CreateInstance()
    {
        var store = new Store(_engine);
        var instance = new Instance(store, _module);
        return (store, instance);
    }

    public void Dispose()
    {
        _module.Dispose();
        _engine.Dispose();
    }
}

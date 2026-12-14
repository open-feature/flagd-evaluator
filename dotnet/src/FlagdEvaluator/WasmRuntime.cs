using System.Reflection;
using Wasmtime;

namespace FlagdEvaluator;

/// <summary>
/// Manages the shared Wasmtime Engine and the compiled modules (#348): the evaluator module
/// (<c>flagd_evaluator.wasm</c>) and the schema validator module (<c>flagd_validator.wasm</c>).
/// Thread-safe: both are compiled once and shared by every instance. Neither imports anything,
/// so instances are created without imports.
/// <para>
/// The validator module depends on the validation mode: <see cref="ValidationMode.Strict"/>
/// starts compiling it in the constructor, concurrently with the evaluator module (see
/// <see cref="AwaitValidator"/>); <see cref="ValidationMode.Permissive"/> compiles it on first use
/// (the background worker's first job); <see cref="ValidationMode.Off"/> never does.
/// </para>
/// </summary>
internal sealed class WasmRuntime : IDisposable
{
    internal const string EvaluatorResource = "flagd_evaluator.wasm";
    internal const string ValidatorResource = "flagd_validator.wasm";

    /// <summary>The exports the validator module must have.</summary>
    internal static readonly string[] ValidatorExports =
        { "memory", "alloc", "dealloc", "validate_flags", "validate_flags_since" };

    private readonly Engine _engine;
    private readonly Wasmtime.Module _module;
    private readonly Lazy<Wasmtime.Module> _validator;
    // Strict: the validator compile started by the constructor.
    private readonly Task? _validatorCompile;

    /// <summary>The size of a freshly instantiated evaluator module's memory, in bytes.</summary>
    internal long InitialMemoryBytes { get; }

    /// <summary>The size of a freshly instantiated validator module's memory, in bytes (0 until compiled).</summary>
    internal long ValidatorInitialMemoryBytes { get; private set; }

    internal WasmRuntime(ValidationMode mode = ValidationMode.Off) : this(EmbeddedModule(), mode)
    {
    }

    /// <summary>A runtime of the given evaluator module bytes (tests: a modified module).</summary>
    internal WasmRuntime(byte[] module, ValidationMode mode = ValidationMode.Off)
    {
        _engine = new Engine();
        _validator = new Lazy<Wasmtime.Module>(CompileValidator, LazyThreadSafetyMode.ExecutionAndPublication);
        try
        {
            if (mode == ValidationMode.Strict)
                _validatorCompile = Task.Run(() => _validator.Value);

            _module = Wasmtime.Module.FromBytes(_engine, "flagd_evaluator", module);
            InitialMemoryBytes = _module.Exports.OfType<MemoryExport>().FirstOrDefault()?.Minimum * 65536 ?? 0;
        }
        catch
        {
            WaitQuietly();
            DisposeValidator();
            _engine.Dispose();
            throw;
        }
    }

    /// <summary>The embedded evaluator module's bytes.</summary>
    internal static byte[] EmbeddedModule() => ReadResource(EvaluatorResource);

    private static byte[] ReadResource(string name)
    {
        var assembly = Assembly.GetExecutingAssembly();
        using var stream = assembly.GetManifestResourceStream(name)
            ?? throw new EvaluatorException($"Embedded WASM resource '{name}' not found");
        using var ms = new MemoryStream();
        stream.CopyTo(ms);
        return ms.ToArray();
    }

    /// <summary>Compiles the validator module and checks its imports and exports.</summary>
    private Wasmtime.Module CompileValidator()
    {
        Wasmtime.Module module;
        try
        {
            module = Wasmtime.Module.FromBytes(_engine, "flagd_validator", ReadResource(ValidatorResource));
        }
        catch (EvaluatorException)
        {
            throw;
        }
        catch (Exception e)
        {
            throw new EvaluatorException($"{ValidatorResource} does not compile: {e.Message}");
        }
        try
        {
            if (module.Imports.Count > 0)
                throw new EvaluatorException(
                    $"{ValidatorResource} imports {string.Join(", ", module.Imports.Select(i => $"{i.ModuleName}.{i.Name}"))}; it must import nothing");
            var names = module.Exports.Select(e => e.Name).ToHashSet(StringComparer.Ordinal);
            var missing = ValidatorExports.Where(n => !names.Contains(n)).ToArray();
            if (missing.Length > 0)
                throw new EvaluatorException(
                    $"{ValidatorResource} lacks the export(s) {string.Join(", ", missing)}");
            ValidatorInitialMemoryBytes = module.Exports.OfType<MemoryExport>().First().Minimum * 65536;
            return module;
        }
        catch
        {
            module.Dispose();
            throw;
        }
    }

    /// <summary>
    /// Strict: waits for the validator compile the constructor started, and throws its failure
    /// (an <see cref="EvaluatorException"/> naming <c>flagd_validator.wasm</c>). No-op otherwise.
    /// </summary>
    internal void AwaitValidator()
    {
        if (_validatorCompile == null)
            return;
        try
        {
            _validatorCompile.GetAwaiter().GetResult();
        }
        catch (EvaluatorException)
        {
            throw;
        }
        catch (Exception e)
        {
            throw new EvaluatorException($"{ValidatorResource} failed to compile: {e.Message}");
        }
    }

    /// <summary>True once the validator module has been compiled (tests).</summary>
    internal bool ValidatorCompiled => _validator.IsValueCreated;

    /// <summary>
    /// Creates a new evaluator WASM instance (Store + Instance pair).
    /// Each instance has its own linear memory and can evaluate independently.
    /// No imports are passed: a module that imported something would fail to instantiate.
    /// </summary>
    internal (Store Store, Instance Instance) CreateInstance()
    {
        var store = new Store(_engine);
        var instance = new Instance(store, _module);
        return (store, instance);
    }

    /// <summary>
    /// Creates a new validator WASM instance, compiling the validator module first if no call did
    /// yet (Permissive: the background worker's first job).
    /// </summary>
    internal (Store Store, Instance Instance) CreateValidatorInstance()
    {
        var module = _validator.Value;
        var store = new Store(_engine);
        try
        {
            return (store, new Instance(store, module));
        }
        catch
        {
            store.Dispose();
            throw;
        }
    }

    private void WaitQuietly()
    {
        try { _validatorCompile?.Wait(); }
        catch { /* reported by AwaitValidator, or irrelevant once disposing */ }
    }

    private void DisposeValidator()
    {
        if (_validator.IsValueCreated)
        {
            try { _validator.Value.Dispose(); }
            catch { /* a failed compile holds no module */ }
        }
    }

    public void Dispose()
    {
        WaitQuietly();
        DisposeValidator();
        _module.Dispose();
        _engine.Dispose();
    }
}

using System.Text;
using Wasmtime;

namespace FlagdEvaluator;

/// <summary>
/// An instance of the schema validator module (<c>flagd_validator.wasm</c>, #348). Not
/// thread-safe: every validation runs on a throwaway instance spawned from the validator image
/// (one instance warmed up with <c>validate_flags('{"flags":{}}')</c>, so the schema is compiled
/// in its memory), which keeps validations concurrency-safe.
/// </summary>
internal sealed class ValidatorInstance : IDisposable
{
    private readonly Store _store;
    private readonly Memory _memory;
    private readonly Func<int, int> _alloc;
    private readonly Action<int, int> _dealloc;
    private readonly Func<int, int, long> _validateFlags;
    private readonly Func<int, int, int, int, long> _validateFlagsSince;
    private readonly long _initialMemoryBytes;

    private ValidatorInstance(WasmRuntime runtime)
    {
        var (store, instance) = runtime.CreateValidatorInstance();
        _store = store;
        _initialMemoryBytes = runtime.ValidatorInitialMemoryBytes;
        try
        {
            const string missing = WasmRuntime.ValidatorResource + " missing export ";
            _memory = instance.GetMemory("memory")
                ?? throw new EvaluatorException(missing + "'memory'");
            _alloc = instance.GetFunction<int, int>("alloc")
                ?? throw new EvaluatorException(missing + "'alloc'");
            _dealloc = instance.GetAction<int, int>("dealloc")
                ?? throw new EvaluatorException(missing + "'dealloc'");
            _validateFlags = instance.GetFunction<int, int, long>("validate_flags")
                ?? throw new EvaluatorException(missing + "'validate_flags'");
            _validateFlagsSince = instance.GetFunction<int, int, int, int, long>("validate_flags_since")
                ?? throw new EvaluatorException(missing + "'validate_flags_since'");
        }
        catch
        {
            store.Dispose();
            throw;
        }
    }

    /// <summary>A fresh validator instance (compiles the validator module on first use).</summary>
    internal static ValidatorInstance Create(WasmRuntime runtime) => new(runtime);

    /// <summary>An instance whose memory is a copy of <paramref name="image"/>.</summary>
    internal static ValidatorInstance Spawn(WasmRuntime runtime, Snapshot image)
    {
        var inst = new ValidatorInstance(runtime);
        try
        {
            MemoryImage.Restore(inst._memory, image);
        }
        catch
        {
            inst.Dispose();
            throw;
        }
        return inst;
    }

    /// <summary>This idle instance's memory, to spawn validators from.</summary>
    internal Snapshot CaptureImage() => MemoryImage.Capture(_memory, _initialMemoryBytes, 0, 0, 0, null);

    /// <summary>Calls validate_flags: the module's <c>{"valid":…,"errors":[…]}</c> JSON.</summary>
    internal string CallValidateFlags(string configJson) =>
        CallWithConfig(configJson, (ptr, len) => _validateFlags(ptr, len));

    /// <summary>
    /// Calls validate_flags_since: validates only the flags whose reuse token
    /// <paramref name="known"/> (24-byte records) does not hold, plus everything that is not a
    /// flag. Same JSON as <see cref="CallValidateFlags"/>.
    /// </summary>
    internal string CallValidateFlagsSince(string configJson, byte[] known)
    {
        if (known.Length == 0)
            return CallWithConfig(configJson, (ptr, len) => _validateFlagsSince(ptr, len, 0, 0));
        int knownPtr = _alloc(known.Length);
        if (knownPtr == 0)
            throw new EvaluatorException($"alloc of {known.Length} bytes failed");
        try
        {
            known.AsSpan().CopyTo(_memory.GetSpan(knownPtr, known.Length));
            return CallWithConfig(configJson, (ptr, len) => _validateFlagsSince(ptr, len, knownPtr, known.Length));
        }
        finally
        {
            _dealloc(knownPtr, known.Length);
        }
    }

    private string CallWithConfig(string configJson, Func<int, int, long> export)
    {
        var bytes = Encoding.UTF8.GetBytes(configJson);
        if (bytes.Length > WasmInstance.MaxConfigSize)
            throw new EvaluatorException($"Config size {bytes.Length} exceeds max {WasmInstance.MaxConfigSize}");
        int ptr = _alloc(bytes.Length);
        if (ptr == 0 && bytes.Length > 0)
            throw new EvaluatorException($"alloc of {bytes.Length} bytes failed");
        try
        {
            bytes.AsSpan().CopyTo(_memory.GetSpan(ptr, bytes.Length));
            long packed = export(ptr, bytes.Length);
            int resultPtr = (int)((ulong)packed >> 32);
            int resultLen = (int)((ulong)packed & 0xFFFFFFFFL);
            string result = _memory.ReadString(resultPtr, resultLen);
            _dealloc(resultPtr, resultLen);
            return result;
        }
        finally
        {
            _dealloc(ptr, bytes.Length);
        }
    }

    /// <summary>Drops the instance with its store and memory.</summary>
    public void Dispose() => _store.Dispose();
}

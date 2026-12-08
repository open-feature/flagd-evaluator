using System.Text;
using Wasmtime;

namespace FlagdEvaluator;

/// <summary>
/// A single WASM module instance with pre-allocated buffers for evaluation.
/// Not thread-safe — each instance is used by one thread at a time via the pool.
/// </summary>
internal sealed class WasmInstance : IDisposable
{
    internal const int MaxFlagKeySize = 256;
    internal const int MaxContextSize = 1024 * 1024;       // 1MB
    internal const int MaxConfigSize  = 100 * 1024 * 1024; // 100MB

    private readonly Store _store;
    private readonly Instance _instance;
    private readonly Memory _memory;

    // WASM function exports
    private readonly Func<int, int> _alloc;
    private readonly Action<int, int> _dealloc;
    private readonly Func<int, int, long> _updateState;
    private readonly Func<int, int, int, int, long> _evaluateReusable;
    private readonly Func<int, int, int, long>? _evaluateByIndex;

    // Compile-cache exports; null unless compile-cache mode is enabled
    private readonly Func<int, int, long>? _prepareFlags;
    private readonly Func<long, int, int, long>? _evalCached;
    private readonly Func<long, int, int, int, int, long>? _evalCompile;
    private readonly Func<int>? _clearCache;
    private readonly Func<int>? _cacheLen;

    // Binary result exports (issue #136); null with an older module, which then uses the JSON path
    private readonly Func<int, int, int, int>? _evaluateByIndexBin;
    private readonly Func<long>? _variantTable;
    private readonly Func<long>? _binaryResultMessage;
    private readonly Func<long, int, int, int>? _evalCachedBin;
    private readonly Func<long, int, int, int, int, int>? _evalCompileBin;

    // Pre-allocated buffers in WASM linear memory
    internal int FlagKeyBufferPtr { get; }
    internal int ContextBufferPtr { get; }

    // Generation stamp — set during UpdateState, checked during evaluation
    internal ulong Generation { get; set; }

    // Compile-cache mode: the snapshot generation this instance's cache belongs to, and how many
    // flags it has compiled since its last clear. Only touched while the instance is checked out.
    private ulong _cacheGeneration;
    private int _cacheCount;

    internal WasmInstance(WasmRuntime runtime, bool permissiveValidation, bool compileCache = false)
    {
        var (store, instance) = runtime.CreateInstance();
        _store = store;
        _instance = instance;

        _memory = instance.GetMemory("memory")
            ?? throw new EvaluatorException("WASM module missing 'memory' export");

        _alloc = instance.GetFunction<int, int>("alloc")
            ?? throw new EvaluatorException("WASM module missing 'alloc' export");
        _dealloc = instance.GetAction<int, int>("dealloc")
            ?? throw new EvaluatorException("WASM module missing 'dealloc' export");
        _updateState = instance.GetFunction<int, int, long>("update_state")
            ?? throw new EvaluatorException("WASM module missing 'update_state' export");
        _evaluateReusable = instance.GetFunction<int, int, int, int, long>("evaluate_reusable")
            ?? throw new EvaluatorException("WASM module missing 'evaluate_reusable' export");
        _evaluateByIndex = instance.GetFunction<int, int, int, long>("evaluate_by_index");

        if (compileCache)
        {
            const string missing = "WASM module missing compile-cache export ";
            _prepareFlags = instance.GetFunction<int, int, long>("prepare_flags")
                ?? throw new EvaluatorException(missing + "'prepare_flags'");
            _evalCached = instance.GetFunction<long, int, int, long>("eval_cached")
                ?? throw new EvaluatorException(missing + "'eval_cached'");
            _evalCompile = instance.GetFunction<long, int, int, int, int, long>("eval_compile")
                ?? throw new EvaluatorException(missing + "'eval_compile'");
            _clearCache = instance.GetFunction<int>("clear_cache")
                ?? throw new EvaluatorException(missing + "'clear_cache'");
            _cacheLen = instance.GetFunction<int>("cache_len")
                ?? throw new EvaluatorException(missing + "'cache_len'");
        }

        _evaluateByIndexBin = instance.GetFunction<int, int, int, int>("evaluate_by_index_bin");
        _variantTable = instance.GetFunction<long>("variant_table");
        _binaryResultMessage = instance.GetFunction<long>("binary_result_message");
        if (compileCache)
        {
            _evalCachedBin = instance.GetFunction<long, int, int, int>("eval_cached_bin");
            _evalCompileBin = instance.GetFunction<long, int, int, int, int, int>("eval_compile_bin");
        }

        // Pre-allocate buffers
        FlagKeyBufferPtr = _alloc(MaxFlagKeySize);
        ContextBufferPtr = _alloc(MaxContextSize);

        // Set validation mode
        var setValidationFn = instance.GetFunction<int, long>("set_validation_mode");
        if (setValidationFn != null)
        {
            int mode = permissiveValidation ? 1 : 0;
            setValidationFn(mode);
        }
    }

    internal bool HasEvaluateByIndex => _evaluateByIndex != null;

    /// <summary>The module has the binary result exports of the stateful path.</summary>
    internal bool HasBinaryResult => _evaluateByIndexBin != null && _variantTable != null && _binaryResultMessage != null;

    /// <summary>The module has the binary result exports of the compile-cache path.</summary>
    internal bool HasBinaryCacheResult => _evalCachedBin != null && _evalCompileBin != null && _binaryResultMessage != null;

    /// <summary>
    /// The variant table of this instance's current state (variant_table), parsed straight from
    /// WASM memory, then freed. Call after a successful update_state.
    /// </summary>
    internal FlagTableEntry[] CallVariantTable()
    {
        if (_variantTable == null)
            throw new EvaluatorException("variant_table export not available");
        long packed = _variantTable();
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        try
        {
            return BinaryResult.ParseVariantTable(_memory.GetSpan(ptr, len));
        }
        finally
        {
            _dealloc(ptr, len);
        }
    }

    /// <summary>
    /// Evaluates a flag by index with a binary result (evaluate_by_index_bin): one export call, no
    /// result memory to read or free. An error message, if any, costs one more call.
    /// </summary>
    internal EvaluationResult CallEvaluateByIndexBinary(uint flagIndex, ReadOnlySpan<byte> context, FlagTableEntry entry)
    {
        var (contextPtr, contextLen) = WriteContext(context);
        int code = _evaluateByIndexBin!((int)flagIndex, contextPtr, contextLen);
        return BinaryResult.Decode(code, entry, _readMessage ??= ReadBinaryMessage);
    }

    private Func<string>? _readMessage;

    /// <summary>
    /// The error message of the last binary result: a module-owned buffer, not freed, valid until
    /// the next binary evaluation call on this instance.
    /// </summary>
    private string ReadBinaryMessage()
    {
        long packed = _binaryResultMessage!();
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        return len == 0 ? "" : Encoding.UTF8.GetString(_memory.GetSpan(ptr, len));
    }

    /// <summary>
    /// Calls update_state on this WASM instance. Allocates memory for the config,
    /// calls the export, reads and copies the result, then deallocates.
    /// </summary>
    internal string CallUpdateState(string configJson)
    {
        var configBytes = Encoding.UTF8.GetBytes(configJson);
        if (configBytes.Length > MaxConfigSize)
            throw new EvaluatorException($"Config size {configBytes.Length} exceeds max {MaxConfigSize}");
        int configPtr = _alloc(configBytes.Length);
        WriteBytes(configPtr, configBytes);

        try
        {
            long packed = _updateState(configPtr, configBytes.Length);
            return ReadAndDeallocResult(packed);
        }
        finally
        {
            _dealloc(configPtr, configBytes.Length);
        }
    }

    /// <summary>
    /// Evaluates a flag by key (evaluate_reusable). The key is encoded straight into the
    /// pre-allocated key buffer in WASM memory, the context copied into the context buffer, and the
    /// result parsed from WASM memory: one export call plus the result <c>dealloc</c>.
    /// </summary>
    internal EvaluationResult CallEvaluateReusable(string flagKey, ReadOnlySpan<byte> context)
    {
        int keyLen = WriteFlagKey(flagKey);
        var (contextPtr, contextLen) = WriteContext(context);
        long packed = _evaluateReusable(FlagKeyBufferPtr, keyLen, contextPtr, contextLen);
        return ReadResult(packed);
    }

    /// <summary>
    /// Evaluates a flag by index (evaluate_by_index) using the pre-allocated context buffer.
    /// </summary>
    internal EvaluationResult CallEvaluateByIndex(uint flagIndex, ReadOnlySpan<byte> context)
    {
        if (_evaluateByIndex == null)
            throw new EvaluatorException("evaluate_by_index export not available");

        var (contextPtr, contextLen) = WriteContext(context);
        long packed = _evaluateByIndex((int)flagIndex, contextPtr, contextLen);
        return ReadResult(packed);
    }

    /// <summary>
    /// Calls prepare_flags (compile-cache mode): validates, parses and compiles the configuration
    /// once and returns the per-flag payloads. Leaves this instance's own flag state untouched.
    /// </summary>
    internal string CallPrepareFlags(string configJson)
    {
        if (_prepareFlags == null)
            throw new EvaluatorException("prepare_flags export not available");
        var configBytes = Encoding.UTF8.GetBytes(configJson);
        if (configBytes.Length > MaxConfigSize)
            throw new EvaluatorException($"Config size {configBytes.Length} exceeds max {MaxConfigSize}");
        int configPtr = _alloc(configBytes.Length);
        WriteBytes(configPtr, configBytes);

        try
        {
            long packed = _prepareFlags(configPtr, configBytes.Length);
            return ReadAndDeallocResult(packed);
        }
        finally
        {
            _dealloc(configPtr, configBytes.Length);
        }
    }

    /// <summary>
    /// Evaluates a flag through this instance's compile cache (eval_cached); on a miss compiles the
    /// payload, caches it and evaluates (eval_compile). The cache is cleared first when it belongs
    /// to an older snapshot generation, or when <paramref name="limit"/> (&gt; 0) is reached.
    /// </summary>
    internal EvaluationResult CallEvaluateCached(CompiledFlagEntry entry, ReadOnlySpan<byte> context, ulong generation, int limit)
    {
        if (_evalCached == null || _evalCompile == null || _clearCache == null)
            throw new EvaluatorException("compile-cache exports not available");

        ClearCacheIfStale(generation, limit);

        var (contextPtr, contextLen) = WriteContext(context);
        long packed = _evalCached((long)entry.Hash, contextPtr, contextLen);
        if (packed != 0)
            return ReadResult(packed);

        int flagPtr = _alloc(entry.Payload.Length);
        WriteBytes(flagPtr, entry.Payload);
        try
        {
            packed = _evalCompile((long)entry.Hash, flagPtr, entry.Payload.Length, contextPtr, contextLen);
            _cacheCount++;
            return ReadResult(packed);
        }
        finally
        {
            _dealloc(flagPtr, entry.Payload.Length);
        }
    }

    /// <summary>
    /// <see cref="CallEvaluateCached"/> with binary results (eval_cached_bin, and eval_compile_bin
    /// on a miss), rebuilt from the flag's table entry.
    /// </summary>
    internal EvaluationResult CallEvaluateCachedBinary(CompiledFlagEntry entry, ReadOnlySpan<byte> context, ulong generation, int limit)
    {
        if (_evalCachedBin == null || _evalCompileBin == null || _clearCache == null)
            throw new EvaluatorException("binary compile-cache exports not available");

        ClearCacheIfStale(generation, limit);

        var (contextPtr, contextLen) = WriteContext(context);
        int code = _evalCachedBin((long)entry.Hash, contextPtr, contextLen);
        if (code != BinaryResult.CacheMiss)
            return BinaryResult.Decode(code, entry.Table!, _readMessage ??= ReadBinaryMessage);

        int flagPtr = _alloc(entry.Payload.Length);
        WriteBytes(flagPtr, entry.Payload);
        try
        {
            code = _evalCompileBin((long)entry.Hash, flagPtr, entry.Payload.Length, contextPtr, contextLen);
            _cacheCount++;
        }
        finally
        {
            _dealloc(flagPtr, entry.Payload.Length);
        }
        return BinaryResult.Decode(code, entry.Table!, _readMessage ??= ReadBinaryMessage);
    }

    // Content-addressed entries stay correct across generations; clearing only drops flags the
    // current configuration may no longer use. Only move forward, so a caller still holding an
    // older snapshot does not wipe a cache that is already current.
    private void ClearCacheIfStale(ulong generation, int limit)
    {
        if (generation > _cacheGeneration || (limit > 0 && _cacheCount >= limit))
        {
            _clearCache!();
            _cacheGeneration = Math.Max(_cacheGeneration, generation);
            _cacheCount = 0;
        }
    }

    /// <summary>Number of flags compiled in this instance's cache (0 outside compile-cache mode).</summary>
    internal int CompileCacheCount => _cacheLen?.Invoke() ?? 0;

    /// <summary>
    /// Copies the serialized context into the pre-allocated context buffer. An empty context is
    /// passed as (0, 0). Throws, before writing anything, when it does not fit the buffer.
    /// </summary>
    private (int Ptr, int Len) WriteContext(ReadOnlySpan<byte> context)
    {
        if (context.Length == 0)
            return (0, 0);
        if (context.Length > MaxContextSize)
            throw new EvaluatorException($"Context size {context.Length} bytes exceeds the maximum of {MaxContextSize} bytes");
        context.CopyTo(_memory.GetSpan(ContextBufferPtr, context.Length));
        return (ContextBufferPtr, context.Length);
    }

    /// <summary>
    /// Encodes the flag key as UTF-8 straight into the pre-allocated key buffer. Throws, before
    /// writing anything, when the encoded key does not fit the buffer.
    /// </summary>
    private int WriteFlagKey(string flagKey)
    {
        // Up to 3 UTF-8 bytes per UTF-16 char: short keys skip the exact count.
        if (flagKey.Length * 3 > MaxFlagKeySize)
        {
            int byteCount = Encoding.UTF8.GetByteCount(flagKey);
            if (byteCount > MaxFlagKeySize)
                throw new EvaluatorException($"Flag key size {byteCount} bytes exceeds the maximum of {MaxFlagKeySize} bytes");
        }
        return Encoding.UTF8.GetBytes(flagKey, _memory.GetSpan(FlagKeyBufferPtr, MaxFlagKeySize));
    }

    private void WriteBytes(int ptr, byte[] data)
    {
        var span = _memory.GetSpan(ptr, data.Length);
        data.AsSpan().CopyTo(span);
    }

    /// <summary>
    /// Unpacks a result pointer+length, parses the evaluation result straight from WASM memory (no
    /// managed string copy), then deallocates. Nothing calls into WASM between the two, so the
    /// memory cannot grow and the span stays valid while it is parsed.
    /// </summary>
    private EvaluationResult ReadResult(long packed)
    {
        int resultPtr = (int)((ulong)packed >> 32);
        int resultLen = (int)((ulong)packed & 0xFFFFFFFFL);
        try
        {
            return EvaluationResultReader.Read(_memory.GetSpan(resultPtr, resultLen));
        }
        finally
        {
            _dealloc(resultPtr, resultLen);
        }
    }

    /// <summary>
    /// Unpacks a result pointer+length, reads the string (copy), then deallocates.
    /// Memory.ReadString creates a managed string copy, so it's safe to dealloc after.
    /// </summary>
    private string ReadAndDeallocResult(long packed)
    {
        int resultPtr = (int)((ulong)packed >> 32);
        int resultLen = (int)((ulong)packed & 0xFFFFFFFFL);

        // ReadString creates a managed copy — safe to dealloc after
        string result = _memory.ReadString(resultPtr, resultLen);
        _dealloc(resultPtr, resultLen);
        return result;
    }

    public void Dispose()
    {
        _dealloc(FlagKeyBufferPtr, MaxFlagKeySize);
        _dealloc(ContextBufferPtr, MaxContextSize);
        _store.Dispose();
    }
}

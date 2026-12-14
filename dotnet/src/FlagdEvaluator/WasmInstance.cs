using System.Buffers.Binary;
using System.Text;
using Wasmtime;

namespace FlagdEvaluator;

/// <summary>
/// A single WASM module instance with pre-allocated buffers for evaluation.
/// Not thread-safe — each instance is used by one thread at a time via the pool.
/// <para>
/// Created with <see cref="Create"/> (setup) or <see cref="Spawn"/> (a copy of a snapshot).
/// </para>
/// </summary>
internal sealed class WasmInstance : IDisposable
{
    internal const int MaxContextSize = 1024 * 1024;       // 1MB
    internal const int MaxConfigSize = 100 * 1024 * 1024; // 100MB

    // The context buffer an instance starts with. It grows on demand up to MaxContextSize, and
    // only on the instance that needs it: a buffer of MaxContextSize took 16 of an idle
    // instance's 44 memory pages (#277).
    internal const int InitialContextBufferSize = 16 * 1024;

    private readonly Store _store;
    private readonly Instance _instance;
    private readonly Memory _memory;

    // WASM function exports
    private readonly Func<int, int> _alloc;
    private readonly Action<int, int> _dealloc;
    // load_flags_since (#330): (config_ptr, config_len, known_ptr, known_len) -> packed response;
    // with no records it is load_flags. Its reuse tokens come from take_load_tokens.
    private readonly Func<int, int, int, int, long> _loadFlagsSince;
    private readonly Func<long> _takeLoadTokens;
    private readonly Func<int, int, int, int, int> _loadFlagsSincePossible;

    // Binary result exports (see "Binary Evaluation Result" in ARCHITECTURE.md)
    private readonly Func<int, int, int, long, int> _evaluateByIndexBin;
    private readonly Func<long> _binaryResultMessage;
    // Batch export (stateful mode): (indices_ptr, indices_len, ctx_ptr, ctx_len, timestamp) -> packed output
    private readonly Func<int, int, int, int, long, long> _evaluateByIndexBatchBin;

    // Compile-cache exports; null unless compile-cache mode is enabled
    private readonly Func<int, int, int, int, long>? _prepareFlagsSince;
    private readonly Func<long, int, int, long, int>? _evalCachedBin;
    private readonly Func<long, int, int, int, int, long, int>? _evalCompileBin;
    private readonly Func<int>? _clearCache;
    private readonly Func<int>? _cacheLen;
    private readonly Func<int>? _cacheBytes;
    private readonly Func<int, int, int>? _forgetCached;
    private readonly Func<int, int, int, int, long, long>? _evalCachedBatchBin;

    // Batch ids buffer in WASM memory: allocated on first use, grown geometrically (a host whose
    // batches grow reallocates rarely). Not part of any snapshot: spawned instances start without.
    private int _batchPtr;
    private int _batchCap;

    // Context buffer in WASM linear memory (part of every snapshot; see WriteContext)
    internal int ContextBufferPtr { get; private set; }
    internal int ContextBufferSize { get; private set; }

    // Compile-cache mode: the forget-log epoch this instance has applied, the hashes it compiled
    // from a snapshot an update had replaced (see NoteStale), how many flags its cache holds, and
    // its estimated compiled size (read from the module only with a byte budget). Only touched
    // while the instance is checked out.
    private ulong _forgotEpoch;
    private readonly List<ulong> _staleCompiled = new();
    private int _cacheCount;
    private long _cacheByteCount;

    /// <summary>
    /// Creates an instance by running the module's setup: allocates the context buffer and sets
    /// the validation mode. Its memory, captured with <see cref="CaptureSnapshot"/>, is the base
    /// every other instance is spawned from.
    /// </summary>
    internal static WasmInstance Create(WasmRuntime runtime, bool permissiveValidation, bool compileCache, bool cacheBytes = false) =>
        Create(runtime, permissiveValidation ? ValidationMode.Permissive : ValidationMode.Strict, compileCache, cacheBytes);

    /// <inheritdoc cref="Create(WasmRuntime, bool, bool, bool)"/>
    internal static WasmInstance Create(WasmRuntime runtime, ValidationMode mode, bool compileCache, bool cacheBytes = false)
    {
        var inst = new WasmInstance(runtime, compileCache, cacheBytes);
        inst.ContextBufferPtr = inst._alloc(InitialContextBufferSize);
        inst.ContextBufferSize = InitialContextBufferSize;
        try
        {
            inst.SetValidationMode((int)mode);
            foreach (var name in ModeExports(mode))
            {
                if (inst._instance.GetFunction(name) == null)
                    throw new EvaluatorException(
                        $"WASM module missing '{name}' export, required by ValidationMode.{mode}");
            }
        }
        catch
        {
            inst.Dispose();
            throw;
        }
        return inst;
    }

    /// <summary>
    /// The exports a validation mode needs beyond the ones every instance resolves: only
    /// <see cref="ValidationMode.Permissive"/> calls <c>validate_flags</c> (in the background), so a
    /// module without it still works in Strict and Off.
    /// </summary>
    internal static IReadOnlyList<string> ModeExports(ValidationMode mode) =>
        mode == ValidationMode.Permissive ? new[] { "validate_flags" } : Array.Empty<string>();

    /// <summary>
    /// Calls the <c>set_validation_mode</c> export, which returns a status: 0 when the mode is
    /// set, 1 when the mode is invalid.
    /// </summary>
    /// <exception cref="EvaluatorException">The module lacks the export or rejects the mode.</exception>
    internal void SetValidationMode(int mode)
    {
        var setValidationFn = _instance.GetFunction<int, int>("set_validation_mode")
            ?? throw new EvaluatorException("WASM module lacks the set_validation_mode export");
        var status = setValidationFn(mode);
        if (status != 0)
            throw new EvaluatorException(
                $"Failed to set validation mode {mode}: invalid mode (status {status})");
    }

    /// <summary>
    /// Spawns an instance at the snapshot's generation: instantiates the module, grows its memory
    /// to the snapshot's page count and copies the snapshot bytes in. No parse, no validation.
    /// The module's only mutable global, <c>__stack_pointer</c>, is back at its initial value
    /// whenever an instance is idle, so the memory is the whole state.
    /// </summary>
    internal static WasmInstance Spawn(WasmRuntime runtime, Snapshot snapshot, bool compileCache, bool cacheBytes = false)
    {
        var inst = new WasmInstance(runtime, compileCache, cacheBytes);
        try
        {
            long pages = inst._memory.GetSize();
            if (snapshot.Pages > pages)
                inst._memory.Grow(snapshot.Pages - pages);
            var bytes = snapshot.Bytes;
            for (int offset = 0; offset < bytes.Length; offset += CopyChunk)
            {
                int len = Math.Min(CopyChunk, bytes.Length - offset);
                bytes.AsSpan(offset, len).CopyTo(inst._memory.GetSpan(offset, len));
            }
        }
        catch
        {
            inst.Dispose();
            throw;
        }
        inst.ContextBufferPtr = snapshot.ContextBufferPtr;
        inst.ContextBufferSize = snapshot.ContextBufferSize;
        inst.Origin = snapshot;
        inst.Spawned = true;
        return inst;
    }

    private const int CopyChunk = 1 << 30;

    /// <summary>
    /// Captures this idle instance's memory as the snapshot of generation
    /// <paramref name="generation"/>, and makes it this instance's origin. Trailing zero bytes are
    /// not kept (a spawned instance's memory is zero there already), but the module's initial
    /// memory always is, so data segments the instance has zeroed are restored as well.
    /// </summary>
    internal Snapshot CaptureSnapshot(ulong generation, object? state)
    {
        long length = _memory.GetLength();
        if (length > Array.MaxLength)
            throw new EvaluatorException($"WASM memory of {length} bytes is too large to snapshot");
        var span = _memory.GetSpan(0, (int)length);
        int used = Math.Max(span.LastIndexOfAnyExcept((byte)0) + 1, (int)Math.Min(length, _initialMemoryBytes));
        var snapshot = new Snapshot(generation, span[..used].ToArray(), _memory.GetSize(), ContextBufferPtr, ContextBufferSize, state);
        Origin = snapshot;
        Spawned = false; // its state is its own now, not a copy
        return snapshot;
    }

    /// <summary>The snapshot this instance was spawned from or captured; its generation is the instance's.</summary>
    internal Snapshot? Origin { get; set; }

    internal ulong Generation => Origin?.Generation ?? 0;

    /// <summary>True when this instance's state is a snapshot copy (not set up or loaded by itself).</summary>
    internal bool Spawned { get; private set; }

    /// <summary>True once the instance has been retired (its store disposed).</summary>
    internal bool Disposed { get; private set; }

    /// <summary>Current size of the instance's linear memory, in 64 KiB pages.</summary>
    internal long MemoryPages => _memory.GetSize();

    private readonly long _initialMemoryBytes;

    /// <param name="cacheBytes">
    /// Whether a compile-cache byte budget is set: only then is the <c>cache_bytes</c> export
    /// (#344) looked up, so a module built before it still works without a budget.
    /// </param>
    private WasmInstance(WasmRuntime runtime, bool compileCache, bool cacheBytes)
    {
        var (store, instance) = runtime.CreateInstance();
        _store = store;
        _instance = instance;
        _initialMemoryBytes = runtime.InitialMemoryBytes;

        _memory = instance.GetMemory("memory")
            ?? throw new EvaluatorException("WASM module missing 'memory' export");

        _alloc = instance.GetFunction<int, int>("alloc")
            ?? throw new EvaluatorException("WASM module missing 'alloc' export");
        _dealloc = instance.GetAction<int, int>("dealloc")
            ?? throw new EvaluatorException("WASM module missing 'dealloc' export");
        _loadFlagsSince = instance.GetFunction<int, int, int, int, long>("load_flags_since")
            ?? throw new EvaluatorException("WASM module missing 'load_flags_since' export");
        _takeLoadTokens = instance.GetFunction<long>("take_load_tokens")
            ?? throw new EvaluatorException("WASM module missing 'take_load_tokens' export");
        _loadFlagsSincePossible = instance.GetFunction<int, int, int, int, int>("load_flags_since_possible")
            ?? throw new EvaluatorException("WASM module missing 'load_flags_since_possible' export");
        _evaluateByIndexBin = instance.GetFunction<int, int, int, long, int>("evaluate_by_index_bin")
            ?? throw new EvaluatorException("WASM module missing 'evaluate_by_index_bin' export");
        _evaluateByIndexBatchBin = instance.GetFunction<int, int, int, int, long, long>("evaluate_by_index_batch_bin")
            ?? throw new EvaluatorException("WASM module missing 'evaluate_by_index_batch_bin' export");
        _binaryResultMessage = instance.GetFunction<long>("binary_result_message")
            ?? throw new EvaluatorException("WASM module missing 'binary_result_message' export");

        if (compileCache)
        {
            const string missing = "WASM module missing compile-cache export ";
            _prepareFlagsSince = instance.GetFunction<int, int, int, int, long>("prepare_flags_since")
                ?? throw new EvaluatorException(missing + "'prepare_flags_since'");
            _evalCachedBin = instance.GetFunction<long, int, int, long, int>("eval_cached_bin")
                ?? throw new EvaluatorException(missing + "'eval_cached_bin'");
            _evalCompileBin = instance.GetFunction<long, int, int, int, int, long, int>("eval_compile_bin")
                ?? throw new EvaluatorException(missing + "'eval_compile_bin'");
            _clearCache = instance.GetFunction<int>("clear_cache")
                ?? throw new EvaluatorException(missing + "'clear_cache'");
            _cacheLen = instance.GetFunction<int>("cache_len")
                ?? throw new EvaluatorException(missing + "'cache_len'");
            if (cacheBytes)
            {
                _cacheBytes = instance.GetFunction<int>("cache_bytes")
                    ?? throw new EvaluatorException(
                        "CompileCacheBytes needs a WASM module with the 'cache_bytes' export (#344); this module has none");
            }
            _forgetCached = instance.GetFunction<int, int, int>("forget_cached")
                ?? throw new EvaluatorException(missing + "'forget_cached'");
            _evalCachedBatchBin = instance.GetFunction<int, int, int, int, long, long>("eval_cached_batch_bin")
                ?? throw new EvaluatorException(missing + "'eval_cached_batch_bin'");
        }
    }

    /// <summary>Tests only: grows the memory by <paramref name="pages"/>, as a large call would.</summary>
    internal void GrowMemoryForTest(long pages) => _memory.Grow(pages);

    /// <summary>
    /// Tests only: calls an evaluation export with a context pointer far outside the linear
    /// memory, which makes the guest trap (out-of-bounds memory access): eval_cached_bin in
    /// compile-cache mode, else evaluate_by_index_bin (which reads the context once a state is
    /// loaded).
    /// </summary>
    internal void TrapForTest()
    {
        const int outOfBounds = 0x7FFF_0000;
        if (_evalCachedBin != null)
            _evalCachedBin(0, outOfBounds, 64, NowSeconds());
        else
            _evaluateByIndexBin(0, outOfBounds, 64, NowSeconds());
    }

    /// <summary>
    /// Evaluates a flag by index with a binary result (evaluate_by_index_bin): one export call, no
    /// result memory to read or free. An error message, if any, costs one more call.
    /// </summary>
    internal EvaluationResult CallEvaluateByIndexBinary(uint flagIndex, ReadOnlySpan<byte> context, FlagTableEntry entry)
    {
        var (contextPtr, contextLen) = WriteContext(context);
        int code = _evaluateByIndexBin((int)flagIndex, contextPtr, contextLen, NowSeconds());
        return BinaryResult.Decode(code, entry, _readMessage ??= ReadBinaryMessage);
    }

    private Func<string>? _readMessage;

    /// <summary>The current Unix time in seconds: the module sets <c>$flagd.timestamp</c> to it.</summary>
    private static long NowSeconds() => DateTimeOffset.UtcNow.ToUnixTimeSeconds();

    /// <summary>
    /// The error message of the last binary result: a module-owned buffer, not freed, valid until
    /// the next binary evaluation call on this instance.
    /// </summary>
    private string ReadBinaryMessage()
    {
        long packed = _binaryResultMessage();
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        return len == 0 ? "" : Encoding.UTF8.GetString(_memory.GetSpan(ptr, len));
    }

    /// <summary>
    /// Loads the whole configuration on this WASM instance (load_flags_since without records, which
    /// is load_flags): validates and loads it, and returns the per-flag entries the host builds its
    /// caches from (or the rejection), with the flags' reuse tokens.
    /// </summary>
    internal LoadedConfig CallLoadFlags(string configJson) => CallLoadFlagsSince(configJson, Array.Empty<byte>());

    /// <summary>
    /// Calls load_flags_since (#330) with <paramref name="known"/>, the 24-byte reuse token records
    /// of the flags this instance holds, in index order (empty: a whole load). With records, in an
    /// instance that holds those flags, it loads only the flags that changed, or refuses with
    /// <c>reload</c> (loading nothing). After a successful load the reuse tokens of the response's
    /// flags are taken (<c>take_load_tokens</c>) and freed in the instance, before anyone captures
    /// its memory.
    /// </summary>
    internal LoadedConfig CallLoadFlagsSince(string configJson, byte[] known)
    {
        int knownPtr = WriteKnown(known);
        LoadedConfig loaded;
        try
        {
            loaded = LoadedConfig.Parse(CallConfigExport((ptr, len) => _loadFlagsSince(ptr, len, knownPtr, known.Length), configJson));
        }
        finally
        {
            if (known.Length > 0)
                _dealloc(knownPtr, known.Length);
        }
        if (loaded.Response.Success)
        {
            long packed = _takeLoadTokens();
            int ptr = (int)((ulong)packed >> 32);
            int len = (int)((ulong)packed & 0xFFFFFFFFL);
            if (len > 0)
            {
                loaded.Records = _memory.GetSpan(ptr, len).ToArray();
                _dealloc(ptr, len);
            }
        }
        return loaded;
    }

    /// <summary>
    /// Whether load_flags_since with <paramref name="known"/>, in an instance holding those flags,
    /// would load rather than refuse at once (load_flags_since_possible, #330): false when nothing
    /// is reused or most of the configuration changed. Any instance can answer it.
    /// </summary>
    internal bool CallLoadFlagsSincePossible(string configJson, byte[] known)
    {
        var configBytes = Encoding.UTF8.GetBytes(configJson);
        if (configBytes.Length > MaxConfigSize || known.Length == 0)
            return false;
        int configPtr = _alloc(configBytes.Length);
        if (configPtr == 0)
            throw new EvaluatorException($"alloc of {configBytes.Length} bytes failed");
        try
        {
            WriteBytes(configPtr, configBytes);
            int knownPtr = WriteKnown(known);
            try
            {
                return _loadFlagsSincePossible(configPtr, configBytes.Length, knownPtr, known.Length) == 1;
            }
            finally
            {
                _dealloc(knownPtr, known.Length);
            }
        }
        finally
        {
            _dealloc(configPtr, configBytes.Length);
        }
    }

    /// <summary>Writes reuse token records into the instance: their pointer (0 when there are none).</summary>
    private int WriteKnown(byte[] known)
    {
        if (known.Length == 0)
            return 0;
        int ptr = _alloc(known.Length);
        if (ptr == 0)
            throw new EvaluatorException($"alloc of {known.Length} bytes failed");
        WriteBytes(ptr, known);
        return ptr;
    }

    /// <summary>
    /// Calls validate_flags: checks the configuration against the flag schema without touching
    /// this instance's state, and returns the module's <c>{"valid":…,"errors":[…]}</c> JSON.
    /// </summary>
    internal string CallValidateFlags(string configJson)
    {
        var validateFlags = _validateFlags ??= _instance.GetFunction<int, int, long>("validate_flags")
            ?? throw new EvaluatorException("WASM module missing 'validate_flags' export");
        return CallConfigExport(validateFlags, configJson);
    }

    private Func<int, int, long>? _validateFlags;

    /// <summary>
    /// Calls prepare_flags_since (compile-cache mode): validates, parses and compiles the
    /// configuration's flags that <paramref name="known"/> (the 24-byte reuse-token records of the
    /// flags the host holds; empty: none) does not cover, and returns their payloads. Leaves this
    /// instance's own flag state untouched.
    /// </summary>
    internal string CallPrepareFlagsSince(string configJson, byte[] known)
    {
        if (_prepareFlagsSince == null)
            throw new EvaluatorException("prepare_flags_since export not available");
        int knownPtr = WriteKnown(known);
        try
        {
            return CallConfigExport((ptr, len) => _prepareFlagsSince(ptr, len, knownPtr, known.Length), configJson);
        }
        finally
        {
            if (known.Length > 0)
                _dealloc(knownPtr, known.Length);
        }
    }

    /// <summary>
    /// Calls an export that takes the configuration (ptr, len) and returns a packed result:
    /// allocates memory for the config, calls the export, reads and copies the result, then
    /// deallocates.
    /// </summary>
    private string CallConfigExport(Func<int, int, long> export, string configJson)
    {
        var configBytes = Encoding.UTF8.GetBytes(configJson);
        if (configBytes.Length > MaxConfigSize)
            throw new EvaluatorException($"Config size {configBytes.Length} exceeds max {MaxConfigSize}");
        int configPtr = _alloc(configBytes.Length);
        WriteBytes(configPtr, configBytes);

        try
        {
            long packed = export(configPtr, configBytes.Length);
            return ReadAndDeallocResult(packed);
        }
        finally
        {
            _dealloc(configPtr, configBytes.Length);
        }
    }

    /// <summary>
    /// Evaluates a flag through this instance's compile cache (eval_cached_bin); on a miss compiles
    /// the payload, caches it and evaluates (eval_compile_bin): <paramref name="compiled"/>. The
    /// result is rebuilt from the flag's table entry. The cache is tidied first (see
    /// <see cref="TidyCache"/>).
    /// </summary>
    internal EvaluationResult CallEvaluateCachedBinary(CompiledFlagEntry entry, ReadOnlySpan<byte> context, ForgetLog log, CacheLimits limit, out bool compiled)
    {
        if (_evalCachedBin == null || _evalCompileBin == null || _clearCache == null)
            throw new EvaluatorException("compile-cache exports not available");

        compiled = false;
        TidyCache(log, limit);

        var (contextPtr, contextLen) = WriteContext(context);
        long now = NowSeconds();
        int code = _evalCachedBin((long)entry.Hash, contextPtr, contextLen, now);
        if (code != BinaryResult.CacheMiss)
            return BinaryResult.Decode(code, entry.Table, _readMessage ??= ReadBinaryMessage);

        code = CompileEntry(entry, contextPtr, contextLen, now, limit, out compiled);
        return BinaryResult.Decode(code, entry.Table, _readMessage ??= ReadBinaryMessage);
    }

    /// <summary>
    /// Compiles a flag the cache misses (eval_compile_bin) and evaluates it: its binary result code,
    /// and whether the cache gained the flag (<paramref name="compiled"/>).
    /// </summary>
    private int CompileEntry(CompiledFlagEntry entry, int contextPtr, int contextLen, long now, CacheLimits limit, out bool compiled)
    {
        int flagPtr = _alloc(entry.Payload.Length);
        WriteBytes(flagPtr, entry.Payload);
        int code;
        Compiles++;
        try
        {
            code = _evalCompileBin!((long)entry.Hash, flagPtr, entry.Payload.Length, contextPtr, contextLen, now);
        }
        finally
        {
            _dealloc(flagPtr, entry.Payload.Length);
        }
        if (code >= 0 && ((code >> 27) & 0x7) != 0)
        {
            // An error result: the payload may not have compiled (nothing cached). Rare; ask the
            // module rather than guess (as Go's compileBin).
            int n = _cacheLen!();
            compiled = n > _cacheCount;
            _cacheCount = n;
        }
        else
        {
            compiled = true;
            _cacheCount++;
        }
        if (limit.Bytes > 0)
            _cacheByteCount = (uint)_cacheBytes!();
        return code;
    }

    /// <summary>How many eval_compile_bin calls this instance made (tests).</summary>
    internal long Compiles { get; private set; }

    /// <summary>How many flags this instance counts in its compile cache (tests: matches <see cref="CompileCacheCount"/>).</summary>
    internal int CountedCacheFlags => _cacheCount;

    /// <summary>
    /// A batch's miss: clears the cache first when <paramref name="limit"/> is reached,
    /// compiles the flag against the batch's context (still in the context buffer) and returns its
    /// code, to be decoded with <see cref="DecodeCompiled"/>.
    /// </summary>
    internal int CompileMiss(CompiledFlagEntry entry, in BatchOutput batch, ForgetLog log, CacheLimits limit, out bool compiled)
    {
        if (limit.Reached(_cacheCount, _cacheByteCount))
            ClearCache(log);
        return CompileEntry(entry, batch.ContextPtr, batch.ContextLen, batch.Now, limit, out compiled);
    }

    /// <summary>Decodes the code of <see cref="CompileMiss"/> (its message, if any, is read from the module).</summary>
    internal EvaluationResult DecodeCompiled(int code, FlagTableEntry table) =>
        BinaryResult.Decode(code, table, _readMessage ??= ReadBinaryMessage);

    /// <summary>The decoded output of a batch call (see "Batch evaluation" in ARCHITECTURE.md).</summary>
    internal readonly struct BatchOutput
    {
        internal int Status { get; init; }
        internal int[] Codes { get; init; }
        /// <summary>The message of each code with the message bit (null for the others); null when there is none.</summary>
        internal string?[]? Messages { get; init; }
        internal int ContextPtr { get; init; }
        internal int ContextLen { get; init; }
        internal long Now { get; init; }
    }

    /// <summary>The module's status word of a batch whose context it read and parsed.</summary>
    internal const int BatchOk = 0;

    /// <summary>
    /// Evaluates a batch with one export call: the ids (little-endian u64 hashes in compile-cache
    /// mode, u32 flag indices otherwise) against one context. The module-owned output is decoded
    /// into managed arrays before anything else runs in the module (a compile may grow its
    /// memory). In compile-cache mode the cache is cleared first when it is stale or full.
    /// </summary>
    internal BatchOutput CallBatch(bool cached, ReadOnlySpan<byte> ids, int count, ReadOnlySpan<byte> context, ForgetLog log, CacheLimits limit)
    {
        var export = cached ? _evalCachedBatchBin : _evaluateByIndexBatchBin;
        if (export == null)
            throw new EvaluatorException("batch exports not available");
        if (cached)
            TidyCache(log, limit);

        var (contextPtr, contextLen) = WriteContext(context);
        int idsPtr = WriteBatchIds(ids);
        long now = NowSeconds();
        long packed = export(idsPtr, ids.Length, contextPtr, contextLen, now);
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        var view = _memory.GetSpan(ptr, len);
        if (view.Length < 4 + 4 * count)
            throw new EvaluatorException($"batch output of {view.Length} bytes is unreadable");
        int status = (int)BinaryPrimitives.ReadUInt32LittleEndian(view);
        var codes = new int[count];
        string?[]? messages = null;
        if (status == BatchOk)
        {
            var rest = view[(4 + 4 * count)..];
            for (int i = 0; i < count; i++)
            {
                int code = (int)BinaryPrimitives.ReadUInt32LittleEndian(view[(4 + 4 * i)..]);
                codes[i] = code;
                if ((code & BinaryResult.HasMessage) == 0)
                    continue;
                if (rest.Length < 4)
                    throw new EvaluatorException("batch output is truncated");
                uint n = BinaryPrimitives.ReadUInt32LittleEndian(rest);
                if ((ulong)rest.Length - 4 < n)
                    throw new EvaluatorException("batch output is truncated");
                messages ??= new string?[count];
                messages[i] = Encoding.UTF8.GetString(rest.Slice(4, (int)n));
                rest = rest[(4 + (int)n)..];
            }
        }
        return new BatchOutput { Status = status, Codes = codes, Messages = messages, ContextPtr = contextPtr, ContextLen = contextLen, Now = now };
    }

    private int WriteBatchIds(ReadOnlySpan<byte> ids)
    {
        if (ids.Length > _batchCap)
        {
            int size = Math.Max(Math.Max(ids.Length, 2 * _batchCap), 1024);
            if (_batchCap > 0)
            {
                _dealloc(_batchPtr, _batchCap);
                _batchPtr = 0;
                _batchCap = 0;
            }
            int ptr = _alloc(size);
            if (ptr == 0)
                throw new EvaluatorException($"alloc of {size} bytes failed");
            _batchPtr = ptr;
            _batchCap = size;
        }
        ids.CopyTo(_memory.GetSpan(_batchPtr, ids.Length));
        return _batchPtr;
    }

    /// <summary>
    /// Gets the compile cache ready for one more flag (as Go's <c>tidyCache</c>): clears it when it is
    /// at <paramref name="limit"/>, and otherwise drops the hashes the updates logged since
    /// this instance last looked, and the ones it compiled from a replaced snapshot (see
    /// <see cref="NoteStale"/>). Entries are content-addressed, so every other compiled flag stays
    /// valid across updates.
    /// </summary>
    internal void TidyCache(ForgetLog log, CacheLimits limit)
    {
        if (limit.Reached(_cacheCount, _cacheByteCount))
        {
            ClearCache(log);
            return;
        }
        ulong latest = log.Epoch;
        if (_cacheCount == 0)
        {
            // Nothing compiled: nothing to forget.
            _forgotEpoch = latest;
            _staleCompiled.Clear();
            return;
        }
        ulong epoch = _forgotEpoch;
        ulong[] logged = Array.Empty<ulong>();
        if (epoch != latest)
        {
            bool all;
            (logged, epoch, all) = log.Since(_forgotEpoch);
            if (all)
            {
                // The log no longer reaches back to this instance.
                ClearCache(log);
                return;
            }
        }
        int n = logged.Length + _staleCompiled.Count;
        if (n > _cacheCount)
        {
            // More hashes than the cache has flags: dropping everything is cheaper.
            ClearCache(log);
            return;
        }
        if (n > 0)
        {
            // Through the context buffer, in chunks: no allocation in the module, so catching up
            // never grows its memory.
            int chunk = ContextBufferSize / 8;
            for (int i = 0; i < n; i += chunk)
            {
                int m = Math.Min(chunk, n - i);
                var buf = _memory.GetSpan(ContextBufferPtr, 8 * m);
                for (int j = 0; j < m; j++)
                {
                    int k = i + j;
                    ulong hash = k < logged.Length ? logged[k] : _staleCompiled[k - logged.Length];
                    BinaryPrimitives.WriteUInt64LittleEndian(buf[(8 * j)..], hash);
                }
                int dropped = _forgetCached!(ContextBufferPtr, 8 * m);
                _cacheCount = Math.Max(0, _cacheCount - dropped);
            }
            if (limit.Bytes > 0)
                _cacheByteCount = (uint)_cacheBytes!();
        }
        _staleCompiled.Clear();
        _forgotEpoch = epoch;
    }

    /// <summary>Drops the whole compile cache; it then holds nothing the log names.</summary>
    private void ClearCache(ForgetLog log)
    {
        ulong epoch = log.Epoch; // before the clear: the cleared cache holds nothing older
        _clearCache!();
        _cacheCount = 0;
        _cacheByteCount = 0;
        _forgotEpoch = epoch;
        _staleCompiled.Clear();
    }

    /// <summary>
    /// Records a hash this instance compiled from a snapshot an update has replaced meanwhile, and
    /// that the update may have logged (and this instance applied) before the compile: it is
    /// dropped on the next <see cref="TidyCache"/>.
    /// </summary>
    internal void NoteStale(ulong hash) => _staleCompiled.Add(hash);

    /// <summary>The hashes noted with <see cref="NoteStale"/> and not dropped yet (tests).</summary>
    internal IReadOnlyList<ulong> StaleCompiled => _staleCompiled;

    /// <summary>Number of flags compiled in this instance's cache (0 outside compile-cache mode).</summary>
    internal int CompileCacheCount => _cacheLen?.Invoke() ?? 0;

    /// <summary>Estimated compiled bytes of this instance's cache (0 outside compile-cache mode; tests).</summary>
    internal long CompileCacheByteCount =>
        (_cacheBytes ?? _instance.GetFunction<int>("cache_bytes")) is { } fn ? (uint)fn() : 0;

    /// <summary>
    /// Copies the serialized context into the instance's context buffer, growing it first when
    /// the context does not fit. An empty context is passed as (0, 0). Throws, before writing
    /// anything, when it exceeds <see cref="MaxContextSize"/>.
    /// </summary>
    private (int Ptr, int Len) WriteContext(ReadOnlySpan<byte> context)
    {
        if (context.Length == 0)
            return (0, 0);
        if (context.Length > MaxContextSize)
            throw new ContextException($"Context size {context.Length} bytes exceeds the maximum of {MaxContextSize} bytes");
        if (context.Length > ContextBufferSize)
            GrowContextBuffer(context.Length);
        context.CopyTo(_memory.GetSpan(ContextBufferPtr, context.Length));
        return (ContextBufferPtr, context.Length);
    }

    /// <summary>
    /// Replaces the context buffer with one of at least <paramref name="needed"/> bytes (doubling,
    /// at most <see cref="MaxContextSize"/>). The instance keeps it: its memory would not shrink
    /// after a temporary buffer either.
    /// </summary>
    private void GrowContextBuffer(int needed)
    {
        int size = Math.Min(Math.Max(needed, 2 * ContextBufferSize), MaxContextSize);
        int ptr = _alloc(size);
        if (ptr == 0)
            throw new EvaluatorException($"Failed to grow the context buffer to {size} bytes");
        _dealloc(ContextBufferPtr, ContextBufferSize);
        ContextBufferPtr = ptr;
        ContextBufferSize = size;
    }

    private void WriteBytes(int ptr, byte[] data)
    {
        var span = _memory.GetSpan(ptr, data.Length);
        data.AsSpan().CopyTo(span);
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

    /// <summary>
    /// Drops the instance with its store and memory. Nothing is called in the guest, so this is
    /// safe after a trap.
    /// </summary>
    public void Dispose()
    {
        if (Disposed)
            return;
        Disposed = true;
        _store.Dispose();
    }
}

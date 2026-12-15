using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Evaluates feature flags using a pool of flagd-evaluator WASM instances.
/// Thread-safe for concurrent use. Pre-evaluated (static/disabled) flags are
/// served lock-free via volatile cache. Targeting flags evaluate in parallel
/// up to the pool's current size, which grows to PoolMax under contention.
/// <para>
/// By default (<see cref="FlagEvaluatorOptions.UseCompileCache"/>) the host keeps the flag state
/// ("cold storage") and WASM instances compile flags on first use; see <c>FlagEvaluator.CompileCache.cs</c>.
/// With <c>UseCompileCache = false</c> (stateful mode) every instance holds the parsed flag state.
/// </para>
/// </summary>
public sealed partial class FlagEvaluator : IDisposable
{
    private readonly WasmRuntime _runtime;
    private readonly InstancePool _pool;
    private readonly ValidationMode _validationMode;
    private readonly bool _compileCache;
    private readonly CacheLimits _compileCacheLimit;
    private readonly bool _spawnedOnly;
    private readonly object _updateLock = new();
    // The memory update loaders are spawned from (see LoaderBase); under _updateLock.
    private Snapshot? _loaderBase;
    private int _disposed;
    // In-flight calls plus one reference held by the owner until Dispose. The last one out frees the pool and runtime.
    private int _active = 1;
    private int _freed;

    // Host-side caches — swapped atomically on UpdateState
    private volatile CacheSnapshot _cache;

    /// <summary>The current host-side caches (diagnostics and tests).</summary>
    internal CacheSnapshot Cache => _cache;

    // Generation counter — incremented on each UpdateState
    private ulong _generation;

    // Stateful mode, under _updateLock (#330): the reuse token record of each flag of the current
    // generation, by index (empty: the next update loads whole), and the image size (pages) and
    // flag count of the last whole load, which bound an incremental load's memory (PageLimit).
    private byte[] _tokens = Array.Empty<byte>();
    private long _wholePages;
    private int _wholeFlags;
    private long _incrementalLoads;
    private long _incrementalErrors;

    /// <summary>
    /// Stateful mode: updates that loaded only the changed flags (#330), and attempts that failed
    /// with an error (each then loaded the whole configuration), with the last error. Refusals
    /// (most flags or a top-level member changed) are not errors. Tests and diagnostics.
    /// </summary>
    internal (long Loads, long Errors, string? LastError) IncrementalStats =>
        (Interlocked.Read(ref _incrementalLoads), Interlocked.Read(ref _incrementalErrors), _lastIncrementalError);

    private volatile string? _lastIncrementalError;

    private long _publishErrors;
    private volatile string? _lastPublishError;

    /// <summary>
    /// Pool housekeeping failures after an update was published (spawning instances for the
    /// retired ones), with the last error. The update succeeded; the slots are refilled on
    /// demand, where a persistent failure surfaces. Tests and diagnostics.
    /// </summary>
    internal (long Errors, string? LastError) PublishStats =>
        (Interlocked.Read(ref _publishErrors), _lastPublishError);

    /// <summary>Tests only: run before every spawn the pool makes (not the update's loaders).</summary>
    internal Action? PoolSpawnFault { get; set; }

    private WasmInstance PoolSpawn(Snapshot snapshot)
    {
        PoolSpawnFault?.Invoke();
        return Spawn(snapshot);
    }

    /// <summary>
    /// Tests only: run in an incremental update after the module loaded the changed flags and
    /// before the response is merged; an exception it throws is a failed incremental attempt.
    /// </summary>
    internal Action? IncrementalFault { get; set; }

    /// <summary>Tests only: the next update loads the whole configuration (the generation keeps no tokens).</summary>
    internal void WholeOnly()
    {
        lock (_updateLock)
            _tokens = Array.Empty<byte>();
    }

    /// <summary>Tests only: the last whole load's image size, which bounds an incremental load's (pages).</summary>
    internal long WholePages
    {
        get { lock (_updateLock) return _wholePages; }
        set { lock (_updateLock) _wholePages = value; }
    }

    /// <summary>
    /// Live WASM instances in the pool, checked out ones included: between
    /// <see cref="FlagEvaluatorOptions.PoolMin"/> and <see cref="FlagEvaluatorOptions.PoolMax"/>,
    /// except while a replacement is being spawned and after a replacement failed to spawn.
    /// </summary>
    internal int PoolCount => _pool.Count;

    /// <summary>Tests only: the pool.</summary>
    internal InstancePool Pool => _pool;

    /// <summary>Tests only: called with every result rebuilt from a binary result code.</summary>
    internal Action<EvaluationResult>? BinaryResultObserver { get; set; }

    /// <summary>Tests only: called with the instance just before a targeting evaluation calls into it.</summary>
    internal Action<WasmInstance>? BeforeEvaluate { get; set; }

    private EvaluationResult Observed(EvaluationResult result)
    {
        BinaryResultObserver?.Invoke(result);
        return result;
    }

    /// <summary>
    /// Creates a new flag evaluator with the given options.
    /// </summary>
    public FlagEvaluator(FlagEvaluatorOptions? options = null)
    {
        var opts = options ?? new FlagEvaluatorOptions();
        _validationMode = opts.ValidationMode;
        _warningHandler = opts.ValidationWarningHandler ?? WriteWarnings;
        _compileCache = opts.UseCompileCache;
        _compileCacheLimit = new CacheLimits(Math.Max(0, opts.CompileCacheLimit), Math.Max(0, opts.CompileCacheBytes));
        _spawnedOnly = opts.SpawnedInstancesOnly;

        // Strict: the validator module compiles concurrently with the evaluator module and its setup.
        _runtime = new WasmRuntime(_validationMode);
        _cache = new CacheSnapshot();

        InstancePool? pool = null;
        try
        {
            // Generation 0: one instance runs setup; its memory is the snapshot every other copies.
            var first = WasmInstance.Create(_runtime, _compileCache, _compileCacheLimit.Bytes > 0);
            var snapshot = first.CaptureSnapshot(0, _cache);
            if (_spawnedOnly)
            {
                first.Dispose();
                first = null;
            }
            pool = new InstancePool(snapshot, PoolSpawn, opts.PoolMin, opts.PoolMax, opts.IdleTimeout,
                first, opts.GrowAfter, opts.Clock);
            // Strict: a validator module that fails to compile (or lacks an export) fails construction.
            _runtime.AwaitValidator();
        }
        catch
        {
            pool?.Dispose();
            _runtime.Dispose();
            throw;
        }
        _pool = pool;
    }

    private WasmInstance Spawn(Snapshot snapshot) =>
        WasmInstance.Spawn(_runtime, snapshot, _compileCache, _compileCacheLimit.Bytes > 0);

    /// <summary>The result of a call whose instance trapped: the instance is retired.</summary>
    private static EvaluationResult Trapped(Exception e) => new()
    {
        Reason = "ERROR",
        ErrorCode = "GENERAL",
        ErrorMessage = $"WASM instance trapped: {e.Message}",
    };

    /// <summary>
    /// The result of a call that failed without a trap (an oversized context, a binary result
    /// that doesn't fit the variant table): the instance is intact and goes back to the pool.
    /// </summary>
    private static EvaluationResult InvalidContext(string message) => new()
    {
        Reason = "ERROR",
        ErrorCode = "INVALID_CONTEXT",
        ErrorMessage = message,
    };

    /// <summary>Registers an in-flight call; throws once disposed. Pair with <see cref="Exit"/>.</summary>
    private void Enter()
    {
        Interlocked.Increment(ref _active);
        if (Volatile.Read(ref _disposed) != 0)
        {
            Exit();
            throw new ObjectDisposedException(nameof(FlagEvaluator));
        }
    }

    private void Exit()
    {
        if (Interlocked.Decrement(ref _active) == 0)
            Free();
    }

    private void Free()
    {
        if (Interlocked.Exchange(ref _freed, 1) != 0)
            return;
        try { _pool.Dispose(); }
        finally { _runtime.Dispose(); }
    }

    private static EvaluationResult Failed(string message) => new()
    {
        Reason = "ERROR",
        ErrorCode = "GENERAL",
        ErrorMessage = $"Evaluation failed: {message}",
    };

    /// <summary>
    /// Loads a new flag configuration. One instance, spawned from the loader base (set up, with an
    /// empty configuration loaded), loads it. In <see cref="ValidationMode.Strict"/> what it
    /// loaded is then validated, on a validator-module instance, and rejected (with the validator's
    /// <c>{"valid":false,"errors":[…]}</c> JSON as the error) when invalid. On success the loader's
    /// memory becomes the snapshot of a new generation, which the pool serves from then on, and
    /// instances of the old one are retired. On failure the current generation keeps serving.
    /// The changed flags are those added, removed, or with a different definition hash than in
    /// the configuration that was serving.
    /// <para>
    /// With <see cref="ValidationMode.Permissive"/> the configuration loads without schema
    /// validation and is validated in the background afterwards (see
    /// <see cref="FlagEvaluatorOptions.ValidationWarningHandler"/>); with
    /// <see cref="ValidationMode.Off"/> it is not validated at all.
    /// </para>
    /// <para>
    /// Stateful mode, once a configuration is loaded: only the flags that changed are loaded, in
    /// an instance spawned from the current generation's snapshot, which holds the others (#330).
    /// When that is not possible (most flags or a top-level member changed, a rejection, the
    /// instance's memory would exceed the last whole load's), the whole configuration is loaded
    /// as above. The result is the same either way.
    /// </para>
    /// </summary>
    public UpdateStateResult UpdateState(string configJson)
    {
        ArgumentNullException.ThrowIfNull(configJson);
        Enter();
        try
        {
            // The update lock is reentrant: held across the queueing, so validations are queued
            // in the order the updates were applied.
            lock (_updateLock)
            {
                var result = UpdateStateCore(configJson);
                if (result.Success && _validationMode == ValidationMode.Permissive)
                    QueueValidation(configJson);
                return result;
            }
        }
        finally
        {
            Exit();
        }
    }

    private UpdateStateResult UpdateStateCore(string configJson)
    {
        if (_compileCache)
            return UpdateStateCached(configJson);

        lock (_updateLock)
        {
            WasmInstance? loader = null;
            try
            {
                LoadedConfig loaded;
                try
                {
                    var loaderBase = LoaderBase();
                    if (_cache.Loaded && _tokens.Length > 0)
                    {
                        var incremental = UpdateIncremental(configJson, loaderBase);
                        if (incremental != null)
                            return incremental;
                    }
                    loader = Spawn(loaderBase);
                    loaded = loader.CallLoadFlags(configJson);
                    if (!loaded.Response.Success)
                        return new UpdateStateResult { Success = false, Error = loaded.Response.Error };
                    // Strict (#362): the whole configuration, after the core accepted it and before
                    // anything of it is published; a rejection disposes the loader.
                    var rejection = StrictValidate(configJson, null);
                    if (rejection != null)
                        return rejection;
                }
                catch (Wasmtime.WasmtimeException e)
                {
                    return new UpdateStateResult { Success = false, Error = $"WASM instance trapped: {e.Message}" };
                }
                catch (Exception e) when (e is EvaluatorException or JsonException or KeyNotFoundException or InvalidOperationException)
                {
                    return new UpdateStateResult { Success = false, Error = $"load_flags failed: {e.Message}" };
                }

                var changed = LoadedConfig.ChangedFlags(_cache.Hashes, loaded.Hashes);
                var gen = ++_generation;
                var cache = CacheSnapshot.Build(loaded.Response, gen, loaded.Table, loaded.Hashes);
                var tokens = loaded.WholeTokens();
                var snapshot = loader.CaptureSnapshot(gen, cache);
                var joining = loader;
                loader = null;
                _tokens = tokens;
                _wholePages = snapshot.Pages;
                _wholeFlags = loaded.Table.Length;
                Publish(snapshot, cache, joining);
                return new UpdateStateResult { Success = true, ChangedFlags = changed };
            }
            finally
            {
                loader?.Dispose();
            }
        }
    }

    /// <summary>
    /// Makes <paramref name="snapshot"/>, taken from <paramref name="loader"/>, the current
    /// generation with its host-side caches (under the update lock). The loader joins the pool
    /// unless only spawned instances serve.
    /// </summary>
    private void Publish(Snapshot snapshot, CacheSnapshot cache, WasmInstance loader)
    {
        WasmInstance? joining = loader;
        if (_spawnedOnly)
        {
            loader.Dispose();
            joining = null;
        }
        try
        {
            _pool.Publish(snapshot, joining);
        }
        catch (Exception e) when (e is not OutOfMemoryException)
        {
            // The pool serves the snapshot from its first step on; what can fail after it is the
            // housekeeping (spawning instances for the retired ones), whose slots are released
            // and refilled on demand, where a persistent failure surfaces. The update is
            // published: it must not be reported as failed, but the failure is recorded.
            Interlocked.Increment(ref _publishErrors);
            _lastPublishError = e.Message;
        }
        finally
        {
            _cache = cache;
        }
    }

    /// <summary>
    /// Loads only the flags that changed since the current generation (#330), in an instance
    /// spawned from its snapshot, which holds its flags, and publishes the result; or returns null,
    /// with the current generation serving, when it does not: the module would refuse (asked first,
    /// in a throwaway instance spawned from <paramref name="loaderBase"/>, so an update that loads
    /// whole copies no snapshot for nothing; not in the whole load's instance, whose memory would
    /// keep the question's garbage), the module refuses (a rejection: the whole load reports it),
    /// the instance's memory is over <see cref="PageLimit"/>, or anything failed (counted in
    /// <see cref="IncrementalStats"/>). The caller then loads the whole configuration. A load that
    /// <see cref="ValidationMode.Strict"/> rejects returns the rejection (a failed result), with
    /// the current generation serving: it is not loaded whole.
    /// </summary>
    private UpdateStateResult? UpdateIncremental(string configJson, Snapshot loaderBase)
    {
        WasmInstance? loader = null;
        WasmInstance publishing;
        Snapshot snapshot;
        CacheSnapshot cache;
        string[] changed;
        try
        {
            using (var probe = Spawn(loaderBase))
            {
                if (!probe.CallLoadFlagsSincePossible(configJson, _tokens))
                    return null;
            }
            var cur = _cache;
            loader = Spawn(_pool.Current);
            var loaded = loader.CallLoadFlagsSince(configJson, _tokens);
            IncrementalFault?.Invoke();
            if (!loaded.Response.Success || !loaded.Incremental)
                return null;
            // Checked before the memory is copied.
            if (loader.MemoryPages > PageLimit(loaded.Count))
                return null;
            // Strict (#362): the changed flags only (the kept ones passed this validation when
            // they were loaded), before the memory is copied. A rejection is returned as the
            // update's result, not loaded whole; the current generation and its tokens stay.
            var rejection = StrictValidate(configJson, loaded.Reduced);
            if (rejection != null)
                return rejection;
            var gen = _generation + 1;
            byte[] tokens;
            (cache, tokens) = loaded.Merge(cur, _tokens, gen);
            changed = LoadedConfig.ChangedFlags(cur.Hashes, cache.Hashes!);
            snapshot = loader.CaptureSnapshot(gen, cache);
            _generation = gen;
            _tokens = tokens;
            publishing = loader;
            loader = null;
        }
        catch (Exception e) when (e is not OutOfMemoryException)
        {
            // Not a refusal: a failure the whole load recovers from (a trap, a response that does
            // not decode or merge, whatever its exception), but which would otherwise only show
            // as slower updates.
            Interlocked.Increment(ref _incrementalErrors);
            _lastIncrementalError = e.Message;
            return null;
        }
        finally
        {
            // Every path but the publish below drops the loader.
            loader?.Dispose();
        }
        Publish(snapshot, cache, publishing);
        Interlocked.Increment(ref _incrementalLoads);
        return new UpdateStateResult { Success = true, ChangedFlags = changed };
    }

    /// <summary>
    /// The most pages an incremental load to <paramref name="count"/> flags may leave (0: load
    /// whole), as Go's <c>pageLimit</c>. WASM memory never shrinks, so a load that removes flags
    /// keeps the copied snapshot's size: below 3/4 of the last whole load's flag count the update
    /// loads whole, and otherwise the limit is that load's image, scaled up above the loader
    /// base (which every load starts from) for flags added since. A generation so holds at most
    /// the image of a whole load of 4/3 of its flags.
    /// </summary>
    private long PageLimit(int count)
    {
        if (4L * count < 3L * _wholeFlags)
            return 0;
        long @base = _loaderBase?.Pages ?? 0;
        if (count <= _wholeFlags || _wholeFlags <= 0 || _wholePages <= @base)
            return _wholePages;
        double per = (double)(_wholePages - @base) / _wholeFlags;
        return @base + (long)Math.Ceiling(per * count);
    }

    /// <summary>
    /// The memory every update's loader is spawned from: a set-up instance that has loaded an
    /// empty configuration, so the module's one-time work is done in it while no configuration is
    /// in it (a generation's memory holds its own load only). Made on the first update, under the
    /// update lock, from the pool's snapshot, which is the setup memory until then.
    /// </summary>
    private Snapshot LoaderBase()
    {
        if (_loaderBase != null)
            return _loaderBase;
        var inst = Spawn(_pool.Current);
        try
        {
            var warmUp = inst.CallLoadFlags(EmptyConfig);
            if (!warmUp.Response.Success)
                throw new EvaluatorException($"Loading an empty configuration failed: {warmUp.Response.Error}");
            return _loaderBase = inst.CaptureSnapshot(0, new CacheSnapshot());
        }
        finally
        {
            inst.Dispose();
        }
    }

    /// <summary>
    /// Returns the flag-set metadata of the current configuration, without <c>$</c>-prefixed keys:
    /// a read-only dictionary, never null (empty before the first successful UpdateState), and
    /// replaced only by a successful UpdateState.
    /// </summary>
    public IReadOnlyDictionary<string, JsonElement> GetFlagSetMetadata() => _cache.FlagSetMetadata;

    /// <summary>
    /// Evaluates a flag and returns the full result. The result is the caller's: it and its
    /// metadata may be modified without affecting later evaluations.
    /// </summary>
    public EvaluationResult EvaluateFlag(string flagKey, Dictionary<string, object?>? context = null)
    {
        var result = Evaluate(flagKey, context, out var shared);
        // Answered from the snapshot: hand out a copy, never the cached result.
        return shared ? result.Copy() : result;
    }

    /// <summary>
    /// Evaluates a flag. A static or disabled flag is answered with the snapshot's cached result,
    /// which is shared and read-only (<paramref name="shared"/>): callers that hand the result
    /// out copy it. Every other result is the caller's.
    /// </summary>
    private EvaluationResult Evaluate(string flagKey, Dictionary<string, object?>? context, out bool shared)
    {
        shared = false;
        ArgumentNullException.ThrowIfNull(flagKey);
        Enter();
        try
        {
            return EvaluateCore(flagKey, context, out shared);
        }
        finally
        {
            Exit();
        }
    }

    private EvaluationResult EvaluateCore(string flagKey, Dictionary<string, object?>? context, out bool shared)
    {
        shared = false;

        // Load cache snapshot (volatile read, lock-free)
        var snap = _cache;

        // Fast path: pre-evaluated cache hit (static/disabled flags)
        if (snap.PreEvaluated.TryGetValue(flagKey, out var cached))
        {
            shared = true;
            return cached;
        }

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.CacheFlags != null)
            return EvaluateCached(snap, flagKey, context);

        // Every flag of the configuration has an index: unknown flags are answered here.
        if (!snap.FlagIndices.ContainsKey(flagKey))
            return FlagNotFound(snap, flagKey);

        var call = new EvaluateCall(this, snap, flagKey, context);
        var result = RunOnPooledInstance(ref call);
        shared = call.Shared;
        return result;
    }

    /// <summary>
    /// The body of an evaluation that runs on a checked-out pool instance. <c>context</c> is the
    /// serialized context when the caller produced it before the take, else empty.
    /// </summary>
    private interface IPooledCall
    {
        EvaluationResult Run(WasmInstance inst, ReadOnlySpan<byte> context);
    }

    /// <summary>
    /// Takes an instance, runs the call on it and returns the instance, mapping failures to ERROR
    /// results (the exception contract: nothing is thrown). A struct-generic call avoids a
    /// delegate allocation per evaluation.
    /// </summary>
    private EvaluationResult RunOnPooledInstance<TCall>(ref TCall call, ReadOnlySpan<byte> context = default) where TCall : struct, IPooledCall
    {
        WasmInstance? inst;
        try
        {
            inst = _pool.Take();
        }
        catch (Exception e) when (e is not ObjectDisposedException)
        {
            return Failed($"No instance available: {e.Message}");
        }
        try
        {
            return call.Run(inst, context);
        }
        catch (Wasmtime.WasmtimeException e)
        {
            // A trap may leave the memory mid-operation: never pool the instance again.
            _pool.Retire(inst);
            inst = null;
            return Trapped(e);
        }
        catch (ContextException e)
        {
            return InvalidContext(e.Message);
        }
        catch (EvaluatorException e)
        {
            // Not a trap: the instance is intact and goes back to the pool in the finally block.
            return Failed(e.Message);
        }
        catch (Exception e) when (e is not ObjectDisposedException)
        {
            // An unexpected failure may leave the instance mid-operation: retire it, never pool it again.
            _pool.Retire(inst);
            inst = null;
            return Failed(e.Message);
        }
        finally
        {
            if (inst != null)
                _pool.Return(inst);
        }
    }

    private struct EvaluateCall : IPooledCall
    {
        private readonly FlagEvaluator _owner;
        private CacheSnapshot _snap;
        private readonly string _flagKey;
        private readonly Dictionary<string, object?>? _context;

        /// <summary>The result is the snapshot's cached one: shared and read-only.</summary>
        internal bool Shared { get; private set; }

        internal EvaluateCall(FlagEvaluator owner, CacheSnapshot snap, string flagKey, Dictionary<string, object?>? context)
        {
            _owner = owner;
            _snap = snap;
            _flagKey = flagKey;
            _context = context;
        }

        public EvaluationResult Run(WasmInstance inst, ReadOnlySpan<byte> _)
        {
            var snap = _snap;
            var flagKey = _flagKey;
            // Evaluate with the host state of the instance's own generation: when an UpdateState
            // completed between the cache read and the take, that is the newer one (or, for an
            // instance taken just before, the older one), never a mix.
            var own = (CacheSnapshot)inst.Origin!.State!;
            if (own != snap)
            {
                snap = own;
                // Re-check pre-eval cache — flag may now be static, or gone
                if (snap.PreEvaluated.TryGetValue(flagKey, out var cached))
                {
                    Shared = true;
                    return cached;
                }
                if (!snap.FlagIndices.ContainsKey(flagKey))
                    return FlagNotFound(snap, flagKey);
            }

            snap.ContextFilters.TryGetValue(flagKey, out var filter);
            var contextBytes = SerializeContext(filter, _context);

            var flagIndex = snap.FlagIndices[flagKey];
            var table = snap.VariantTable;
            if (flagIndex >= table.Length)
                return Failed($"Flag index {flagIndex} of '{flagKey}' is not in the variant table");
            _owner.BeforeEvaluate?.Invoke(inst);
            return _owner.Observed(inst.CallEvaluateByIndexBinary(flagIndex, contextBytes, table[flagIndex]));
        }
    }

    /// <summary>
    /// The core's result for a flag the configuration doesn't have: reason ERROR, error code
    /// FLAG_NOT_FOUND, with the
    /// flag-set metadata (without <c>$</c> keys), or, before the first configuration, its error for
    /// an evaluation without state.
    /// </summary>
    private static EvaluationResult FlagNotFound(CacheSnapshot snap, string flagKey)
    {
        if (!snap.Loaded)
        {
            return new EvaluationResult
            {
                Reason = "ERROR",
                ErrorCode = "FLAG_NOT_FOUND",
                ErrorMessage = "Flag state not initialized. Load a flag configuration first.",
            };
        }
        return new EvaluationResult
        {
            Reason = "ERROR",
            ErrorCode = "FLAG_NOT_FOUND",
            ErrorMessage = $"Flag '{flagKey}' not found in configuration",
            FlagMetadata = snap.NotFoundMetadata != null
                ? new Dictionary<string, JsonElement>(snap.NotFoundMetadata)
                : new Dictionary<string, JsonElement>(),
        };
    }

    /// <summary>
    /// Serializes the context: filtered to the flag's required keys when known, else in full. An
    /// empty context is sent as none. The module adds <c>$flagd</c>. The span points into a per-thread buffer, valid until the next
    /// serialization on this thread.
    /// </summary>
    private static ReadOnlySpan<byte> SerializeContext(ContextFilter? filter, Dictionary<string, object?>? context)
    {
        if (context == null || context.Count == 0)
            return ReadOnlySpan<byte>.Empty;
        try
        {
            return filter != null
                ? ContextSerializer.SerializeFiltered(context, filter)
                : ContextSerializer.SerializeFull(context);
        }
        catch (Exception e) when (e is not OutOfMemoryException)
        {
            // Cycles, unsupported types, throwing getters or converters: the caller's data, not a programming error of the engine.
            // Any exception maps here, so the cached path (which serializes before the take) never throws either.
            throw new ContextException($"The context cannot be serialized: {e.Message}");
        }
    }

    /// <summary>Evaluates a boolean flag and returns its details.</summary>
    public EvaluationResult<bool> EvaluateBoolean(string flagKey, Dictionary<string, object?>? context, bool defaultValue) =>
        Typed(flagKey, context, defaultValue, "boolean", static (JsonElement v, out bool value) =>
        {
            value = v.ValueKind == JsonValueKind.True;
            return v.ValueKind is JsonValueKind.True or JsonValueKind.False;
        });

    /// <summary>Evaluates a string flag and returns its details.</summary>
    public EvaluationResult<string> EvaluateString(string flagKey, Dictionary<string, object?>? context, string defaultValue) =>
        Typed(flagKey, context, defaultValue, "string", static (JsonElement v, out string value) =>
        {
            value = v.ValueKind == JsonValueKind.String ? v.GetString()! : "";
            return v.ValueKind == JsonValueKind.String;
        });

    /// <summary>
    /// Evaluates an integer flag and returns its details. An integral number inside the 32-bit
    /// range is accepted (<c>2</c> and <c>2.0</c>); anything else is a TYPE_MISMATCH.
    /// </summary>
    public EvaluationResult<int> EvaluateInteger(string flagKey, Dictionary<string, object?>? context, int defaultValue) =>
        Typed(flagKey, context, defaultValue, "integer", static (JsonElement v, out int value) =>
        {
            value = 0;
            if (v.ValueKind != JsonValueKind.Number)
                return false;
            if (v.TryGetInt32(out value))
                return true;
            // 2.0, 2e0: integral but written as a float. Never truncated.
            if (v.TryGetDouble(out var d) && d == Math.Truncate(d) && d >= int.MinValue && d <= int.MaxValue)
            {
                value = (int)d;
                return true;
            }
            return false;
        });

    /// <summary>Evaluates a float flag and returns its details. Any JSON number is accepted.</summary>
    public EvaluationResult<double> EvaluateDouble(string flagKey, Dictionary<string, object?>? context, double defaultValue) =>
        Typed(flagKey, context, defaultValue, "float", static (JsonElement v, out double value) =>
        {
            value = 0;
            return v.ValueKind == JsonValueKind.Number && v.TryGetDouble(out value);
        });

    /// <summary>
    /// Evaluates an object flag and returns its details. Only a JSON object is accepted; the value
    /// is an independent copy.
    /// </summary>
    public EvaluationResult<JsonElement> EvaluateObject(string flagKey, Dictionary<string, object?>? context, JsonElement defaultValue) =>
        Typed(flagKey, context, defaultValue, "object", static (JsonElement v, out JsonElement value) =>
        {
            value = v.ValueKind == JsonValueKind.Object ? v.Clone() : default;
            return v.ValueKind == JsonValueKind.Object;
        });

    private delegate bool Coerce<T>(JsonElement value, out T coerced);

    /// <summary>
    /// The one coercion rule (ARCHITECTURE.md, "Coercion rule"): an error result is never coerced;
    /// no value gives the default with reason DEFAULT; a value of the wrong type is a TYPE_MISMATCH
    /// with the caller's default and the flag's metadata.
    /// </summary>
    private EvaluationResult<T> Typed<T>(string flagKey, Dictionary<string, object?>? context, T defaultValue,
        string expected, Coerce<T> coerce)
    {
        var result = Evaluate(flagKey, context, out _); // read only: the metadata is copied below
        var details = new EvaluationResult<T>
        {
            Value = defaultValue,
            Variant = result.Variant,
            Reason = result.Reason,
            ErrorCode = result.ErrorCode,
            ErrorMessage = result.ErrorMessage,
        };
        if (result.RawMetadata is { Count: > 0 } meta)
            details.FlagMetadata = new Dictionary<string, JsonElement>(meta);
        if (result.IsError)
            return details;
        // A null value with a variant is a real (null) variant value: a type mismatch, as in the core.
        // The decoder reads a JSON null value as no value, so the variant tells the two apart.
        var raw = result.Value ?? default;
        if (result.Variant is null && raw.ValueKind is JsonValueKind.Undefined or JsonValueKind.Null)
        {
            // No value: the default, as a DEFAULT result with no variant. A disabled flag keeps its reason.
            if (result.Reason != "DISABLED")
                details.Reason = "DEFAULT";
            details.Variant = null;
            return details;
        }
        if (coerce(raw, out var value))
        {
            details.Value = value;
            return details;
        }
        details.Reason = "ERROR";
        details.ErrorCode = "TYPE_MISMATCH";
        details.ErrorMessage = $"Flag value has incorrect type. Expected {expected}, got {KindName(raw)}";
        details.Variant = null;
        return details;
    }

    private static string KindName(JsonElement v) => v.ValueKind switch
    {
        JsonValueKind.True or JsonValueKind.False => "boolean",
        JsonValueKind.String => "string",
        JsonValueKind.Number => v.GetRawText(),
        JsonValueKind.Array => "array",
        JsonValueKind.Object => "object",
        _ => "null",
    };

    /// <summary>
    /// Idempotent. Afterwards every evaluation and update throws <see cref="ObjectDisposedException"/>,
    /// and no validation warning is reported (a handler call already running finishes first).
    /// </summary>
    public void Dispose()
    {
        if (Interlocked.Exchange(ref _disposed, 1) != 0)
            return;
        // A disposed evaluator that is still referenced holds no loader or validator memory.
        lock (_updateLock)
            _loaderBase = null;
        lock (_validatorImageLock)
            _validatorImage = null;
        CancelValidation();
        // In-flight calls finish first; the last one out frees the pool and runtime.
        Exit();
    }
}

using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Evaluates feature flags using a pool of flagd-evaluator WASM instances.
/// Thread-safe for concurrent use. Pre-evaluated (static/disabled) flags are
/// served lock-free via volatile cache. Targeting flags evaluate in parallel
/// up to the pool size.
/// <para>
/// With <see cref="FlagEvaluatorOptions.UseCompileCache"/> the host keeps the flag state
/// ("cold storage") and WASM instances compile flags on first use; see <c>FlagEvaluator.CompileCache.cs</c>.
/// </para>
/// </summary>
public sealed partial class FlagEvaluator : IDisposable
{
    private readonly WasmRuntime _runtime;
    private readonly InstancePool _pool;
    private readonly int _poolSize;
    private readonly bool _permissiveValidation;
    private readonly bool _compileCache;
    private readonly int _compileCacheLimit;
    private readonly object _updateLock = new();

    // Host-side caches — swapped atomically on UpdateState
    private volatile CacheSnapshot _cache;

    // Generation counter — incremented on each UpdateState
    private ulong _generation;

    /// <summary>
    /// Number of WASM instances in the evaluation pool.
    /// </summary>
    public int PoolSize => _poolSize;

    /// <summary>Tests only: called with every result rebuilt from a binary result code.</summary>
    internal Action<EvaluationResult>? BinaryResultObserver { get; set; }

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
        _poolSize = Math.Max(1, opts.PoolSize);
        _permissiveValidation = opts.PermissiveValidation;
        _compileCache = opts.UseCompileCache;
        _compileCacheLimit = Math.Max(0, opts.CompileCacheLimit);

        _runtime = new WasmRuntime();
        _pool = new InstancePool();
        _cache = new CacheSnapshot();

        for (int i = 0; i < _poolSize; i++)
        {
            _pool.Return(new WasmInstance(_runtime, _permissiveValidation, _compileCache));
        }
    }

    /// <summary>
    /// Updates the flag configuration across all WASM instances.
    /// Returns information about changed flags and populates internal caches.
    /// </summary>
    public UpdateStateResult UpdateState(string configJson)
    {
        if (_compileCache)
            return UpdateStateCached(configJson);

        lock (_updateLock)
        {
            // Drain all instances from pool
            var instances = new WasmInstance[_poolSize];
            for (int i = 0; i < _poolSize; i++)
            {
                instances[i] = _pool.Take();
            }

            try
            {
                // Update first instance and capture result
                var resultJson = instances[0].CallUpdateState(configJson);
                var result = JsonSerializer.Deserialize<UpdateStateResult>(resultJson)
                    ?? throw new EvaluatorException("Failed to deserialize update_state result");

                if (!result.Success)
                {
                    return result;
                }

                // Update remaining instances in parallel
                if (instances.Length > 1)
                {
                    Parallel.For(1, instances.Length, i =>
                    {
                        instances[i].CallUpdateState(configJson);
                    });
                }

                // Increment generation and stamp all instances
                _generation++;
                var gen = _generation;

                foreach (var inst in instances)
                {
                    inst.Generation = gen;
                }

                // Build and atomically swap cache. Every instance holds the same state, so one
                // instance's variant table serves all.
                var table = instances[0].CallVariantTable();
                _cache = CacheSnapshot.Build(result, gen, table);

                return result;
            }
            finally
            {
                // Return all instances to pool
                foreach (var inst in instances)
                {
                    _pool.Return(inst);
                }
            }
        }
    }

    /// <summary>
    /// Returns the flag-set level metadata from the most recent UpdateState call.
    /// Returns null if no metadata was present or UpdateState has not been called.
    /// </summary>
    public IReadOnlyDictionary<string, object>? GetFlagSetMetadata() => _cache.FlagSetMetadata;

    /// <summary>
    /// Evaluates a flag and returns the full result.
    /// </summary>
    public EvaluationResult EvaluateFlag(string flagKey, Dictionary<string, object?>? context = null)
    {
        // Load cache snapshot (volatile read, lock-free)
        var snap = _cache;

        // Fast path: pre-evaluated cache hit (static/disabled flags)
        if (snap.PreEvaluated.TryGetValue(flagKey, out var cached))
            return cached;

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.CacheFlags != null)
            return EvaluateCached(snap, flagKey, context);

        // Every flag of the configuration has an index: unknown flags are answered here.
        if (!snap.FlagIndices.ContainsKey(flagKey))
            return FlagNotFound(snap, flagKey);

        // Acquire an instance from the pool
        var inst = _pool.Take();
        try
        {
            // Generation guard: if an UpdateState completed between cache read and pool acquire,
            // the snap has stale indices. Reload to match the instance's generation.
            if (snap.Generation != inst.Generation)
            {
                snap = _cache;
                // Re-check pre-eval cache — flag may now be static, or gone
                if (snap.PreEvaluated.TryGetValue(flagKey, out cached))
                    return cached;
                if (!snap.FlagIndices.ContainsKey(flagKey))
                    return FlagNotFound(snap, flagKey);
            }

            snap.ContextFilters.TryGetValue(flagKey, out var filter);
            var contextBytes = SerializeContext(flagKey, filter, context);

            var flagIndex = snap.FlagIndices[flagKey];
            var table = snap.VariantTable;
            if (flagIndex >= table.Length)
                throw new EvaluatorException($"Flag index {flagIndex} of '{flagKey}' is not in the variant table");
            return Observed(inst.CallEvaluateByIndexBinary(flagIndex, contextBytes, table[flagIndex]));
        }
        finally
        {
            _pool.Return(inst);
        }
    }

    /// <summary>
    /// The core's result for a flag the configuration doesn't have: FLAG_NOT_FOUND with the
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
                ErrorMessage = "Flag state not initialized. Call update_state first.",
            };
        }
        return new EvaluationResult
        {
            Reason = "FLAG_NOT_FOUND",
            ErrorCode = "FLAG_NOT_FOUND",
            ErrorMessage = $"Flag '{flagKey}' not found in configuration",
            FlagMetadata = snap.NotFoundMetadata != null
                ? new Dictionary<string, JsonElement>(snap.NotFoundMetadata)
                : null,
        };
    }

    /// <summary>
    /// Serializes the context, enriched with targetingKey and <c>$flagd</c> on the host: filtered
    /// to the flag's required keys when known, else in full. An empty context is sent as none (the
    /// module enriches it). The span points into a per-thread buffer, valid until the next
    /// serialization on this thread.
    /// </summary>
    private static ReadOnlySpan<byte> SerializeContext(string flagKey, ContextFilter? filter, Dictionary<string, object?>? context)
    {
        if (context == null || context.Count == 0)
            return ReadOnlySpan<byte>.Empty;
        if (filter != null)
            return ContextSerializer.SerializeFiltered(context, filter);
        return ContextSerializer.SerializeEnriched(context, flagKey);
    }

    /// <summary>Evaluates a boolean flag. Returns defaultValue on error or type mismatch.</summary>
    public bool EvaluateBool(string flagKey, Dictionary<string, object?>? context, bool defaultValue)
    {
        var result = EvaluateFlag(flagKey, context);
        if (result.IsError || result.Value == null)
            return defaultValue;

        if (result.Value.Value.ValueKind == JsonValueKind.True) return true;
        if (result.Value.Value.ValueKind == JsonValueKind.False) return false;
        return defaultValue;
    }

    /// <summary>Evaluates a string flag. Returns defaultValue on error or type mismatch.</summary>
    public string EvaluateString(string flagKey, Dictionary<string, object?>? context, string defaultValue)
    {
        var result = EvaluateFlag(flagKey, context);
        if (result.IsError || result.Value == null)
            return defaultValue;

        if (result.Value.Value.ValueKind == JsonValueKind.String)
            return result.Value.Value.GetString() ?? defaultValue;
        return defaultValue;
    }

    /// <summary>Evaluates an integer flag. Returns defaultValue on error or type mismatch.</summary>
    public int EvaluateInt(string flagKey, Dictionary<string, object?>? context, int defaultValue)
    {
        var result = EvaluateFlag(flagKey, context);
        if (result.IsError || result.Value == null)
            return defaultValue;

        if (result.Value.Value.ValueKind == JsonValueKind.Number
            && result.Value.Value.TryGetInt32(out var intValue))
            return intValue;
        return defaultValue;
    }

    /// <summary>Evaluates a double flag. Returns defaultValue on error or type mismatch.</summary>
    public double EvaluateDouble(string flagKey, Dictionary<string, object?>? context, double defaultValue)
    {
        var result = EvaluateFlag(flagKey, context);
        if (result.IsError || result.Value == null)
            return defaultValue;

        if (result.Value.Value.ValueKind == JsonValueKind.Number
            && result.Value.Value.TryGetDouble(out var doubleValue))
            return doubleValue;
        return defaultValue;
    }

    public void Dispose()
    {
        // Drain and dispose all instances
        for (int i = 0; i < _poolSize; i++)
        {
            if (_pool.TryTake(out var inst, TimeSpan.FromSeconds(5)))
            {
                inst.Dispose();
            }
        }
        _runtime.Dispose();
    }
}

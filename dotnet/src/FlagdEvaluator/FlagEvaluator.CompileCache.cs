using System.Text.Json;

namespace FlagdEvaluator;

// Compile-cache mode (FlagEvaluatorOptions.UseCompileCache).
//
// UpdateState validates and parses the configuration once (prepare_flags on a single instance)
// and keeps, per targeting flag, a self-contained payload and its 64-bit content hash in an
// immutable CacheSnapshot ("cold storage"), published with one volatile write. WASM instances
// hold no flag state: each compiles a flag on first use (eval_compile) and serves later calls
// from its own cache (eval_cached). Every update bumps the generation; an instance clears its
// cache lazily the next time it is used with a newer snapshot.
//
// Thread safety: evaluations read the snapshot once (lock-free) and use only that snapshot;
// cache entries are keyed by content hash, so an evaluation racing with an update yields the old
// or the new result, never a mix. Per-instance cache bookkeeping is touched only by the thread
// that has checked the instance out of the pool. Updates are serialized by _updateLock and borrow
// a single instance, so evaluations keep running on the others during an update.
public sealed partial class FlagEvaluator
{
    private UpdateStateResult UpdateStateCached(string configJson)
    {
        lock (_updateLock)
        {
            string resultJson;
            var inst = _pool.Take();
            try
            {
                resultJson = inst.CallPrepareFlags(configJson);
            }
            finally
            {
                _pool.Return(inst);
            }

            var prepared = JsonSerializer.Deserialize<PrepareResult>(resultJson)
                ?? throw new EvaluatorException("Failed to deserialize prepare_flags result");
            if (!prepared.Success)
                return new UpdateStateResult { Success = false, Error = prepared.Error };

            var hashes = prepared.Hashes ?? new Dictionary<string, string>();
            var old = _cache.Hashes ?? new Dictionary<string, string>();

            // changedFlags: added, removed, or definition hash differs.
            var changed = new List<string>();
            foreach (var (key, hash) in hashes)
            {
                if (!old.TryGetValue(key, out var prev) || prev != hash)
                    changed.Add(key);
            }
            foreach (var key in old.Keys)
            {
                if (!hashes.ContainsKey(key))
                    changed.Add(key);
            }
            changed.Sort(StringComparer.Ordinal);

            var result = new UpdateStateResult
            {
                Success = true,
                ChangedFlags = changed,
                PreEvaluated = prepared.PreEvaluated,
                RequiredContextKeys = prepared.RequiredContextKeys,
                FlagSetMetadata = prepared.FlagSetMetadata,
            };

            var cacheFlags = new Dictionary<string, CompiledFlagEntry>(prepared.CacheFlags?.Count ?? 0);
            if (prepared.CacheFlags != null)
            {
                foreach (var (key, f) in prepared.CacheFlags)
                {
                    var payload = System.Text.Encoding.UTF8.GetBytes(f.Payload);
                    cacheFlags[key] = new CompiledFlagEntry(f.Hash, payload,
                        _binaryResult ? BinaryResult.FromPayload(payload) : null);
                }
            }

            Dictionary<string, JsonElement>? notFoundMeta = null;
            if (prepared.FlagSetMetadata != null)
            {
                foreach (var (key, value) in prepared.FlagSetMetadata)
                {
                    if (key.StartsWith('$'))
                        continue;
                    notFoundMeta ??= new Dictionary<string, JsonElement>();
                    notFoundMeta[key] = value is JsonElement je ? je.Clone() : JsonSerializer.SerializeToElement(value);
                }
            }

            _generation++;
            var baseSnap = CacheSnapshot.Build(result, _generation);
            _cache = new CacheSnapshot
            {
                Generation = baseSnap.Generation,
                PreEvaluated = baseSnap.PreEvaluated,
                ContextFilters = baseSnap.ContextFilters,
                FlagIndices = baseSnap.FlagIndices,
                FlagSetMetadata = baseSnap.FlagSetMetadata,
                CacheFlags = cacheFlags,
                Hashes = hashes,
                NotFoundMetadata = notFoundMeta,
            };
            return result;
        }
    }

    private EvaluationResult EvaluateCached(CacheSnapshot snap, string flagKey, Dictionary<string, object?>? context)
    {
        // Unknown flags are answered by the host, without WASM, with the flag-set metadata.
        if (!snap.CacheFlags!.TryGetValue(flagKey, out var entry))
        {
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

        snap.ContextFilters.TryGetValue(flagKey, out var filter);
        var contextBytes = SerializeContext(filter, context);

        var inst = _pool.Take();
        try
        {
            return entry.Table != null
                ? Observed(inst.CallEvaluateCachedBinary(entry, contextBytes, snap.Generation, _compileCacheLimit))
                : inst.CallEvaluateCached(entry, contextBytes, snap.Generation, _compileCacheLimit);
        }
        finally
        {
            _pool.Return(inst);
        }
    }

    /// <summary>
    /// Total number of flags compiled across all pool instances (compile-cache mode diagnostics).
    /// Blocks evaluations while it runs.
    /// </summary>
    internal int CompileCacheCount()
    {
        var instances = DrainPool();
        try
        {
            return instances.Sum(i => i.CompileCacheCount);
        }
        finally
        {
            foreach (var inst in instances) _pool.Return(inst);
        }
    }

    /// <summary>
    /// Evaluates each flag once on every pool instance: the worst-case compile-cache fill
    /// (diagnostics and benchmarks). Blocks evaluations while it runs.
    /// </summary>
    internal void EvaluateOnEveryInstance(IEnumerable<string> flagKeys, Dictionary<string, object?>? context)
    {
        var snap = _cache;
        if (snap.CacheFlags == null)
            throw new InvalidOperationException("compile-cache mode with a loaded configuration required");
        var keys = flagKeys.ToList();
        var instances = DrainPool();
        try
        {
            foreach (var inst in instances)
            {
                foreach (var key in keys)
                {
                    if (snap.CacheFlags.TryGetValue(key, out var entry))
                        {
                        snap.ContextFilters.TryGetValue(key, out var filter);
                        inst.CallEvaluateCached(entry, SerializeContext(filter, context), snap.Generation, _compileCacheLimit);
                    }
                }
            }
        }
        finally
        {
            foreach (var inst in instances) _pool.Return(inst);
        }
    }

    private WasmInstance[] DrainPool()
    {
        var instances = new WasmInstance[_poolSize];
        for (int i = 0; i < _poolSize; i++)
            instances[i] = _pool.Take();
        return instances;
    }
}

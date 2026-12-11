using System.Text.Json;

namespace FlagdEvaluator;

// Compile-cache mode (FlagEvaluatorOptions.UseCompileCache).
//
// UpdateState validates and parses the configuration once (prepare_flags on a single instance)
// and keeps, per targeting flag, a self-contained payload and its 64-bit content hash in an
// immutable CacheSnapshot ("cold storage"), published with one volatile write. WASM instances
// hold no flag state: each compiles a flag on first use (eval_compile_bin) and serves later calls
// from its own cache (eval_cached_bin). Every update bumps the generation; an instance clears its
// cache lazily the next time it is used with a newer snapshot.
//
// Thread safety: evaluations read the snapshot once (lock-free) and use only that snapshot;
// cache entries are keyed by content hash, so an evaluation racing with an update yields the old
// or the new result, never a mix. Per-instance cache bookkeeping is touched only by the thread
// that has checked the instance out of the pool. Updates are serialized by _updateLock and run on
// a spawned loader instance outside the pool, which is retired afterwards, so evaluations keep
// running on the pool during an update.
//
// Pool generation: instances hold no flag state, so the pool's snapshot is the one taken after
// setup and an update does not replace it; instances keep their caches across updates (cleared
// lazily, as above). Recycling compares an instance's memory with twice the larger of that
// snapshot and the memory prepare_flags needed for the configuration, so a cache holding every
// flag of the configuration is not recycled.
public sealed partial class FlagEvaluator
{
    private UpdateStateResult UpdateStateCached(string configJson)
    {
        lock (_updateLock)
        {
            string resultJson;
            long loaderPages;
            var loader = Spawn(_pool.Current);
            try
            {
                resultJson = loader.CallPrepareFlags(configJson);
                loaderPages = loader.MemoryPages;
            }
            catch (Wasmtime.WasmtimeException e)
            {
                return new UpdateStateResult { Success = false, Error = $"WASM instance trapped: {e.Message}" };
            }
            catch (EvaluatorException e)
            {
                return new UpdateStateResult { Success = false, Error = $"prepare_flags failed: {e.Message}" };
            }
            finally
            {
                loader.Dispose();
            }

            PrepareResult? prepared;
            try
            {
                prepared = JsonSerializer.Deserialize<PrepareResult>(resultJson);
            }
            catch (JsonException e)
            {
                return new UpdateStateResult { Success = false, Error = $"prepare_flags failed: {e.Message}" };
            }
            if (prepared == null)
                return new UpdateStateResult { Success = false, Error = "Failed to deserialize prepare_flags result" };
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
                    cacheFlags[key] = new CompiledFlagEntry(f.Hash, payload, BinaryResult.FromPayload(payload));
                }
            }

            _pool.RecycleAbovePages = 2 * Math.Max(_pool.Current.Pages, loaderPages);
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
                NotFoundMetadata = baseSnap.NotFoundMetadata,
            };
            return result;
        }
    }

    private EvaluationResult EvaluateCached(CacheSnapshot snap, string flagKey, Dictionary<string, object?>? context)
    {
        // Unknown flags are answered by the host, without WASM, with the flag-set metadata.
        if (!snap.CacheFlags!.TryGetValue(flagKey, out var entry))
            return FlagNotFound(snap, flagKey);

        snap.ContextFilters.TryGetValue(flagKey, out var filter);
        var call = new CachedCall(this, snap, entry, filter, context);
        return RunOnPooledInstance(ref call);
    }

    private readonly struct CachedCall : IPooledCall
    {
        private readonly FlagEvaluator _owner;
        private readonly CacheSnapshot _snap;
        private readonly CompiledFlagEntry _entry;
        private readonly ContextFilter? _filter;
        private readonly Dictionary<string, object?>? _context;

        internal CachedCall(FlagEvaluator owner, CacheSnapshot snap, CompiledFlagEntry entry, ContextFilter? filter, Dictionary<string, object?>? context)
        {
            _owner = owner;
            _snap = snap;
            _entry = entry;
            _filter = filter;
            _context = context;
        }

        public EvaluationResult Run(WasmInstance inst)
        {
            var contextBytes = SerializeContext(_filter, _context);
            _owner.BeforeEvaluate?.Invoke(inst);
            return _owner.Observed(inst.CallEvaluateCachedBinary(_entry, contextBytes, _snap.Generation, _owner._compileCacheLimit));
        }
    }

    /// <summary>
    /// Total number of flags compiled across the free pool instances (compile-cache mode
    /// diagnostics; all of them when no evaluation runs).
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
    /// Evaluates each flag once on every free pool instance: the worst-case compile-cache fill
    /// (diagnostics and benchmarks).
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
                        inst.CallEvaluateCachedBinary(entry, SerializeContext(filter, context), snap.Generation, _compileCacheLimit);
                    }
                }
            }
        }
        finally
        {
            foreach (var inst in instances) _pool.Return(inst);
        }
    }

    private List<WasmInstance> DrainPool() => _pool.TakeAllFree();
}

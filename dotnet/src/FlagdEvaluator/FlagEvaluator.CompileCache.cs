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
            WasmInstance? loader = null;
            try
            {
                // From the validator memory, which holds the compiled schema: the loader doesn't
                // compile it again. It is disposed below; the pool keeps spawning from setup.
                loader = Spawn(Validator());
                resultJson = loader.CallPrepareFlags(configJson);
                loaderPages = loader.MemoryPages;
            }
            catch (Wasmtime.WasmtimeException e)
            {
                return new UpdateStateResult { Success = false, Error = $"WASM instance trapped: {e.Message}" };
            }
            catch (Exception e) when (e is EvaluatorException or JsonException or KeyNotFoundException or InvalidOperationException)
            {
                // Also a validator warm-up whose output does not decode: a failed update, not an exception.
                return new UpdateStateResult { Success = false, Error = $"prepare_flags failed: {e.Message}" };
            }
            finally
            {
                loader?.Dispose();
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
            var changed = LoadedConfig.ChangedFlags(_cache.Hashes, hashes);

            var response = new UpdateStateResponse
            {
                Success = true,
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
            var baseSnap = CacheSnapshot.Build(response, _generation);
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
            return new UpdateStateResult { Success = true, ChangedFlags = changed };
        }
    }

    private EvaluationResult EvaluateCached(CacheSnapshot snap, string flagKey, Dictionary<string, object?>? context)
    {
        // Unknown flags are answered by the host, without WASM, with the flag-set metadata.
        if (!snap.CacheFlags!.TryGetValue(flagKey, out var entry))
            return FlagNotFound(snap, flagKey);

        snap.ContextFilters.TryGetValue(flagKey, out var filter);
        // Serialized before the take, so the instance isn't held while the context is built.
        ReadOnlySpan<byte> contextBytes;
        try
        {
            contextBytes = SerializeContext(filter, context);
        }
        catch (ContextException e)
        {
            return InvalidContext(e.Message);
        }
        var call = new CachedCall(this, snap, entry);
        return RunOnPooledInstance(ref call, contextBytes);
    }

    private readonly struct CachedCall : IPooledCall
    {
        private readonly FlagEvaluator _owner;
        private readonly CacheSnapshot _snap;
        private readonly CompiledFlagEntry _entry;

        internal CachedCall(FlagEvaluator owner, CacheSnapshot snap, CompiledFlagEntry entry)
        {
            _owner = owner;
            _snap = snap;
            _entry = entry;
        }

        public EvaluationResult Run(WasmInstance inst, ReadOnlySpan<byte> contextBytes)
        {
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

    /// <summary>The memory of the largest free pool instance, in pages (diagnostics and benchmarks).</summary>
    internal long MaxFreeInstancePages()
    {
        var instances = DrainPool();
        try
        {
            return instances.Count == 0 ? 0 : instances.Max(i => i.MemoryPages);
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

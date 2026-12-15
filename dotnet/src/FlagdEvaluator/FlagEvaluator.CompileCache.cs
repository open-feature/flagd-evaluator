using System.Text.Json;

namespace FlagdEvaluator;

// Compile-cache mode (FlagEvaluatorOptions.UseCompileCache).
//
// UpdateState parses the configuration once (prepare_flags_since on a single instance), validates
// what it prepared (Strict: on the validator module, the changed flags only after an incremental
// prepare, from take_load_reduced) and keeps, per targeting flag, a self-contained payload and its
// 64-bit content hash in an immutable CacheSnapshot ("cold storage"), published with one volatile
// write. WASM instances
// hold no flag state: each compiles a flag on first use (eval_compile_bin) and serves later calls
// from its own cache (eval_cached_bin).
//
// An update is incremental (#274, #329, as in Go): it sends the reuse token of every flag it
// holds, the module prepares only the flags that changed, and the next snapshot is a copy of the
// current one with those replaced. Payload hashes are content addresses, so instances keep their
// compile caches across updates: an update logs the hashes of the flags that changed or went
// away (ForgetLog), and each instance drops them on its next use. When most compiled flags are
// gone, the log is reset and every instance clears its whole cache instead. An update that
// changes nothing keeps the snapshot and its generation.
//
// Thread safety: evaluations read the snapshot once (lock-free) and use only that snapshot;
// cache entries are keyed by content hash, so an evaluation racing with an update yields the old
// or the new result, never a mix. An evaluation that compiled a flag from a snapshot an update
// replaced meanwhile notes the hash on its instance when the current snapshot holds that key with
// another hash (NoteCompiled), so the flag is dropped on the instance's next use. Per-instance
// cache bookkeeping is touched only by the thread that has checked the instance out of the pool.
// Updates are serialized by _updateLock and run on a spawned loader instance outside the pool,
// which is retired afterwards, so evaluations keep running on the pool during an update.
//
// Pool generation: instances hold no flag state, so the pool's snapshot is the one taken after
// setup and an update does not replace it. Recycling compares an instance's memory with twice the
// larger of that snapshot and the memory a whole prepare of the configuration needs (measured by
// a whole prepare, scaled to the flag count after an incremental one), so a cache holding every
// flag of the configuration is not recycled.
public sealed partial class FlagEvaluator
{
    /// <summary>Compile-cache mode: the hashes no flag uses any more, for the instances to drop.</summary>
    private readonly ForgetLog _forgets = new();

    internal ForgetLog Forgets => _forgets;

    /// <summary>
    /// Whether the last successful update's prepare was incremental (null before one): tests,
    /// to tell an incremental update from the module's fallback to a whole prepare.
    /// </summary>
    internal bool? LastPrepareIncremental { get; private set; }

    /// <summary>
    /// The memory per flag a prepare is assumed to need when no whole prepare of enough flags
    /// measured it: a compiled flag's allowance (4 KiB, as Go's), in pages.
    /// </summary>
    private const double DefaultPreparePagesPerFlag = 4096.0 / 65536.0;

    /// <summary>Bytes of a reuse token's record (see ARCHITECTURE.md, Incremental prepare).</summary>
    private const int ReuseTokenSize = 24;

    private UpdateStateResult UpdateStateCached(string configJson)
    {
        lock (_updateLock)
        {
            var old = _cache;
            var (keys, known) = KnownTokens(old.Reuse);
            string resultJson;
            byte[]? reduced;
            long loaderPages, basePages;
            WasmInstance? loader = null;
            try
            {
                // From the loader base (an empty configuration loaded). It is disposed below; the
                // pool keeps spawning from setup.
                var loaderBase = LoaderBase();
                basePages = loaderBase.Pages;
                loader = Spawn(loaderBase);
                resultJson = loader.CallPrepareFlagsSince(configJson, known, out reduced);
                loaderPages = loader.MemoryPages;
            }
            catch (Wasmtime.WasmtimeException e)
            {
                return new UpdateStateResult { Success = false, Error = $"WASM instance trapped: {e.Message}" };
            }
            catch (Exception e) when (e is EvaluatorException or JsonException or KeyNotFoundException or InvalidOperationException)
            {
                // Also a loader warm-up that fails: a failed update, not an exception.
                return new UpdateStateResult { Success = false, Error = $"prepare_flags_since failed: {e.Message}" };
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
                return new UpdateStateResult { Success = false, Error = $"prepare_flags_since failed: {e.Message}" };
            }
            if (prepared == null)
                return new UpdateStateResult { Success = false, Error = "Failed to deserialize prepare_flags_since result" };
            if (!prepared.Success)
                return new UpdateStateResult { Success = false, Error = prepared.Error };
            // Strict (#362): what was prepared, before anything of it is stored: the changed flags
            // after an incremental prepare (the flags held passed this validation when they were
            // prepared), the whole configuration after a whole one. A rejection leaves the
            // snapshot, its tokens and the generation as they are.
            var rejection = StrictValidate(configJson, prepared.Incremental ? reduced : null);
            if (rejection != null)
                return rejection;

            var hashes = prepared.Hashes ?? new Dictionary<string, string>();
            if (prepared.Incremental && (prepared.Stale?.Length ?? 0) == 0 && hashes.Count == 0 && old.Untokened.Count == 0)
            {
                // Every flag held is unchanged (and so are the flag-set metadata and $evaluators,
                // which every token covers): nothing to store.
                LastPrepareIncremental = true;
                return new UpdateStateResult { Success = true, ChangedFlags = Array.Empty<string>() };
            }

            Dictionary<string, byte[]> reuse;
            Dictionary<string, CompiledFlagEntry> entries;
            try
            {
                reuse = DecodeTokens(prepared.Reuse);
                entries = new Dictionary<string, CompiledFlagEntry>(prepared.CacheFlags?.Count ?? 0);
                if (prepared.CacheFlags != null)
                {
                    foreach (var (key, f) in prepared.CacheFlags)
                    {
                        var payload = System.Text.Encoding.UTF8.GetBytes(f.Payload);
                        entries[key] = new CompiledFlagEntry(f.Hash, payload, BinaryResult.FromPayload(payload));
                    }
                }
            }
            catch (Exception e) when (e is EvaluatorException or FormatException or JsonException or KeyNotFoundException or InvalidOperationException)
            {
                // The current snapshot keeps serving; the generation is untouched.
                return new UpdateStateResult { Success = false, Error = $"prepare_flags_since failed: {e.Message}" };
            }

            var response = new UpdateStateResponse
            {
                Success = true,
                PreEvaluated = prepared.PreEvaluated,
                RequiredContextKeys = prepared.RequiredContextKeys,
                FlagSetMetadata = prepared.FlagSetMetadata,
            };
            var baseSnap = CacheSnapshot.Build(response, _generation + 1);

            IReadOnlyDictionary<string, EvaluationResult> preEvaluated = baseSnap.PreEvaluated;
            IReadOnlyDictionary<string, ContextFilter> filters = baseSnap.ContextFilters;
            IReadOnlyDictionary<string, CompiledFlagEntry> cacheFlags = entries;
            IReadOnlyDictionary<string, string> allHashes = hashes;
            IReadOnlyDictionary<string, byte[]> allReuse = reuse;
            // The flags whose old entries no longer hold (removed, or prepared again), each once.
            IReadOnlyCollection<string> gone;
            string[] changed;
            double perFlag;
            long estimate;
            if (prepared.Incremental)
            {
                var g = Gone(old, prepared.Stale, keys, hashes.Keys);
                gone = g;
                preEvaluated = Merge(old.PreEvaluated, g, baseSnap.PreEvaluated);
                filters = Merge(old.ContextFilters, g, baseSnap.ContextFilters);
                cacheFlags = Merge(old.CacheFlags!, g, entries);
                allHashes = Merge(old.Hashes!, g, hashes);
                allReuse = Merge(old.Reuse, g, reuse);
                changed = ChangedSince(old.Hashes, allHashes, g);
                // The reduced prepare's memory says nothing about the merged set: scale the last
                // whole prepare's to it, so the reference follows the set as it grows or shrinks.
                perFlag = old.PrepPagesPerFlag;
                estimate = basePages + (long)Math.Ceiling(perFlag * allHashes.Count);
            }
            else
            {
                gone = old.CacheFlags?.Keys.ToArray() ?? Array.Empty<string>();
                changed = LoadedConfig.ChangedFlags(old.Hashes, hashes);
                perFlag = hashes.Count < 100
                    // Too few flags to tell the per-flag memory from the fixed part.
                    ? DefaultPreparePagesPerFlag
                    : (double)Math.Max(0, loaderPages - basePages) / hashes.Count;
                estimate = loaderPages;
            }
            var untokened = hashes.Keys.Where(k => !reuse.ContainsKey(k)).ToArray();

            _pool.RecycleAbovePages = 2 * Math.Max(Math.Max(_pool.Current.Pages, loaderPages), estimate);
            var snap = new CacheSnapshot
            {
                Generation = ++_generation,
                PreEvaluated = preEvaluated,
                ContextFilters = filters,
                FlagIndices = baseSnap.FlagIndices,
                FlagSetMetadata = baseSnap.FlagSetMetadata,
                CacheFlags = cacheFlags,
                Hashes = allHashes,
                NotFoundMetadata = baseSnap.NotFoundMetadata,
                Reuse = allReuse,
                Untokened = untokened,
                PrepPagesPerFlag = perFlag,
            };
            _cache = snap;
            LastPrepareIncremental = prepared.Incremental;

            // After the store: an evaluation that compiles one of these hashes from the previous
            // snapshot after its instance applied the log notices the newer snapshot (NoteCompiled).
            var forget = new List<ulong>();
            if (old.CacheFlags != null)
            {
                foreach (var key in gone)
                {
                    if (old.CacheFlags.TryGetValue(key, out var was)
                        && (!cacheFlags.TryGetValue(key, out var now) || now.Hash != was.Hash))
                        forget.Add(was.Hash);
                }
            }
            if (forget.Count > (old.CacheFlags?.Count ?? 0) / 2)
                _forgets.Reset(); // most compiled flags are gone: every instance clears its cache
            else
                _forgets.Add(forget);
            return new UpdateStateResult { Success = true, ChangedFlags = changed };
        }
    }

    /// <summary>The tokens to send as <c>known</c>: their keys, and their records in that order.</summary>
    private static (string[] Keys, byte[] Known) KnownTokens(IReadOnlyDictionary<string, byte[]> tokens)
    {
        var keys = new string[tokens.Count];
        var known = new byte[ReuseTokenSize * tokens.Count];
        int i = 0;
        foreach (var (key, token) in tokens)
        {
            keys[i] = key;
            token.CopyTo(known, ReuseTokenSize * i);
            i++;
        }
        return (keys, known);
    }

    private static Dictionary<string, byte[]> DecodeTokens(Dictionary<string, string>? hex)
    {
        var tokens = new Dictionary<string, byte[]>(hex?.Count ?? 0);
        if (hex == null)
            return tokens;
        foreach (var (key, h) in hex)
        {
            if (h.Length != 2 * ReuseTokenSize)
                throw new FormatException($"reuse token of '{key}' has {h.Length} hex digits, want {2 * ReuseTokenSize}");
            tokens[key] = Convert.FromHexString(h);
        }
        return tokens;
    }

    /// <summary>
    /// The flags whose entries in <paramref name="old"/> no longer hold after an incremental
    /// response, each once: those of stale tokens, those held without a token (always prepared
    /// again when present) and those prepared again.
    /// </summary>
    private static HashSet<string> Gone(CacheSnapshot old, uint[]? stale, string[] keys, IEnumerable<string> prepared)
    {
        var gone = new HashSet<string>(StringComparer.Ordinal);
        if (stale != null)
        {
            foreach (var i in stale)
            {
                if (i < keys.Length)
                    gone.Add(keys[i]);
            }
        }
        gone.UnionWith(old.Untokened);
        gone.UnionWith(prepared);
        return gone;
    }

    /// <summary>A copy of <paramref name="old"/> without the <paramref name="gone"/> keys, plus <paramref name="added"/>.</summary>
    private static Dictionary<string, T> Merge<T>(IReadOnlyDictionary<string, T> old, HashSet<string> gone, IReadOnlyDictionary<string, T> added)
    {
        var merged = new Dictionary<string, T>(old.Count + added.Count);
        foreach (var (k, v) in old)
        {
            if (!gone.Contains(k))
                merged[k] = v;
        }
        foreach (var (k, v) in added)
            merged[k] = v;
        return merged;
    }

    /// <summary>
    /// <see cref="LoadedConfig.ChangedFlags"/> for an incremental update: only the
    /// <paramref name="gone"/> flags can have changed. Sorted as it sorts them.
    /// </summary>
    private static string[] ChangedSince(IReadOnlyDictionary<string, string>? old, IReadOnlyDictionary<string, string> hashes, HashSet<string> gone)
    {
        var changed = new List<string>();
        foreach (var k in gone)
        {
            bool present = hashes.TryGetValue(k, out var now);
            string? was = null;
            bool held = old != null && old.TryGetValue(k, out was);
            if (present != held || (present && was != now))
                changed.Add(k);
        }
        changed.Sort(LoadedConfig.CompareCodePoints);
        return changed.ToArray();
    }

    /// <summary>
    /// After an evaluation compiled <paramref name="key"/> from <paramref name="snap"/>: when an
    /// update has replaced <paramref name="snap"/> meanwhile and the current snapshot holds the key
    /// with another hash (or not at all), the hash may be one the update logged and the instance
    /// applied before compiling it; the instance drops it on its next use. A flag the update left
    /// unchanged stays compiled.
    /// </summary>
    internal void NoteCompiled(WasmInstance inst, CacheSnapshot snap, string key, ulong hash)
    {
        var cur = _cache;
        if (cur == snap)
            return;
        if (cur.CacheFlags == null || !cur.CacheFlags.TryGetValue(key, out var now) || now.Hash != hash)
            inst.NoteStale(hash);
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
        var call = new CachedCall(this, snap, flagKey, entry);
        return RunOnPooledInstance(ref call, contextBytes);
    }

    private readonly struct CachedCall : IPooledCall
    {
        private readonly FlagEvaluator _owner;
        private readonly CacheSnapshot _snap;
        private readonly string _key;
        private readonly CompiledFlagEntry _entry;

        internal CachedCall(FlagEvaluator owner, CacheSnapshot snap, string key, CompiledFlagEntry entry)
        {
            _owner = owner;
            _snap = snap;
            _key = key;
            _entry = entry;
        }

        public EvaluationResult Run(WasmInstance inst, ReadOnlySpan<byte> contextBytes)
        {
            _owner.BeforeEvaluate?.Invoke(inst);
            var result = inst.CallEvaluateCachedBinary(_entry, contextBytes, _owner._forgets, _owner._compileCacheLimit, out bool compiled);
            if (compiled)
                _owner.NoteCompiled(inst, _snap, _key, _entry.Hash);
            return _owner.Observed(result);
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

    /// <summary>Tests only: the estimated compiled bytes of every pooled instance's cache.</summary>
    internal long CompileCacheBytes()
    {
        var instances = DrainPool();
        try
        {
            return instances.Sum(i => i.CompileCacheByteCount);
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
                        inst.CallEvaluateCachedBinary(entry, SerializeContext(filter, context), _forgets, _compileCacheLimit, out bool compiled);
                        if (compiled)
                            NoteCompiled(inst, snap, key, entry.Hash);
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

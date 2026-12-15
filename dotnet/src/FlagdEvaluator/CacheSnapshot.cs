using System.Collections.ObjectModel;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Immutable snapshot of host-side caches. Replaced atomically via volatile reference on UpdateState.
/// It shares no mutable object with callers: evaluations hand out copies of the pre-evaluated
/// results, and the flag-set metadata is read-only.
/// </summary>
internal sealed class CacheSnapshot
{
    internal ulong Generation { get; init; }
    internal IReadOnlyDictionary<string, EvaluationResult> PreEvaluated { get; init; }
    /// <summary>Per targeting flag, the context keys it reads (prepared for serialization).</summary>
    internal IReadOnlyDictionary<string, ContextFilter> ContextFilters { get; init; }
    internal IReadOnlyDictionary<string, uint> FlagIndices { get; init; }
    /// <summary>Stateful mode: the variant table, by flag index (empty otherwise).</summary>
    internal FlagTableEntry[] VariantTable { get; init; }
    /// <summary>Flag-set metadata without <c>$</c> keys, read-only: what GetFlagSetMetadata returns.</summary>
    internal IReadOnlyDictionary<string, JsonElement> FlagSetMetadata { get; init; }

    /// <summary>
    /// Definition hash of every flag (including pre-evaluated ones), both modes: the next update's
    /// changedFlags are computed against it. Null before the first configuration.
    /// </summary>
    internal IReadOnlyDictionary<string, string>? Hashes { get; init; }

    // Compile-cache mode only (null otherwise): the host-held "cold storage".
    /// <summary>Targeting flags by key: content hash plus the payload an instance compiles on a miss.</summary>
    internal IReadOnlyDictionary<string, CompiledFlagEntry>? CacheFlags { get; init; }
    /// <summary>Flag-set metadata without internal <c>$</c> keys, returned with FLAG_NOT_FOUND.</summary>
    internal IReadOnlyDictionary<string, JsonElement>? NotFoundMetadata { get; init; }
    /// <summary>
    /// Compile-cache mode: the reuse token (a 24-byte record, opaque) of each flag that
    /// <c>prepare_flags_since</c> can reuse; the next update sends them as <c>known</c>.
    /// </summary>
    internal IReadOnlyDictionary<string, byte[]> Reuse { get; init; } = EmptyReuse;
    /// <summary>Compile-cache mode: the flags held without a token (prepared again on every update).</summary>
    internal IReadOnlyList<string> Untokened { get; init; } = Array.Empty<string>();
    /// <summary>
    /// Compile-cache mode: the memory per flag the last whole prepare needed (pages), which scales
    /// the recycle reference to the set an incremental update leaves.
    /// </summary>
    internal double PrepPagesPerFlag { get; init; }

    private static readonly IReadOnlyDictionary<string, byte[]> EmptyReuse = new Dictionary<string, byte[]>();

    private BatchList? _batch;

    /// <summary>The flags of this snapshot laid out for EvaluateAll, built on first use.</summary>
    internal BatchList Batch() => LazyInitializer.EnsureInitialized(ref _batch, () => BatchList.Build(this))!;

    /// <summary>Built from a loaded configuration (generation 0 is the initial, empty snapshot).</summary>
    internal bool Loaded => Generation != 0;

    internal CacheSnapshot()
    {
        PreEvaluated = new Dictionary<string, EvaluationResult>();
        ContextFilters = new Dictionary<string, ContextFilter>();
        FlagIndices = new Dictionary<string, uint>();
        VariantTable = Array.Empty<FlagTableEntry>();
        FlagSetMetadata = EmptyMetadata;
    }

    private static readonly IReadOnlyDictionary<string, JsonElement> EmptyMetadata =
        new ReadOnlyDictionary<string, JsonElement>(new Dictionary<string, JsonElement>());

    /// <summary>
    /// Builds a cache snapshot from the module's update output (stateful or compile-cache mode).
    /// </summary>
    internal static CacheSnapshot Build(UpdateStateResponse result, ulong generation, FlagTableEntry[]? variantTable = null,
        IReadOnlyDictionary<string, string>? hashes = null)
    {
        var preEvaluated = new Dictionary<string, EvaluationResult>(result.PreEvaluated?.Count ?? 0);
        if (result.PreEvaluated != null)
        {
            foreach (var (flagKey, r) in result.PreEvaluated)
            {
                r.Reason = BinaryResult.ReportedReason(r.Reason);
                preEvaluated[flagKey] = r.Copy();
            }
        }

        var filters = new Dictionary<string, ContextFilter>();
        if (result.RequiredContextKeys != null)
        {
            var shared = new SharedFilters();
            foreach (var (flagKey, keys) in result.RequiredContextKeys)
            {
                filters[flagKey] = shared.For(keys);
            }
        }

        var flagIndices = result.FlagIndices != null
            ? new Dictionary<string, uint>(result.FlagIndices)
            : new Dictionary<string, uint>();

        var notFoundMeta = NotFoundMetadataOf(result.FlagSetMetadata);
        return new CacheSnapshot
        {
            Generation = generation,
            PreEvaluated = preEvaluated,
            ContextFilters = filters,
            FlagIndices = flagIndices,
            VariantTable = variantTable ?? Array.Empty<FlagTableEntry>(),
            Hashes = hashes,
            // Read-only over its own copy (its values are immutable JsonElements).
            FlagSetMetadata = notFoundMeta != null
                ? new ReadOnlyDictionary<string, JsonElement>(new Dictionary<string, JsonElement>(notFoundMeta))
                : EmptyMetadata,
            NotFoundMetadata = notFoundMeta,
        };
    }

    /// <summary>The metadata of a FLAG_NOT_FOUND result: the flag-set metadata without <c>$</c> keys.</summary>
    private static Dictionary<string, JsonElement>? NotFoundMetadataOf(IReadOnlyDictionary<string, JsonElement>? flagSetMetadata)
    {
        Dictionary<string, JsonElement>? notFoundMeta = null;
        if (flagSetMetadata != null)
        {
            foreach (var (key, value) in flagSetMetadata)
            {
                if (key.StartsWith('$'))
                    continue;
                notFoundMeta ??= new Dictionary<string, JsonElement>();
                notFoundMeta[key] = value.Clone();
            }
        }
        return notFoundMeta;
    }
}

/// <summary>
/// A targeting flag in compile-cache mode: its 64-bit content hash (the instance-side cache key)
/// and the UTF-8 payload (canonical rule with <c>$ref</c>s resolved, variants, default variant and
/// merged metadata) that <c>eval_compile_bin</c> compiles on a miss.
/// </summary>
/// <see cref="Table"/> is the flag's variant table entry, for its binary results.
internal sealed record CompiledFlagEntry(ulong Hash, byte[] Payload, FlagTableEntry Table);


/// <summary>
/// A snapshot's flags laid out for a batch: the ones answered on the host, and the ones that need
/// WASM, in batch order with their ids (little-endian u64 hashes in compile-cache mode, u32
/// indices in stateful mode) and what decodes and filters each.
/// </summary>
internal sealed class BatchList
{
    internal string[] Static { get; private init; } = [];
    internal string[] Keys { get; private init; } = [];
    internal byte[] Ids { get; private init; } = [];
    /// <summary>Compile-cache mode: each item's entry (null otherwise).</summary>
    internal CompiledFlagEntry[]? Entries { get; private init; }
    /// <summary>Stateful mode: each item's flag index and variant table entry (null: not in the table).</summary>
    internal uint[]? Indices { get; private init; }
    internal FlagTableEntry?[]? Tables { get; private init; }
    internal ContextFilter?[] Filters { get; private init; } = [];

    internal static BatchList Build(CacheSnapshot s)
    {
        var statics = s.PreEvaluated.Keys.ToArray();
        Array.Sort(statics, StringComparer.Ordinal);
        if (s.CacheFlags != null)
        {
            var keys = s.CacheFlags.Keys.ToArray();
            Array.Sort(keys, StringComparer.Ordinal);
            var ids = new byte[8 * keys.Length];
            var entries = new CompiledFlagEntry[keys.Length];
            var filters = new ContextFilter?[keys.Length];
            for (int i = 0; i < keys.Length; i++)
            {
                entries[i] = s.CacheFlags[keys[i]];
                System.Buffers.Binary.BinaryPrimitives.WriteUInt64LittleEndian(ids.AsSpan(8 * i), entries[i].Hash);
                s.ContextFilters.TryGetValue(keys[i], out filters[i]);
            }
            return new BatchList { Static = statics, Keys = keys, Ids = ids, Entries = entries, Filters = filters };
        }
        var sKeys = s.FlagIndices.Keys.Where(k => !s.PreEvaluated.ContainsKey(k)).ToArray();
        Array.Sort(sKeys, (a, b) => s.FlagIndices[a].CompareTo(s.FlagIndices[b]));
        var sIds = new byte[4 * sKeys.Length];
        var indices = new uint[sKeys.Length];
        var tables = new FlagTableEntry?[sKeys.Length];
        var sFilters = new ContextFilter?[sKeys.Length];
        for (int i = 0; i < sKeys.Length; i++)
        {
            indices[i] = s.FlagIndices[sKeys[i]];
            tables[i] = indices[i] < s.VariantTable.Length ? s.VariantTable[indices[i]] : null;
            System.Buffers.Binary.BinaryPrimitives.WriteUInt32LittleEndian(sIds.AsSpan(4 * i), indices[i]);
            s.ContextFilters.TryGetValue(sKeys[i], out sFilters[i]);
        }
        return new BatchList { Static = statics, Keys = sKeys, Ids = sIds, Indices = indices, Tables = tables, Filters = sFilters };
    }
}

/// <summary>
/// One <see cref="ContextFilter"/> per key list the load response shares
/// (flags whose rules read the same keys, #365), not one per flag.
/// </summary>
internal sealed class SharedFilters
{
    private readonly Dictionary<List<string>, ContextFilter> _byList = new(ReferenceEqualityComparer.Instance);

    public ContextFilter For(List<string> keys)
    {
        if (!_byList.TryGetValue(keys, out var filter))
        {
            filter = new ContextFilter(keys);
            _byList[keys] = filter;
        }
        return filter;
    }
}

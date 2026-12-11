using System.Collections.ObjectModel;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Immutable snapshot of host-side caches. Replaced atomically via volatile reference on UpdateState.
/// It shares no mutable object with callers: the pre-evaluated results and the flag-set metadata
/// are its own copies of the <see cref="UpdateStateResult"/>'s, and evaluations hand out copies.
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
    internal IReadOnlyDictionary<string, object>? FlagSetMetadata { get; init; }

    // Compile-cache mode only (null otherwise): the host-held "cold storage".
    /// <summary>Targeting flags by key: content hash plus the payload an instance compiles on a miss.</summary>
    internal IReadOnlyDictionary<string, CompiledFlagEntry>? CacheFlags { get; init; }
    /// <summary>Definition hash of every flag (including pre-evaluated ones), for changedFlags.</summary>
    internal IReadOnlyDictionary<string, string>? Hashes { get; init; }
    /// <summary>Flag-set metadata without internal <c>$</c> keys, returned with FLAG_NOT_FOUND.</summary>
    internal IReadOnlyDictionary<string, JsonElement>? NotFoundMetadata { get; init; }

    /// <summary>Built from a loaded configuration (generation 0 is the initial, empty snapshot).</summary>
    internal bool Loaded => Generation != 0;

    internal CacheSnapshot()
    {
        PreEvaluated = new Dictionary<string, EvaluationResult>();
        ContextFilters = new Dictionary<string, ContextFilter>();
        FlagIndices = new Dictionary<string, uint>();
        VariantTable = Array.Empty<FlagTableEntry>();
        FlagSetMetadata = null;
    }

    /// <summary>
    /// Builds a cache snapshot from an UpdateStateResult. The result is returned to the caller,
    /// who may modify it: the snapshot copies what it keeps.
    /// </summary>
    internal static CacheSnapshot Build(UpdateStateResult result, ulong generation, FlagTableEntry[]? variantTable = null)
    {
        var preEvaluated = new Dictionary<string, EvaluationResult>(result.PreEvaluated?.Count ?? 0);
        if (result.PreEvaluated != null)
        {
            foreach (var (flagKey, r) in result.PreEvaluated)
            {
                // In place, so the UpdateStateResult's preEvaluated reports the same reasons.
                r.Reason = BinaryResult.ReportedReason(r.Reason);
                preEvaluated[flagKey] = r.Copy();
            }
        }

        var filters = new Dictionary<string, ContextFilter>();
        if (result.RequiredContextKeys != null)
        {
            foreach (var (flagKey, keys) in result.RequiredContextKeys)
            {
                filters[flagKey] = new ContextFilter(keys);
            }
        }

        var flagIndices = result.FlagIndices != null
            ? new Dictionary<string, uint>(result.FlagIndices)
            : new Dictionary<string, uint>();

        return new CacheSnapshot
        {
            Generation = generation,
            PreEvaluated = preEvaluated,
            ContextFilters = filters,
            FlagIndices = flagIndices,
            VariantTable = variantTable ?? Array.Empty<FlagTableEntry>(),
            // Read-only over the snapshot's own copy (its values are immutable JsonElements).
            FlagSetMetadata = result.FlagSetMetadata != null
                ? new ReadOnlyDictionary<string, object>(new Dictionary<string, object>(result.FlagSetMetadata))
                : null,
            NotFoundMetadata = NotFoundMetadataOf(result.FlagSetMetadata),
        };
    }

    /// <summary>The metadata of a FLAG_NOT_FOUND result: the flag-set metadata without <c>$</c> keys.</summary>
    private static Dictionary<string, JsonElement>? NotFoundMetadataOf(IReadOnlyDictionary<string, object>? flagSetMetadata)
    {
        Dictionary<string, JsonElement>? notFoundMeta = null;
        if (flagSetMetadata != null)
        {
            foreach (var (key, value) in flagSetMetadata)
            {
                if (key.StartsWith('$'))
                    continue;
                notFoundMeta ??= new Dictionary<string, JsonElement>();
                notFoundMeta[key] = value is JsonElement je ? je.Clone() : JsonSerializer.SerializeToElement(value);
            }
        }
        return notFoundMeta;
    }
}

/// <summary>
/// A targeting flag in compile-cache mode: its 64-bit content hash (the instance-side cache key)
/// and the UTF-8 payload (canonical rule with <c>$ref</c>s resolved, variants, default variant and
/// merged metadata) that <c>eval_compile</c> compiles on a miss.
/// </summary>
/// <see cref="Table"/> is the flag's variant table entry, for its binary results.
internal sealed record CompiledFlagEntry(ulong Hash, byte[] Payload, FlagTableEntry Table);

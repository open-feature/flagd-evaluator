using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Immutable snapshot of host-side caches. Replaced atomically via volatile reference on UpdateState.
/// </summary>
internal sealed class CacheSnapshot
{
    internal ulong Generation { get; init; }
    internal IReadOnlyDictionary<string, EvaluationResult> PreEvaluated { get; init; }
    /// <summary>Per targeting flag, the context keys it reads (prepared for serialization).</summary>
    internal IReadOnlyDictionary<string, ContextFilter> ContextFilters { get; init; }
    internal IReadOnlyDictionary<string, uint> FlagIndices { get; init; }
    /// <summary>Stateful mode with binary results: the variant table, by flag index (null otherwise).</summary>
    internal FlagTableEntry[]? VariantTable { get; init; }
    internal IReadOnlyDictionary<string, object>? FlagSetMetadata { get; init; }

    // Compile-cache mode only (null otherwise): the host-held "cold storage".
    /// <summary>Targeting flags by key: content hash plus the payload an instance compiles on a miss.</summary>
    internal IReadOnlyDictionary<string, CompiledFlagEntry>? CacheFlags { get; init; }
    /// <summary>Definition hash of every flag (including pre-evaluated ones), for changedFlags.</summary>
    internal IReadOnlyDictionary<string, string>? Hashes { get; init; }
    /// <summary>Flag-set metadata without internal <c>$</c> keys, returned with FLAG_NOT_FOUND.</summary>
    internal IReadOnlyDictionary<string, JsonElement>? NotFoundMetadata { get; init; }

    internal CacheSnapshot()
    {
        PreEvaluated = new Dictionary<string, EvaluationResult>();
        ContextFilters = new Dictionary<string, ContextFilter>();
        FlagIndices = new Dictionary<string, uint>();
        FlagSetMetadata = null;
    }

    /// <summary>
    /// Builds a cache snapshot from an UpdateStateResult.
    /// </summary>
    internal static CacheSnapshot Build(UpdateStateResult result, ulong generation, FlagTableEntry[]? variantTable = null)
    {
        var preEvaluated = result.PreEvaluated != null
            ? new Dictionary<string, EvaluationResult>(result.PreEvaluated)
            : new Dictionary<string, EvaluationResult>();

        var filters = new Dictionary<string, ContextFilter>();
        if (result.RequiredContextKeys != null)
        {
            foreach (var (flagKey, keys) in result.RequiredContextKeys)
            {
                filters[flagKey] = new ContextFilter(flagKey, keys);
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
            VariantTable = variantTable,
            FlagSetMetadata = result.FlagSetMetadata,
        };
    }
}

/// <summary>
/// A targeting flag in compile-cache mode: its 64-bit content hash (the instance-side cache key)
/// and the UTF-8 payload (canonical rule with <c>$ref</c>s resolved, variants, default variant and
/// merged metadata) that <c>eval_compile</c> compiles on a miss.
/// </summary>
/// <see cref="Table"/> is the flag's variant table entry for binary results (null when they are off).
internal sealed record CompiledFlagEntry(ulong Hash, byte[] Payload, FlagTableEntry? Table = null);

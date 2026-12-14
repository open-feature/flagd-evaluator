using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// Result of the <c>prepare_flags_since</c> WASM export (compile-cache mode): success or the error,
/// pre-evaluated results, required context keys and flag-set metadata (by flag key, see
/// <see cref="UpdateStateResponse"/>), plus, per targeting flag, its content hash and payload,
/// and a definition hash per flag.
/// </summary>
internal sealed class PrepareResult
{
    [JsonPropertyName("success")]
    public bool Success { get; set; }

    [JsonPropertyName("error")]
    public string? Error { get; set; }

    [JsonPropertyName("preEvaluated")]
    public Dictionary<string, EvaluationResult>? PreEvaluated { get; set; }

    [JsonPropertyName("requiredContextKeys")]
    public Dictionary<string, List<string>>? RequiredContextKeys { get; set; }

    [JsonPropertyName("flagSetMetadata")]
    public Dictionary<string, JsonElement>? FlagSetMetadata { get; set; }

    [JsonPropertyName("cacheFlags")]
    public Dictionary<string, PreparedFlag>? CacheFlags { get; set; }

    [JsonPropertyName("hashes")]
    public Dictionary<string, string>? Hashes { get; set; }

    /// <summary>
    /// <c>prepare_flags_since</c>: the response holds only the changed flags (the others are the
    /// ones the host holds, but those of the <see cref="Stale"/> indices of the tokens it sent).
    /// False: it holds every flag and replaces what the host holds.
    /// </summary>
    [JsonPropertyName("incremental")]
    public bool Incremental { get; set; }

    /// <summary>Indices of the tokens sent that matched no flag (changed or removed).</summary>
    [JsonPropertyName("stale")]
    public uint[]? Stale { get; set; }

    /// <summary>The reuse token (48 hex digits) of each flag in the response that a later call can reuse.</summary>
    [JsonPropertyName("reuse")]
    public Dictionary<string, string>? Reuse { get; set; }

    internal sealed class PreparedFlag
    {
        [JsonPropertyName("hash")]
        public ulong Hash { get; set; }

        [JsonPropertyName("payload")]
        public string Payload { get; set; } = "";
    }
}

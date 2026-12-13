using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// Result of the <c>prepare_flags</c> WASM export (compile-cache mode): success or the error,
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

    internal sealed class PreparedFlag
    {
        [JsonPropertyName("hash")]
        public ulong Hash { get; set; }

        [JsonPropertyName("payload")]
        public string Payload { get; set; } = "";
    }
}

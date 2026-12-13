using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// Success or a rejection's error, plus the data the host builds its caches from (pre-evaluated
/// results, required context keys, flag indices, flag-set metadata): read from the per-flag
/// entries of <c>load_flags</c> (see <see cref="LoadedConfig"/>), or from <c>prepare_flags</c>.
/// Internal: it never reaches callers.
/// </summary>
internal sealed class UpdateStateResponse
{
    [JsonPropertyName("success")]
    public bool Success { get; set; }

    [JsonPropertyName("error")]
    public string? Error { get; set; }

    [JsonPropertyName("preEvaluated")]
    public Dictionary<string, EvaluationResult>? PreEvaluated { get; set; }

    [JsonPropertyName("requiredContextKeys")]
    public Dictionary<string, List<string>>? RequiredContextKeys { get; set; }

    [JsonPropertyName("flagIndices")]
    public Dictionary<string, uint>? FlagIndices { get; set; }

    [JsonPropertyName("flagSetMetadata")]
    public Dictionary<string, JsonElement>? FlagSetMetadata { get; set; }
}

using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// The module's <c>update_state</c> output: the public <see cref="UpdateStateResult"/> fields plus
/// the data the host builds its caches from (pre-evaluated results, required context keys, flag
/// indices, flag-set metadata). Internal: it never reaches callers.
/// </summary>
internal sealed class UpdateStateResponse
{
    [JsonPropertyName("success")]
    public bool Success { get; set; }

    [JsonPropertyName("error")]
    public string? Error { get; set; }

    [JsonPropertyName("changedFlags")]
    public List<string>? ChangedFlags { get; set; }

    [JsonPropertyName("preEvaluated")]
    public Dictionary<string, EvaluationResult>? PreEvaluated { get; set; }

    [JsonPropertyName("requiredContextKeys")]
    public Dictionary<string, List<string>>? RequiredContextKeys { get; set; }

    [JsonPropertyName("flagIndices")]
    public Dictionary<string, uint>? FlagIndices { get; set; }

    [JsonPropertyName("flagSetMetadata")]
    public Dictionary<string, JsonElement>? FlagSetMetadata { get; set; }

    /// <summary>The caller's result: success, error and a copy of the changed flags.</summary>
    internal UpdateStateResult ToResult() => new()
    {
        Success = Success,
        Error = Error,
        ChangedFlags = ChangedFlags is { Count: > 0 } ? ChangedFlags.ToArray() : Array.Empty<string>(),
    };
}

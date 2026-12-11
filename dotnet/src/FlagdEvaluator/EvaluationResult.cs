using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// Contains the result of a flag evaluation. Every result the evaluator returns is the caller's:
/// changing it or its <see cref="FlagMetadata"/> does not affect later evaluations.
/// </summary>
public sealed class EvaluationResult
{
    [JsonPropertyName("value")]
    public JsonElement? Value { get; set; }

    [JsonPropertyName("variant")]
    public string Variant { get; set; } = "";

    [JsonPropertyName("reason")]
    public string Reason { get; set; } = "";

    [JsonPropertyName("errorCode")]
    public string? ErrorCode { get; set; }

    [JsonPropertyName("errorMessage")]
    public string? ErrorMessage { get; set; }

    [JsonPropertyName("flagMetadata")]
    public Dictionary<string, JsonElement>? FlagMetadata { get; set; }

    /// <summary>
    /// Returns true if the evaluation resulted in an error.
    /// </summary>
    public bool IsError => !string.IsNullOrEmpty(ErrorCode);

    /// <summary>
    /// A copy the caller may modify: a new result with its own metadata dictionary. The value
    /// and the metadata values are <see cref="JsonElement"/>s, which are immutable.
    /// </summary>
    internal EvaluationResult Copy() => new()
    {
        Value = Value,
        Variant = Variant,
        Reason = Reason,
        ErrorCode = ErrorCode,
        ErrorMessage = ErrorMessage,
        FlagMetadata = FlagMetadata != null ? new Dictionary<string, JsonElement>(FlagMetadata) : null,
    };
}

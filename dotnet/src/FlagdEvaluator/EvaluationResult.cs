using System.Text.Json;
using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// Contains the result of a flag evaluation. Every result the evaluator returns is the caller's:
/// changing it or its <see cref="FlagMetadata"/> does not affect later evaluations. The variant is
/// null when there is none; the metadata is an empty dictionary when there is none.
/// </summary>
public sealed class EvaluationResult
{
    [JsonPropertyName("value")]
    public JsonElement? Value { get; set; }

    [JsonPropertyName("variant")]
    public string? Variant { get; set; }

    [JsonPropertyName("reason")]
    public string Reason { get; set; } = "";

    [JsonPropertyName("errorCode")]
    public string? ErrorCode { get; set; }

    [JsonPropertyName("errorMessage")]
    public string? ErrorMessage { get; set; }

    [JsonPropertyName("flagMetadata")]
    public Dictionary<string, JsonElement> FlagMetadata
    {
        get => _flagMetadata ??= new();
        set => _flagMetadata = value;
    }

    private Dictionary<string, JsonElement>? _flagMetadata; // created on first access: most results carry none
    internal Dictionary<string, JsonElement>? RawMetadata => _flagMetadata;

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
        _flagMetadata = _flagMetadata is { Count: > 0 } m ? new Dictionary<string, JsonElement>(m) : null,
    };
}

/// <summary>
/// The details a typed evaluation returns (<c>EvaluateBoolean</c> and the others): the value
/// coerced to the requested type, or the caller's default when there is no value or an error.
/// The result is the caller's: changing it or its <see cref="FlagMetadata"/> does not affect later
/// evaluations.
/// </summary>
public sealed class EvaluationResult<T>
{
    /// <summary>The coerced value; the caller's default when there is no value or an error.</summary>
    public T Value { get; set; } = default!;

    /// <summary>The variant, null when there is none.</summary>
    public string? Variant { get; set; }

    public string Reason { get; set; } = "";

    /// <summary>Null on success.</summary>
    public string? ErrorCode { get; set; }

    /// <summary>Only set when there is an error.</summary>
    public string? ErrorMessage { get; set; }

    /// <summary>The flag's metadata; empty when there is none.</summary>
    public Dictionary<string, JsonElement> FlagMetadata
    {
        get => _flagMetadata ??= new();
        set => _flagMetadata = value;
    }

    private Dictionary<string, JsonElement>? _flagMetadata;

    /// <summary>Returns true if the evaluation resulted in an error.</summary>
    public bool IsError => !string.IsNullOrEmpty(ErrorCode);
}

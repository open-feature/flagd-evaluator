using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>
/// The result of <see cref="FlagEvaluator.UpdateState"/>: whether the configuration was accepted,
/// the error message when it was not, and the keys of the flags added, removed or changed. The
/// flag-set metadata is read with <see cref="FlagEvaluator.GetFlagSetMetadata"/>.
/// </summary>
public sealed class UpdateStateResult
{
    [JsonPropertyName("success")]
    public bool Success { get; init; }

    /// <summary>The error message when the update was rejected; null on success.</summary>
    [JsonPropertyName("error")]
    public string? Error { get; init; }

    /// <summary>Keys of the flags added, removed or changed; never null, empty on failure.</summary>
    [JsonPropertyName("changedFlags")]
    public IReadOnlyList<string> ChangedFlags { get; init; } = Array.Empty<string>();
}

using System.Text.Json.Serialization;

namespace FlagdEvaluator;

/// <summary>How <see cref="FlagEvaluator.UpdateState"/> checks a configuration against the flag schema.</summary>
public enum ValidationMode
{
    /// <summary>Validate during the load and reject an invalid configuration (the default).</summary>
    Strict = 0,

    /// <summary>
    /// Load without validation, so the configuration is served at once, and validate it in the
    /// background: errors go to <see cref="FlagEvaluatorOptions.ValidationWarningHandler"/>.
    /// </summary>
    Permissive = 1,

    /// <summary>No schema validation, for configurations validated upstream.</summary>
    Off = 2,
}

/// <summary>The schema errors background validation found in a configuration that is serving.</summary>
public sealed class ValidationWarnings
{
    internal ValidationWarnings(IReadOnlyList<ValidationError> errors) => Errors = errors;

    /// <summary>The errors; never empty.</summary>
    public IReadOnlyList<ValidationError> Errors { get; }

    /// <inheritdoc/>
    public override string ToString() => string.Join("; ", Errors);
}

/// <summary>One schema error: the JSON pointer of the offending value and what is wrong with it.</summary>
public sealed class ValidationError
{
    /// <summary>JSON pointer of the value, e.g. <c>/flags/my-flag/state</c>; empty for the whole configuration.</summary>
    [JsonPropertyName("path")]
    public string Path { get; init; } = "";

    [JsonPropertyName("message")]
    public string Message { get; init; } = "";

    /// <inheritdoc/>
    public override string ToString() => Path.Length == 0 ? Message : $"{Path}: {Message}";
}

/// <summary>The JSON of <c>validate_flags</c>.</summary>
internal sealed class ValidateResult
{
    [JsonPropertyName("valid")]
    public bool Valid { get; init; }

    [JsonPropertyName("errors")]
    public List<ValidationError>? Errors { get; init; }
}

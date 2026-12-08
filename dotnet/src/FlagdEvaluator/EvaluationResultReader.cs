using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Parses an evaluation result directly from UTF-8 bytes (a span over WASM linear memory), so the
/// result is never copied into a managed string first. Produces exactly what
/// <c>JsonSerializer.Deserialize&lt;EvaluationResult&gt;</c> does, with fewer allocations: the
/// reason and error code strings are shared constants, and boolean and null values reuse cached
/// <see cref="JsonElement"/>s instead of a <see cref="JsonDocument"/> per call.
/// </summary>
internal static class EvaluationResultReader
{
    private static readonly JsonElement True = JsonDocument.Parse("true").RootElement.Clone();
    private static readonly JsonElement False = JsonDocument.Parse("false").RootElement.Clone();

    // ResolutionReason and ErrorCode values of the core (src/types.rs), shared instead of allocated.
    private static readonly (byte[] Utf8, string Value)[] KnownStrings =
        new[]
        {
            "TARGETING_MATCH", "STATIC", "DEFAULT", "DISABLED", "ERROR", "FLAG_NOT_FOUND", "FALLBACK",
            "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL",
        }.Select(s => (System.Text.Encoding.UTF8.GetBytes(s), s)).ToArray();

    internal static EvaluationResult Read(ReadOnlySpan<byte> utf8)
    {
        var reader = new Utf8JsonReader(utf8, new JsonReaderOptions { MaxDepth = 256 });
        if (!reader.Read() || reader.TokenType != JsonTokenType.StartObject)
            throw new EvaluatorException("Failed to deserialize evaluation result: not a JSON object");

        var result = new EvaluationResult();
        while (reader.Read() && reader.TokenType == JsonTokenType.PropertyName)
        {
            if (reader.ValueTextEquals("value"u8))
            {
                reader.Read();
                result.Value = ReadValue(ref reader);
            }
            else if (reader.ValueTextEquals("variant"u8))
            {
                reader.Read();
                result.Variant = ReadString(ref reader)!;
            }
            else if (reader.ValueTextEquals("reason"u8))
            {
                reader.Read();
                result.Reason = ReadString(ref reader)!;
            }
            else if (reader.ValueTextEquals("errorCode"u8))
            {
                reader.Read();
                result.ErrorCode = ReadString(ref reader);
            }
            else if (reader.ValueTextEquals("errorMessage"u8))
            {
                reader.Read();
                result.ErrorMessage = ReadString(ref reader);
            }
            else if (reader.ValueTextEquals("flagMetadata"u8))
            {
                reader.Read();
                result.FlagMetadata = ReadMetadata(ref reader);
            }
            else
            {
                reader.Read();
                reader.Skip();
            }
        }
        return result;
    }

    private static JsonElement? ReadValue(ref Utf8JsonReader reader) => reader.TokenType switch
    {
        JsonTokenType.Null => null,
        JsonTokenType.True => True,
        JsonTokenType.False => False,
        _ => JsonElement.ParseValue(ref reader),
    };

    private static string? ReadString(ref Utf8JsonReader reader)
    {
        if (reader.TokenType == JsonTokenType.Null)
            return null;
        if (reader.TokenType != JsonTokenType.String)
            throw new EvaluatorException($"Failed to deserialize evaluation result: expected a string, got {reader.TokenType}");
        if (!reader.ValueIsEscaped && !reader.HasValueSequence)
        {
            var span = reader.ValueSpan;
            foreach (var (utf8, value) in KnownStrings)
            {
                if (span.SequenceEqual(utf8))
                    return value;
            }
        }
        return reader.GetString();
    }

    private static Dictionary<string, JsonElement>? ReadMetadata(ref Utf8JsonReader reader)
    {
        if (reader.TokenType == JsonTokenType.Null)
            return null;
        if (reader.TokenType != JsonTokenType.StartObject)
            throw new EvaluatorException($"Failed to deserialize evaluation result: flagMetadata is {reader.TokenType}");
        var metadata = new Dictionary<string, JsonElement>();
        while (reader.Read() && reader.TokenType == JsonTokenType.PropertyName)
        {
            var key = reader.GetString()!;
            reader.Read();
            metadata[key] = JsonElement.ParseValue(ref reader);
        }
        return metadata;
    }
}

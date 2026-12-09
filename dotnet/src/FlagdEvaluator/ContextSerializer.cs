using System.Buffers;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// The context keys a flag's targeting reads, prepared once per configuration: the keys to copy
/// from the caller's context with their pre-encoded JSON property names, and the encoded flag key.
/// </summary>
internal sealed class ContextFilter
{
    internal string[] Keys { get; }
    internal JsonEncodedText[] Names { get; }
    internal JsonEncodedText FlagKey { get; }

    internal ContextFilter(string flagKey, IEnumerable<string> requiredKeys)
    {
        // targetingKey and the $flagd enrichment are always written, separately.
        Keys = requiredKeys
            .Where(k => k != "targetingKey" && k != "$flagd.flagKey" && k != "$flagd.timestamp")
            .Distinct(StringComparer.Ordinal)
            .ToArray();
        Names = Keys.Select(k => JsonEncodedText.Encode(k)).ToArray();
        FlagKey = JsonEncodedText.Encode(flagKey);
    }
}

/// <summary>
/// Serializes the evaluation context to UTF-8 JSON, optionally filtered to the keys a flag uses.
/// Writes into a per-thread buffer with a per-thread <see cref="Utf8JsonWriter"/>, both reused, and
/// returns a span over that buffer: the caller copies it into WASM memory before the next call on
/// the same thread. No allocation per call for the supported value types.
/// </summary>
internal static class ContextSerializer
{
    private static readonly JsonEncodedText TargetingKey = JsonEncodedText.Encode("targetingKey");
    private static readonly JsonEncodedText Flagd = JsonEncodedText.Encode("$flagd");
    private static readonly JsonEncodedText FlagKeyName = JsonEncodedText.Encode("flagKey");
    private static readonly JsonEncodedText Timestamp = JsonEncodedText.Encode("timestamp");

    // The writer only ever writes well-formed objects here, so its structural validation is skipped.
    private static readonly JsonWriterOptions WriterOptions = new() { SkipValidation = true };

    [ThreadStatic]
    private static ArrayBufferWriter<byte>? t_buffer;

    [ThreadStatic]
    private static Utf8JsonWriter? t_writer;

    /// <summary>
    /// Serializes the whole context, enriched like <see cref="SerializeFiltered"/>: every key but
    /// targetingKey and <c>$flagd</c> (a caller's <c>$flagd</c> is replaced, as the module does),
    /// then targetingKey ("" when absent) and the <c>$flagd</c> enrichment. For flags whose
    /// required context keys are unknown.
    /// </summary>
    internal static ReadOnlySpan<byte> SerializeEnriched(Dictionary<string, object?> context, string flagKey)
    {
        var (buffer, writer) = Rent();
        writer.WriteStartObject();
        foreach (var (key, value) in context)
        {
            if (key == "targetingKey" || key == "$flagd")
                continue;
            writer.WritePropertyName(key);
            WriteValue(writer, value);
        }

        writer.WritePropertyName(TargetingKey);
        if (context.TryGetValue("targetingKey", out var tk))
            WriteValue(writer, tk);
        else
            writer.WriteStringValue(""u8);

        writer.WriteStartObject(Flagd);
        writer.WriteString(FlagKeyName, flagKey);
        writer.WriteNumber(Timestamp, DateTimeOffset.UtcNow.ToUnixTimeSeconds());
        writer.WriteEndObject();

        writer.WriteEndObject();
        writer.Flush();
        return buffer.WrittenSpan;
    }

    /// <summary>
    /// Serializes a filtered context: only the flag's required keys, targetingKey ("" when absent)
    /// and the <c>$flagd</c> enrichment (flagKey, timestamp).
    /// </summary>
    internal static ReadOnlySpan<byte> SerializeFiltered(Dictionary<string, object?> context, ContextFilter filter)
    {
        var (buffer, writer) = Rent();
        writer.WriteStartObject();

        var keys = filter.Keys;
        for (int i = 0; i < keys.Length; i++)
        {
            if (context.TryGetValue(keys[i], out var value))
            {
                writer.WritePropertyName(filter.Names[i]);
                WriteValue(writer, value);
            }
        }

        writer.WritePropertyName(TargetingKey);
        if (context.TryGetValue("targetingKey", out var tk))
            WriteValue(writer, tk);
        else
            writer.WriteStringValue(""u8);

        writer.WriteStartObject(Flagd);
        writer.WriteString(FlagKeyName, filter.FlagKey);
        writer.WriteNumber(Timestamp, DateTimeOffset.UtcNow.ToUnixTimeSeconds());
        writer.WriteEndObject();

        writer.WriteEndObject();
        writer.Flush();
        return buffer.WrittenSpan;
    }

    private static (ArrayBufferWriter<byte> Buffer, Utf8JsonWriter Writer) Rent()
    {
        var buffer = t_buffer ??= new ArrayBufferWriter<byte>(512);
        buffer.Clear();
        var writer = t_writer;
        if (writer == null)
            t_writer = writer = new Utf8JsonWriter(buffer, WriterOptions);
        else
            writer.Reset(buffer);
        return (buffer, writer);
    }

    private static void WriteValue(Utf8JsonWriter writer, object? value)
    {
        switch (value)
        {
            case null:
                writer.WriteNullValue();
                break;
            case bool b:
                writer.WriteBooleanValue(b);
                break;
            case string s:
                writer.WriteStringValue(s);
                break;
            case int i:
                writer.WriteNumberValue(i);
                break;
            case long l:
                writer.WriteNumberValue(l);
                break;
            case double d:
                writer.WriteNumberValue(d);
                break;
            case float f:
                writer.WriteNumberValue(f);
                break;
            case decimal dec:
                writer.WriteNumberValue(dec);
                break;
            case JsonElement je:
                je.WriteTo(writer);
                break;
            default:
                // Fall back to JsonSerializer for complex types
                JsonSerializer.Serialize(writer, value, value.GetType());
                break;
        }
    }
}

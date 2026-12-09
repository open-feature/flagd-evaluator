using System.Buffers;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// The context keys a flag's targeting reads, prepared once per configuration: the keys to copy
/// from the caller's context with their pre-encoded JSON property names.
/// </summary>
internal sealed class ContextFilter
{
    internal string[] Keys { get; }
    internal JsonEncodedText[] Names { get; }

    internal ContextFilter(IEnumerable<string> requiredKeys)
    {
        // $flagd is the module's (it never lists it); keys that merely start with "$flagd" are
        // user keys.
        Keys = requiredKeys
            .Where(k => k != "$flagd")
            .Distinct(StringComparer.Ordinal)
            .ToArray();
        Names = Keys.Select(k => JsonEncodedText.Encode(k)).ToArray();
    }
}

/// <summary>
/// Serializes the evaluation context to UTF-8 JSON, optionally filtered to the keys a flag uses.
/// Writes into a per-thread buffer with a per-thread <see cref="Utf8JsonWriter"/>, both reused, and
/// returns a span over that buffer: the caller copies it into WASM memory before the next call on
/// the same thread. No allocation per call for the supported value types.
/// <para>
/// No <c>$flagd</c> and no default targetingKey are written: the module adds
/// <c>$flagd.flagKey</c>, <c>$flagd.timestamp</c> (passed as an export argument) and
/// <c>targetingKey: ""</c> when absent, replacing a caller's <c>$flagd</c>.
/// </para>
/// </summary>
internal static class ContextSerializer
{
    // The writer only ever writes well-formed objects here, so its structural validation is skipped.
    private static readonly JsonWriterOptions WriterOptions = new() { SkipValidation = true };

    [ThreadStatic]
    private static ArrayBufferWriter<byte>? t_buffer;

    [ThreadStatic]
    private static Utf8JsonWriter? t_writer;

    /// <summary>
    /// Serializes the whole context but a caller's <c>$flagd</c> (the module replaces it anyway).
    /// For flags whose required context keys are unknown.
    /// </summary>
    internal static ReadOnlySpan<byte> SerializeFull(Dictionary<string, object?> context)
    {
        var (buffer, writer) = Rent();
        writer.WriteStartObject();
        foreach (var (key, value) in context)
        {
            if (key == "$flagd")
                continue;
            writer.WritePropertyName(key);
            WriteValue(writer, value);
        }
        writer.WriteEndObject();
        writer.Flush();
        return buffer.WrittenSpan;
    }

    /// <summary>Serializes a filtered context: only the flag's required keys.</summary>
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

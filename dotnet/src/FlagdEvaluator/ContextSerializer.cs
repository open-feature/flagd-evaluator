using System.Buffers;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// The context keys a flag's targeting reads, prepared once per configuration: the keys to copy
/// from the caller's context with their pre-encoded JSON property names.
/// </summary>
internal sealed class ContextFilter
{
    /// <summary>
    /// The most keys a filter walks without an index: a context smaller than that costs as much to
    /// walk as the filter.
    /// </summary>
    internal const int SmallFilter = 8;

    internal string[] Keys { get; }
    internal JsonEncodedText[] Names { get; }

    /// <summary>
    /// Each of <see cref="Keys"/> with its position, for filters of more than
    /// <see cref="SmallFilter"/> keys: a context with fewer keys than the filter is walked instead
    /// of the filter (#343). Null for small filters.
    /// </summary>
    internal Dictionary<string, int>? Index { get; }

    internal ContextFilter(IEnumerable<string> requiredKeys)
    {
        // $flagd is the module's (it never lists it); keys that merely start with "$flagd" are
        // user keys.
        Keys = requiredKeys
            .Where(k => k != "$flagd")
            .Distinct(StringComparer.Ordinal)
            .ToArray();
        Names = Keys.Select(k => JsonEncodedText.Encode(k)).ToArray();
        if (Keys.Length > SmallFilter)
        {
            Index = new Dictionary<string, int>(Keys.Length, StringComparer.Ordinal);
            for (int i = 0; i < Keys.Length; i++)
                Index[Keys[i]] = i;
        }
    }
}

/// <summary>
/// Serializes the evaluation context to UTF-8 JSON, optionally filtered to the keys a flag uses.
/// Writes into a per-thread buffer with a per-thread <see cref="Utf8JsonWriter"/>, both reused, and
/// returns a span over that buffer: the caller copies it into WASM memory before the next call on
/// the same thread. No allocation per call for the supported value types.
/// <para>
/// No <c>$flagd</c> and no default targetingKey are written: the module adds
/// <c>$flagd.flagKey</c> and <c>$flagd.timestamp</c> (passed as an export argument),
/// replacing a caller's <c>$flagd</c>; an absent targetingKey stays absent.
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
        if (filter.Index is { } index && context.Count < keys.Length && IsOrdinal(context.Comparer))
        {
            // Walk the smaller side (#343): a rule may read thousands of keys of a context that has
            // two. The filter positions of the context's keys, sorted, write the same document as
            // the filter walk below. Only for an ordinal dictionary: another comparer (e.g. one
            // that ignores case) finds keys the filter's own lookup would not.
            Span<int> stack = stackalloc int[16];
            int[]? rented = context.Count > stack.Length ? ArrayPool<int>.Shared.Rent(context.Count) : null;
            Span<int> found = rented != null ? rented.AsSpan() : stack;
            int n = 0;
            foreach (var key in context.Keys)
            {
                if (index.TryGetValue(key, out var i))
                    found[n++] = i;
            }
            found = found[..n];
            found.Sort();
            foreach (var i in found)
            {
                writer.WritePropertyName(filter.Names[i]);
                WriteValue(writer, context[keys[i]]);
            }
            if (rented != null)
                ArrayPool<int>.Shared.Return(rented);
        }
        else
        {
            for (int i = 0; i < keys.Length; i++)
            {
                if (context.TryGetValue(keys[i], out var value))
                {
                    writer.WritePropertyName(filter.Names[i]);
                    WriteValue(writer, value);
                }
            }
        }

        writer.WriteEndObject();
        writer.Flush();
        return buffer.WrittenSpan;
    }

    /// <summary>Whether a dictionary with this comparer matches keys as the filter's index does.</summary>
    private static bool IsOrdinal(IEqualityComparer<string> comparer) =>
        ReferenceEquals(comparer, EqualityComparer<string>.Default) || ReferenceEquals(comparer, StringComparer.Ordinal);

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

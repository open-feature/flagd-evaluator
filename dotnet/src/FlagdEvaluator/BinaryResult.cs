using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// One flag's entry of the variant table: the variant names and values in the core's order (sorted
/// byte-wise over UTF-8; a binary result's variant index points into them) and the metadata of its
/// results without an error. Immutable once built; shared by all evaluations of the flag.
/// </summary>
internal sealed class FlagTableEntry
{
    internal string[] Names { get; }
    internal JsonElement?[] Values { get; }
    internal Dictionary<string, JsonElement>? Metadata { get; }

    internal FlagTableEntry(string[] names, JsonElement?[] values, Dictionary<string, JsonElement>? metadata)
    {
        Names = names;
        Values = values;
        Metadata = metadata is { Count: > 0 } ? metadata : null;
    }
}

/// <summary>
/// The binary evaluation result (issue #136, ARCHITECTURE.md "Binary Evaluation Result"): decodes
/// the i32 code of <c>evaluate_by_index_bin</c>, <c>eval_cached_bin</c> and <c>eval_compile_bin</c>
/// and rebuilds the <see cref="EvaluationResult"/> the core would otherwise serialize, from the flag's
/// <see cref="FlagTableEntry"/>.
/// </summary>
internal static class BinaryResult
{
    internal const int VariantMask = 0x00FF_FFFF;
    internal const int NoVariant = VariantMask;
    internal const int HasMessage = 1 << 30;
    internal const int CacheMiss = (7 << 24) | NoVariant;

    // Code 5 is the core's FALLBACK (no variant determined), reported as DEFAULT (see
    // ReportedReason).
    private static readonly string[] Reasons =
        ["STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "ERROR", "DEFAULT"];

    /// <summary>
    /// The reason the wrapper reports for a reason of the core: FALLBACK (no variant determined,
    /// no value, the caller's default applies) is reported as DEFAULT, as .NET Flagd.Core does;
    /// every other reason as is. Applies to the core's own reasons only, never to a
    /// <c>resolve</c> rule's reason.
    /// </summary>
    internal static string ReportedReason(string reason) => reason == "FALLBACK" ? "DEFAULT" : reason;

    private static readonly string?[] ErrorCodes =
        [null, "FLAG_NOT_FOUND", "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL", "INVALID_CONTEXT"];

    /// <summary>
    /// Rebuilds the result. <paramref name="message"/> is called only when the code has a message
    /// (bit 30); it must read it before the next evaluation call on the instance. With an error
    /// code the message is the error message. Without one it is the extras of a <c>resolve</c>
    /// result, <c>{"reason":…,"metadata":{…}}</c>: the reason replaces the reported reason as is
    /// (the base reason in the code is already mapped), and the metadata is merged over a copy of
    /// the table's.
    /// </summary>
    internal static EvaluationResult Decode(int code, FlagTableEntry entry, string? message) =>
        Decode(code, entry, (code & HasMessage) == 0 ? NoMessage : () => message ?? "");

    private static readonly Func<string> NoMessage = () => throw new EvaluatorException("binary result has no message");

    internal static EvaluationResult Decode(int code, FlagTableEntry entry, Func<string> message)
    {
        if (code < 0)
            throw new EvaluatorException($"Invalid binary evaluation result {code:X8}");
        int reason = (code >> 24) & 0x7;
        int error = (code >> 27) & 0x7;
        int index = code & VariantMask;
        if (reason >= Reasons.Length || error >= ErrorCodes.Length)
            throw new EvaluatorException($"Invalid binary evaluation result {code:X8}");

        var result = new EvaluationResult
        {
            Reason = Reasons[reason],
            ErrorCode = ErrorCodes[error],
        };
        if (index != NoVariant)
        {
            if (index >= entry.Names.Length)
                throw new EvaluatorException($"Binary evaluation result variant index {index} out of range ({entry.Names.Length} variants)");
            result.Variant = entry.Names[index];
            result.Value = entry.Values[index];
        }
        bool extras = (code & HasMessage) != 0 && error == 0;
        if ((code & HasMessage) != 0 && error != 0)
            result.ErrorMessage = message();
        // STATIC, DEFAULT, TARGETING_MATCH, DISABLED and FALLBACK carry the metadata (ERROR does
        // not). A copy per result: the caller may mutate the dictionary.
        if (reason != 4 && entry.Metadata != null)
            result.FlagMetadata = new Dictionary<string, JsonElement>(entry.Metadata);
        if (extras)
            ApplyExtras(result, message());
        return result;
    }

    /// <summary>
    /// Applies the extras of a <c>resolve</c> result: its reason replaces the result's, its
    /// metadata is merged over the result's (rule keys win).
    /// </summary>
    private static void ApplyExtras(EvaluationResult result, string json)
    {
        JsonDocument doc;
        try
        {
            doc = JsonDocument.Parse(json);
        }
        catch (JsonException e)
        {
            throw new EvaluatorException($"Invalid resolve extras in binary evaluation result: {e.Message}");
        }
        using (doc)
        {
            var root = doc.RootElement;
            if (root.ValueKind != JsonValueKind.Object)
                throw new EvaluatorException("Invalid resolve extras in binary evaluation result: not an object");
            if (root.TryGetProperty("reason", out var reason))
            {
                result.Reason = reason.ValueKind == JsonValueKind.String
                    ? reason.GetString()!
                    : throw new EvaluatorException("Invalid resolve extras in binary evaluation result: reason is not a string");
            }
            if (root.TryGetProperty("metadata", out var metadata))
            {
                if (metadata.ValueKind != JsonValueKind.Object)
                    throw new EvaluatorException("Invalid resolve extras in binary evaluation result: metadata is not an object");
                var merged = result.FlagMetadata ?? new Dictionary<string, JsonElement>();
                foreach (var p in metadata.EnumerateObject())
                    merged[p.Name] = p.Value.Clone();
                result.FlagMetadata = merged;
            }
        }
    }

    /// <summary>
    /// Parses the <c>variant_table</c> export's JSON: one entry per flag index, in index order.
    /// </summary>
    internal static FlagTableEntry[] ParseVariantTable(ReadOnlySpan<byte> json)
    {
        using var doc = JsonDocument.Parse(json.ToArray());
        if (doc.RootElement.ValueKind != JsonValueKind.Array)
            throw new EvaluatorException("variant_table did not return a JSON array");
        var table = new FlagTableEntry[doc.RootElement.GetArrayLength()];
        int i = 0;
        foreach (var flag in doc.RootElement.EnumerateArray())
        {
            var variants = flag.GetProperty("variants");
            var names = new string[variants.GetArrayLength()];
            var values = new JsonElement?[names.Length];
            int v = 0;
            foreach (var pair in variants.EnumerateArray())
            {
                names[v] = pair[0].GetString() ?? throw new EvaluatorException("variant_table: variant name is not a string");
                values[v] = AsValue(pair[1]);
                v++;
            }
            table[i++] = new FlagTableEntry(names, values,
                flag.TryGetProperty("flagMetadata", out var meta) ? AsMetadata(meta) : null);
        }
        return table;
    }

    /// <summary>
    /// The table entry of a compile-cache flag, from its <c>prepare_flags</c> payload: the
    /// <c>variants</c> object in payload order (the core writes it sorted byte-wise over UTF-8, and
    /// System.Text.Json keeps the order) and the payload's <c>metadata</c>.
    /// </summary>
    internal static FlagTableEntry FromPayload(byte[] payload)
    {
        using var doc = JsonDocument.Parse(payload);
        var root = doc.RootElement;
        var names = new List<string>();
        var values = new List<JsonElement?>();
        if (root.TryGetProperty("variants", out var variants) && variants.ValueKind == JsonValueKind.Object)
        {
            foreach (var p in variants.EnumerateObject())
            {
                names.Add(p.Name);
                values.Add(AsValue(p.Value));
            }
        }
        return new FlagTableEntry(names.ToArray(), values.ToArray(),
            root.TryGetProperty("metadata", out var meta) ? AsMetadata(meta) : null);
    }

    // JSON null is "no value" (as JsonSerializer reads "value": null into a JsonElement?).
    private static JsonElement? AsValue(JsonElement e) => e.ValueKind == JsonValueKind.Null ? null : e.Clone();

    private static Dictionary<string, JsonElement>? AsMetadata(JsonElement meta)
    {
        if (meta.ValueKind != JsonValueKind.Object)
            return null;
        var d = new Dictionary<string, JsonElement>();
        foreach (var p in meta.EnumerateObject())
            d[p.Name] = p.Value.Clone();
        return d;
    }
}

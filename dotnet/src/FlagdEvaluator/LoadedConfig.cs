using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// The <c>load_flags</c> export's response, read into what the host builds its caches from: the
/// update fields (pre-evaluated results, required context keys, flag indices, flag-set metadata),
/// the variant table by flag index, and each flag's definition hash. The response lists one entry
/// per flag in index order: <c>{"key", "hash", "variants": [[name, value], ...], "flagMetadata"?,
/// "preEvaluated"?, "requiredContextKeys"?}</c>.
/// </summary>
internal sealed class LoadedConfig
{
    /// <summary>Success or the rejection's error, and the data of the caches.</summary>
    internal UpdateStateResponse Response { get; private init; } = new();

    /// <summary>The variant table, by flag index (empty for a rejection).</summary>
    internal FlagTableEntry[] Table { get; private init; } = Array.Empty<FlagTableEntry>();

    /// <summary>Definition hash of every flag, for changedFlags (empty for a rejection).</summary>
    internal Dictionary<string, string> Hashes { get; private init; } = new();

    internal static LoadedConfig Parse(string json)
    {
        using var doc = JsonDocument.Parse(json);
        var root = doc.RootElement;
        if (!root.TryGetProperty("success", out var success) || success.ValueKind != JsonValueKind.True)
        {
            return new LoadedConfig
            {
                Response = new UpdateStateResponse
                {
                    Success = false,
                    Error = root.TryGetProperty("error", out var error) && error.ValueKind == JsonValueKind.String
                        ? error.GetString()
                        : "load_flags returned success=false",
                },
            };
        }

        var flags = root.GetProperty("flags");
        int count = flags.GetArrayLength();
        var table = new FlagTableEntry[count];
        var hashes = new Dictionary<string, string>(count);
        var indices = new Dictionary<string, uint>(count);
        var preEvaluated = new Dictionary<string, EvaluationResult>();
        var required = new Dictionary<string, List<string>>();
        uint index = 0;
        foreach (var flag in flags.EnumerateArray())
        {
            var key = flag.GetProperty("key").GetString()
                ?? throw new EvaluatorException("load_flags: flag key is not a string");
            if (!hashes.TryAdd(key, flag.GetProperty("hash").GetString() ?? ""))
                throw new EvaluatorException($"load_flags returned flag {key} twice");
            indices[key] = index;
            table[index] = BinaryResult.TableEntry(flag);
            if (flag.TryGetProperty("preEvaluated", out var pre))
                preEvaluated[key] = pre.Deserialize<EvaluationResult>()
                    ?? throw new EvaluatorException($"load_flags: no pre-evaluated result for {key}");
            if (flag.TryGetProperty("requiredContextKeys", out var keys))
                required[key] = keys.Deserialize<List<string>>() ?? new List<string>();
            index++;
        }

        Dictionary<string, JsonElement>? flagSetMetadata = null;
        if (root.TryGetProperty("flagSetMetadata", out var meta) && meta.ValueKind == JsonValueKind.Object)
        {
            flagSetMetadata = new Dictionary<string, JsonElement>();
            foreach (var p in meta.EnumerateObject())
                flagSetMetadata[p.Name] = p.Value.Clone();
        }

        return new LoadedConfig
        {
            Response = new UpdateStateResponse
            {
                Success = true,
                PreEvaluated = preEvaluated,
                RequiredContextKeys = required,
                FlagIndices = indices,
                FlagSetMetadata = flagSetMetadata,
            },
            Table = table,
            Hashes = hashes,
        };
    }

    /// <summary>
    /// The flags added, removed, or with a different definition hash from <paramref name="old"/>
    /// to <paramref name="hashes"/>, sorted by Unicode code point (the byte order of their UTF-8
    /// keys, as every wrapper sorts them); every flag when there is no old configuration.
    /// </summary>
    internal static string[] ChangedFlags(IReadOnlyDictionary<string, string>? old, IReadOnlyDictionary<string, string> hashes)
    {
        var changed = new List<string>();
        foreach (var (key, hash) in hashes)
        {
            if (old == null || !old.TryGetValue(key, out var prev) || prev != hash)
                changed.Add(key);
        }
        if (old != null)
        {
            foreach (var key in old.Keys)
            {
                if (!hashes.ContainsKey(key))
                    changed.Add(key);
            }
        }
        changed.Sort(CompareCodePoints);
        return changed.ToArray();
    }

    /// <summary>
    /// Orders strings by Unicode code point, which is the byte order of their UTF-8 encoding.
    /// <see cref="StringComparer.Ordinal"/> orders by UTF-16 code unit, which differs for keys
    /// that mix characters U+E000 to U+FFFF with characters above U+FFFF.
    /// </summary>
    internal static int CompareCodePoints(string? a, string? b)
    {
        if (a == null || b == null)
            return a == null ? (b == null ? 0 : -1) : 1;
        int i = 0, j = 0;
        while (i < a.Length && j < b.Length)
        {
            int ca = CodePointAt(a, i, out int la);
            int cb = CodePointAt(b, j, out int lb);
            if (ca != cb)
                return ca.CompareTo(cb);
            i += la;
            j += lb;
        }
        return (a.Length - i).CompareTo(b.Length - j);
    }

    /// <summary>The code point at <paramref name="i"/> and its length in UTF-16 units (a lone surrogate is itself).</summary>
    private static int CodePointAt(string s, int i, out int length)
    {
        if (char.IsHighSurrogate(s[i]) && i + 1 < s.Length && char.IsLowSurrogate(s[i + 1]))
        {
            length = 2;
            return char.ConvertToUtf32(s[i], s[i + 1]);
        }
        length = 1;
        return s[i];
    }
}

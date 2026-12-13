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
    /// to <paramref name="hashes"/>, sorted ordinally; every flag when there is no old
    /// configuration.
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
        changed.Sort(StringComparer.Ordinal);
        return changed.ToArray();
    }
}

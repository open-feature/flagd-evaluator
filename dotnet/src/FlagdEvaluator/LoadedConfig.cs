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

    /// <summary>The response's flag keys, in the order of its entries.</summary>
    internal string[] Keys { get; private init; } = Array.Empty<string>();

    /// <summary>
    /// The reuse token records of the response's flags (24 bytes each, in entry order), from
    /// <c>take_load_tokens</c>; empty when there are none.
    /// </summary>
    internal byte[] Records { get; set; } = Array.Empty<byte>();

    /// <summary>
    /// After an incremental load: the configuration it loaded, from <c>take_load_reduced</c> (#362):
    /// the changed and new flags plus every non-flag top-level member, as JSON. Null otherwise.
    /// </summary>
    internal byte[]? Reduced { get; set; }

    /// <summary>
    /// An incremental <c>load_flags_since</c> response (#330): its entries are the loaded flags only,
    /// at the <see cref="At"/> indices; the flags held at the <see cref="Stale"/> indices are gone or
    /// replaced, and the configuration has <see cref="Count"/> flags.
    /// </summary>
    internal bool Incremental { get; private init; }
    internal uint[] Stale { get; private init; } = Array.Empty<uint>();
    internal uint[] At { get; private init; } = Array.Empty<uint>();
    internal int Count { get; private init; }

    /// <summary>Bytes of a reuse token record.</summary>
    internal const int TokenRecord = 24;

    /// <summary>
    /// The token records of a whole load, one per flag in index order; empty when they are absent
    /// or do not match the flags (the next update then loads whole).
    /// </summary>
    internal byte[] WholeTokens() =>
        Table.Length > 0 && Records.Length == TokenRecord * Table.Length ? Records : Array.Empty<byte>();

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
        var keyList = new string[count];
        var hashes = new Dictionary<string, string>(count);
        var indices = new Dictionary<string, uint>(count);
        var preEvaluated = new Dictionary<string, EvaluationResult>();
        var required = new Dictionary<string, List<string>>();
        // Each entry's list by position: an entry with requiredContextKeysOf
        // shares the list of the earlier entry that wrote it (#365).
        var lists = new List<string>?[count];
        uint index = 0;
        foreach (var flag in flags.EnumerateArray())
        {
            var key = flag.GetProperty("key").GetString()
                ?? throw new EvaluatorException("load_flags: flag key is not a string");
            if (!hashes.TryAdd(key, flag.GetProperty("hash").GetString() ?? ""))
                throw new EvaluatorException($"load_flags returned flag {key} twice");
            indices[key] = index;
            keyList[index] = key;
            table[index] = BinaryResult.TableEntry(flag);
            if (flag.TryGetProperty("preEvaluated", out var pre))
                preEvaluated[key] = pre.Deserialize<EvaluationResult>()
                    ?? throw new EvaluatorException($"load_flags: no pre-evaluated result for {key}");
            if (flag.TryGetProperty("requiredContextKeys", out var keys))
                required[key] = lists[index] = keys.Deserialize<List<string>>() ?? new List<string>();
            else if (flag.TryGetProperty("requiredContextKeysOf", out var of))
            {
                int at = of.GetInt32();
                if (at < 0 || at >= index || lists[at] is not { } list)
                    throw new EvaluatorException($"load_flags: flag {key} refers to the keys of entry {at}");
                required[key] = list;
            }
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
            Keys = keyList,
            Incremental = root.TryGetProperty("incremental", out var inc) && inc.ValueKind == JsonValueKind.True,
            Stale = Indices(root, "stale"),
            At = Indices(root, "at"),
            Count = root.TryGetProperty("count", out var n) && n.ValueKind == JsonValueKind.Number ? n.GetInt32() : -1,
        };
    }

    private static uint[] Indices(JsonElement root, string name)
    {
        if (!root.TryGetProperty(name, out var array) || array.ValueKind != JsonValueKind.Array)
            return Array.Empty<uint>();
        var indices = new uint[array.GetArrayLength()];
        int i = 0;
        foreach (var e in array.EnumerateArray())
            indices[i++] = e.GetUInt32();
        return indices;
    }

    /// <summary>
    /// The caches after an incremental load (#330), as Go's <c>mergeLoad</c>: the flags of
    /// <paramref name="cur"/> not at the <see cref="Stale"/> indices, in their order, and the loaded
    /// flags at their <see cref="At"/> indices, with the reuse token records merged the same way.
    /// The flag-set metadata is <paramref name="cur"/>'s (a changed one reuses nothing, so it never
    /// loads incrementally). Throws <see cref="EvaluatorException"/> on an inconsistent response.
    /// </summary>
    internal (CacheSnapshot Cache, byte[] Tokens) Merge(CacheSnapshot cur, byte[] curTokens, ulong generation)
    {
        int n = cur.VariantTable.Length, count = Count;
        if (!Incremental || At.Length != Keys.Length || Records.Length != TokenRecord * Keys.Length
            || curTokens.Length != TokenRecord * n || count != n - Stale.Length + Keys.Length || cur.Hashes == null)
            throw new EvaluatorException("load_flags_since: inconsistent incremental response");
        var keys = new string[n];
        foreach (var (key, i) in cur.FlagIndices)
        {
            if (i >= n)
                throw new EvaluatorException("load_flags_since: inconsistent incremental response");
            keys[i] = key;
        }
        var preEvaluated = new Dictionary<string, EvaluationResult>(cur.PreEvaluated);
        var filters = new Dictionary<string, ContextFilter>(cur.ContextFilters);
        var hashes = new Dictionary<string, string>(cur.Hashes);
        var flagIndices = new Dictionary<string, uint>(count);
        var table = new FlagTableEntry?[count];
        var tokens = new byte[TokenRecord * count];

        var stale = new bool[n];
        foreach (var i in Stale)
        {
            if (i >= n || stale[i])
                throw new EvaluatorException($"load_flags_since: stale index {i} of {n}");
            stale[i] = true;
            preEvaluated.Remove(keys[i]);
            filters.Remove(keys[i]);
            hashes.Remove(keys[i]);
        }
        var shared = new SharedFilters();
        for (int j = 0; j < Keys.Length; j++)
        {
            var key = Keys[j];
            uint i = At[j];
            if (i >= count || table[i] != null)
                throw new EvaluatorException($"load_flags_since: index {i} of {count}");
            table[i] = Table[j];
            Records.AsSpan(TokenRecord * j, TokenRecord).CopyTo(tokens.AsSpan(TokenRecord * (int)i));
            flagIndices[key] = i;
            hashes[key] = Hashes[key];
            if (Response.PreEvaluated!.TryGetValue(key, out var pre))
            {
                pre.Reason = BinaryResult.ReportedReason(pre.Reason);
                preEvaluated[key] = pre.Copy();
            }
            if (Response.RequiredContextKeys!.TryGetValue(key, out var required))
                filters[key] = shared.For(required);
        }
        int slot = 0;
        for (int i = 0; i < n; i++)
        {
            if (stale[i])
                continue;
            while (slot < count && table[slot] != null)
                slot++;
            if (slot == count)
                throw new EvaluatorException("load_flags_since: more kept flags than indices");
            table[slot] = cur.VariantTable[i];
            curTokens.AsSpan(TokenRecord * i, TokenRecord).CopyTo(tokens.AsSpan(TokenRecord * slot));
            flagIndices[keys[i]] = (uint)slot;
            slot++;
        }
        if (flagIndices.Count != count || hashes.Count != count)
            throw new EvaluatorException("load_flags_since: inconsistent incremental response");
        var cache = new CacheSnapshot
        {
            Generation = generation,
            PreEvaluated = preEvaluated,
            ContextFilters = filters,
            FlagIndices = flagIndices,
            VariantTable = table!,
            Hashes = hashes,
            FlagSetMetadata = cur.FlagSetMetadata,
            NotFoundMetadata = cur.NotFoundMetadata,
        };
        return (cache, tokens);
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

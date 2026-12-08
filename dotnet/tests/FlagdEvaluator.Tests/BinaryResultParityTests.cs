using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Parity of the binary evaluation result with the JSON result (issue #136, ARCHITECTURE.md
/// "Binary Evaluation Result"): every flag of every testbed flag file, the evaluator testkit flags
/// and the edge cases of tests/binary_result_tests.rs, against every context of
/// tests/fixtures/binary-result-contexts.json, evaluated through the binary path and the JSON path
/// in both modes (stateful and compile cache). Results must be equal field for field, metadata
/// compared as a map.
/// </summary>
public class BinaryResultParityTests
{
    // Same flags as edge_case_config() in tests/binary_result_tests.rs.
    private const string EdgeCases = """
    {
      "metadata": {"flagSetId": "edge", "version": 3, "$internal": "hidden"},
      "flags": {
        "disabled": {"state": "DISABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on", "metadata": {"owner": "a"}},
        "static-no-default": {"state": "ENABLED", "variants": {"on": true, "off": false}},
        "targeting-null-no-default": {"state": "ENABLED", "variants": {"on": true, "off": false},
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", null]}},
        "targeting-null-default": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", null]}},
        "unknown-variant": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "nope", "on"]}},
        "empty-variant-default": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "", "on"]}},
        "empty-variant-no-default": {"state": "ENABLED", "variants": {"on": true, "off": false},
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "", "on"]}},
        "non-string-variant-names": {"state": "ENABLED", "variants": {"1": "one", "true": "yes", "2.5": "two and a half"}, "defaultVariant": "1",
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, true, {"if": [{"==": [{"var": "tier"}, "basic"]}, 2.5, 1]}]}},
        "objects-and-metadata": {"state": "ENABLED",
          "variants": {"a": {"nested": {"list": [1, 2.5, "x", null], "deep": {"k": true}}}, "b": [1, 2, 3], "z": null,
                       "big": 12345678901234567890, "neg": -1.5e300},
          "defaultVariant": "a", "metadata": {"owner": "b", "version": 7, "flagSetId": "override"},
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "b",
            {"if": [{"==": [{"var": "tier"}, "basic"]}, "big", {"if": [{"==": [{"var": "color"}, "red"]}, "z", "neg"]}]}]}},
        "unicode-variants": {"state": "ENABLED", "variants": {"é": 1, "😀": 2, "Ａ": 3, "Z": 4}, "defaultVariant": "Z",
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "😀",
            {"if": [{"==": [{"var": "tier"}, "basic"]}, "Ａ", "é"]}]}},
        "fractional": {"state": "ENABLED", "variants": {"red": "r", "blue": "b", "green": "g"}, "defaultVariant": "red",
          "targeting": {"fractional": [["red", 33], ["blue", 33], ["green", 34]]}},
        "full-context": {"state": "ENABLED", "variants": {"some": 1, "none": 0}, "defaultVariant": "none",
          "targeting": {"if": [{"var": ""}, "some", "none"]}},
        "operator-error": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
          "targeting": {"throw": "boom"}}
      }
    }
    """;

    private static string RepoRoot()
    {
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null && !File.Exists(Path.Combine(dir.FullName, "tests", "fixtures", "binary-result-contexts.json")))
            dir = dir.Parent;
        return dir?.FullName ?? throw new InvalidOperationException("repository root not found");
    }

    public static TheoryData<string, bool> Configs()
    {
        var root = RepoRoot();
        var flags = Path.Combine(root, "testbed", "flags");
        if (!Directory.Exists(flags))
            throw new InvalidOperationException("testbed submodule missing: run `git submodule update --init testbed`");
        var data = new TheoryData<string, bool>();
        var files = Directory.GetFiles(flags, "*.json").OrderBy(f => f, StringComparer.Ordinal)
            .Append(Path.Combine(root, "testbed", "evaluator", "flags", "testkit-flags.json"))
            .Select(f => Path.GetRelativePath(root, f))
            .Append("edge-cases");
        foreach (var file in files)
        {
            data.Add(file, false);
            data.Add(file, true);
        }
        return data;
    }

    private static List<Dictionary<string, object?>> Contexts()
    {
        var text = File.ReadAllText(Path.Combine(RepoRoot(), "tests", "fixtures", "binary-result-contexts.json"));
        using var doc = JsonDocument.Parse(text);
        var contexts = new List<Dictionary<string, object?>>();
        foreach (var ctx in doc.RootElement.EnumerateArray())
            contexts.Add(ctx.EnumerateObject().ToDictionary(p => p.Name, p => (object?)p.Value.Clone()));
        contexts.Add(null!); // no context at all
        return contexts;
    }

    private static string Canonical(EvaluationResult r) => Sort(JsonNode.Parse(JsonSerializer.Serialize(r)))?.ToJsonString() ?? "null";

    private static JsonNode? Sort(JsonNode? n) => n switch
    {
        JsonObject o => new JsonObject(o.OrderBy(p => p.Key, StringComparer.Ordinal)
            .Select(p => KeyValuePair.Create(p.Key, Sort(p.Value)))),
        JsonArray a => new JsonArray(a.Select(Sort).ToArray()),
        null => null,
        _ => n.DeepClone(),
    };

    private static FlagEvaluator New(bool cache, bool binary) => new(new FlagEvaluatorOptions
    {
        PoolSize = 2,
        PermissiveValidation = true,
        UseCompileCache = cache,
        UseBinaryResult = binary,
    });

    [Theory]
    [MemberData(nameof(Configs))]
    public void BinaryResultMatchesJsonResult(string file, bool cache)
    {
        var config = file == "edge-cases" ? EdgeCases : File.ReadAllText(Path.Combine(RepoRoot(), file));
        using var bin = New(cache, binary: true);
        using var json = New(cache, binary: false);
        bin.UsesBinaryResult.Should().BeTrue("the module has the binary result exports");
        json.UsesBinaryResult.Should().BeFalse();

        var a = bin.UpdateState(config);
        var b = json.UpdateState(config);
        a.Success.Should().Be(b.Success, a.Error ?? b.Error);
        if (!a.Success)
            return;

        using var doc = JsonDocument.Parse(config);
        var keys = doc.RootElement.GetProperty("flags").EnumerateObject().Select(p => p.Name).Append("no-such-flag").ToList();
        int compared = 0;
        foreach (var key in keys)
        {
            foreach (var ctx in Contexts())
            {
                for (int i = 0; i < 2; i++) // compile-cache miss, then hit
                {
                    var expected = json.EvaluateFlag(key, ctx);
                    var actual = bin.EvaluateFlag(key, ctx);
                    Canonical(actual).Should().Be(Canonical(expected),
                        $"{file}, flag {key}, context {JsonSerializer.Serialize(ctx)}");
                    compared++;
                }
            }
        }
        compared.Should().BeGreaterThan(0);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void BinaryResultMetadataIsACopyPerResult(bool cache)
    {
        using var ev = New(cache, binary: true);
        ev.UpdateState(EdgeCases).Success.Should().BeTrue();
        var first = ev.EvaluateFlag("objects-and-metadata", new() { ["tier"] = "premium" });
        first.FlagMetadata!.Clear();
        first.FlagMetadata["owner"] = JsonSerializer.SerializeToElement("mutated");
        var second = ev.EvaluateFlag("objects-and-metadata", new() { ["tier"] = "premium" });
        second.FlagMetadata!["owner"].GetString().Should().Be("b");
        second.FlagMetadata.Should().ContainKey("version");
    }
}

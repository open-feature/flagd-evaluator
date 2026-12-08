using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;
using Xunit.Abstractions;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Parity of the binary evaluation result with the JSON result (issue #136, ARCHITECTURE.md
/// "Binary Evaluation Result"): every flag of tests/fixtures/binary-result-edge-flags.json and, when
/// the flagd-testbed submodule is checked out, of every testbed flag file and the evaluator testkit
/// flags, against every context of tests/fixtures/binary-result-contexts.json (plus none), through
/// the binary path and the JSON path, in both modes (stateful and compile cache, miss and hit).
/// Results must be equal field for field, metadata compared as a map. The files used and the number
/// of comparisons are written to the test output.
/// </summary>
public class BinaryResultParityTests(ITestOutputHelper output)
{
    // Outcomes (reason/errorCode/has variant) the binary path must have produced. Static and
    // disabled flags are answered from preEvaluated on the host, so these are targeting outcomes.
    private static readonly string[] ExpectedOutcomes =
    [
        "DEFAULT/-/variant",
        "DEFAULT/-/no variant",
        "TARGETING_MATCH/-/variant",
        "ERROR/PARSE_ERROR/no variant",
        "ERROR/GENERAL/no variant",
    ];

    private static string RepoRoot()
    {
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null && !File.Exists(Path.Combine(dir.FullName, "tests", "fixtures", "binary-result-contexts.json")))
            dir = dir.Parent;
        return dir?.FullName ?? throw new InvalidOperationException("repository root not found");
    }

    private static bool TestbedPresent(string root)
    {
        var flags = Path.Combine(root, "testbed", "flags");
        return Directory.Exists(flags) && Directory.EnumerateFiles(flags, "*.json").Any();
    }

    /// <summary>The flag files: the testbed ones when the submodule is checked out, then the edge flags.</summary>
    private static List<string> ConfigFiles(string root)
    {
        var files = new List<string>();
        if (TestbedPresent(root))
        {
            files.AddRange(Directory.GetFiles(Path.Combine(root, "testbed", "flags"), "*.json").OrderBy(f => f, StringComparer.Ordinal));
            files.Add(Path.Combine(root, "testbed", "evaluator", "flags", "testkit-flags.json"));
        }
        files.Add(Path.Combine(root, "tests", "fixtures", "binary-result-edge-flags.json"));
        return files.Select(f => Path.GetRelativePath(root, f)).ToList();
    }

    private static List<Dictionary<string, object?>?> Contexts(string root)
    {
        var text = File.ReadAllText(Path.Combine(root, "tests", "fixtures", "binary-result-contexts.json"));
        using var doc = JsonDocument.Parse(text);
        var contexts = new List<Dictionary<string, object?>?>();
        foreach (var ctx in doc.RootElement.EnumerateArray())
            contexts.Add(ctx.EnumerateObject().ToDictionary(p => p.Name, p => (object?)p.Value.Clone()));
        contexts.Add(null); // no context at all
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

    private static string Outcome(EvaluationResult r) =>
        $"{r.Reason}/{r.ErrorCode ?? "-"}/{(r.Variant.Length > 0 ? "variant" : "no variant")}";

    private static FlagEvaluator New(bool cache, bool binary) => new(new FlagEvaluatorOptions
    {
        PoolSize = 2,
        PermissiveValidation = true,
        UseCompileCache = cache,
        UseBinaryResult = binary,
    });

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void BinaryResultMatchesJsonResult(bool cache)
    {
        var root = RepoRoot();
        var files = ConfigFiles(root);
        var contexts = Contexts(root);
        bool testbed = TestbedPresent(root);

        using var bin = New(cache, binary: true);
        using var json = New(cache, binary: false);
        bin.UsesBinaryResult.Should().BeTrue("the module has the binary result exports");
        json.UsesBinaryResult.Should().BeFalse();
        var decoded = new HashSet<string>();
        bin.BinaryResultObserver = r => decoded.Add(Outcome(r));

        int compared = 0;
        foreach (var file in files)
        {
            var config = File.ReadAllText(Path.Combine(root, file));
            var a = bin.UpdateState(config);
            var b = json.UpdateState(config);
            a.Success.Should().BeTrue($"{file}: {a.Error}");
            b.Success.Should().BeTrue($"{file}: {b.Error}");

            using var doc = JsonDocument.Parse(config);
            var keys = doc.RootElement.GetProperty("flags").EnumerateObject().Select(p => p.Name).Append("no-such-flag");
            foreach (var key in keys)
            {
                foreach (var ctx in contexts)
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
        }

        output.WriteLine($"mode: {(cache ? "compile cache" : "stateful")}; testbed submodule: {(testbed ? "present" : "absent, fixtures only")}");
        output.WriteLine($"flag files ({files.Count}): {string.Join(", ", files)}");
        output.WriteLine($"comparisons: {compared}");
        output.WriteLine($"binary outcomes: {string.Join(", ", decoded.OrderBy(o => o, StringComparer.Ordinal))}");

        compared.Should().BeGreaterThan(testbed ? 1000 : 50);
        ExpectedOutcomes.Except(decoded).Should().BeEmpty("every outcome class must come through the binary path");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void BinaryResultMetadataIsACopyPerResult(bool cache)
    {
        using var ev = New(cache, binary: true);
        ev.UpdateState(File.ReadAllText(Path.Combine(RepoRoot(), "tests", "fixtures", "binary-result-edge-flags.json"))).Success.Should().BeTrue();
        var first = ev.EvaluateFlag("objects-and-metadata", new() { ["tier"] = "premium" });
        first.FlagMetadata!.Clear();
        first.FlagMetadata["owner"] = JsonSerializer.SerializeToElement("mutated");
        var second = ev.EvaluateFlag("objects-and-metadata", new() { ["tier"] = "premium" });
        second.FlagMetadata!["owner"].GetString().Should().Be("b");
        second.FlagMetadata.Should().ContainKey("version");
    }
}

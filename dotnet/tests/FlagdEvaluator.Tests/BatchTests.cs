using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// EvaluateAll (batch evaluation, ARCHITECTURE.md "Batch evaluation"): the results equal
/// EvaluateFlag's per flag, with one checkout and one call into the module, and the fallback to
/// per-flag evaluation when the full context can't be sent. Mirrors go/batch_test.go; the golden
/// comparison is in GoldenResultsTests.
/// </summary>
public class BatchTests
{
    private const string Config = """
    {
      "metadata": {"flagSetId": "set-1"},
      "flags": {
        "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
        "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
        "role": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
          "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "granted", null]}},
        "score": {"state": "ENABLED", "defaultVariant": "x", "variants": {"x": 1, "y": 2},
          "metadata": {"owner": "team-a"},
          "targeting": {"if": [{">": [{"var": "score"}, 50]}, "y", null]}},
        "ab": {"state": "ENABLED", "defaultVariant": "control", "variants": {"control": "c", "treatment": "t"},
          "targeting": {"fractional": [{"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]}, ["control", 50], ["treatment", 50]]}},
        "bad-rule": {"state": "ENABLED", "defaultVariant": "x", "variants": {"x": 1},
          "targeting": {"resolve": ["x", "DISABLED"]}}
      }
    }
    """;

    private static FlagEvaluator New(bool cache, int poolSize = 2, int limit = 0, bool spawned = false) =>
        new(new FlagEvaluatorOptions
        {
            PoolMin = poolSize,
            PoolMax = poolSize,
            PermissiveValidation = true,
            UseCompileCache = cache,
            CompileCacheLimit = limit,
            SpawnedInstancesOnly = spawned,
        });

    private static string Canonical(EvaluationResult r) => Sort(JsonNode.Parse(JsonSerializer.Serialize(r)))?.ToJsonString() ?? "null";

    private static JsonNode? Sort(JsonNode? n) => n switch
    {
        JsonObject o => new JsonObject(o.OrderBy(p => p.Key, StringComparer.Ordinal)
            .Select(p => KeyValuePair.Create(p.Key, Sort(p.Value)))),
        JsonArray a => new JsonArray(a.Select(Sort).ToArray()),
        null => null,
        _ => n.DeepClone(),
    };

    private static readonly string[] Keys = ["simple", "off", "role", "score", "ab", "bad-rule"];

    private static void AssertBatchEqualsPerFlag(FlagEvaluator ev, Dictionary<string, object?>? ctx)
    {
        var all = ev.EvaluateAll(ctx);
        all.Keys.Should().BeEquivalentTo(Keys);
        foreach (var key in Keys)
            Canonical(all[key]).Should().Be(Canonical(ev.EvaluateFlag(key, ctx)), $"flag {key}");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void IsEmptyBeforeTheFirstConfiguration(bool cache)
    {
        using var ev = New(cache);
        ev.EvaluateAll(new() { ["role"] = "admin" }).Should().BeEmpty();
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void EqualsPerFlagEvaluation(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var contexts = new Dictionary<string, object?>?[]
        {
            null,
            new(),
            new() { ["role"] = "admin", ["targetingKey"] = "u1", ["score"] = 90 },
            new() { ["role"] = "user", ["targetingKey"] = "u2", ["score"] = "high", ["$flagd"] = "ignored" },
        };
        foreach (var ctx in contexts)
        {
            for (int i = 0; i < 2; i++) // miss, then hit
                AssertBatchEqualsPerFlag(ev, ctx);
        }
        ev.EvaluateAll()["off"].Reason.Should().Be("DISABLED", "disabled flags are included");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void UsesOneCallIntoTheModuleAndNoneWhenAllFlagsAreAnsweredOnTheHost(bool cache)
    {
        using var ev = New(cache);
        int calls = 0;
        ev.BeforeEvaluate = _ => calls++;
        ev.UpdateState(Config).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["role"] = "admin", ["targetingKey"] = "u" };
        ev.EvaluateAll(ctx);
        ev.EvaluateAll(ctx);
        calls.Should().Be(2, "one batch call per EvaluateAll, however many flags need the module");

        const string staticOnly = """
        {"flags": {"a": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true}},
                   "b": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}}}}
        """;
        ev.UpdateState(staticOnly).Success.Should().BeTrue();
        calls = 0;
        var all = ev.EvaluateAll(ctx);
        all.Keys.Should().BeEquivalentTo(["a", "b"]);
        calls.Should().Be(0);
    }

    // A value under a key no rule reads: the full context can't be sent (not serializable, over
    // the limit, nested past the parser's depth limit: status 1), each flag's filtered context can.
    public static IEnumerable<object[]> UnsendableValues()
    {
        foreach (var cache in new[] { false, true })
        {
            yield return [cache, "NaN", (Func<object?>)(() => double.NaN)];
            yield return [cache, "oversized", (Func<object?>)(() => new string('x', 2 * 1024 * 1024))];
            yield return [cache, "nested", (Func<object?>)(() =>
            {
                var json = new string('[', 200) + new string(']', 200);
                return JsonDocument.Parse(json, new JsonDocumentOptions { MaxDepth = 256 }).RootElement.Clone();
            })];
        }
    }

    [Theory]
    [MemberData(nameof(UnsendableValues))]
    public void FallsBackToPerFlagEvaluationWhenTheFullContextCannotBeSent(bool cache, string kind, Func<object?> value)
    {
        _ = kind;
        using var ev = New(cache);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["role"] = "admin", ["score"] = 70, ["targetingKey"] = "u", ["junk"] = value() };
        for (int i = 0; i < 2; i++)
            AssertBatchEqualsPerFlag(ev, ctx);
        var all = ev.EvaluateAll(ctx);
        all["role"].Variant.Should().Be("granted");
        all["role"].IsError.Should().BeFalse();
        all["score"].Variant.Should().Be("y");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void AContextErrorOnlyHitsTheFlagsThatReadTheKey(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["role"] = double.NaN, ["score"] = 70 };
        var all = ev.EvaluateAll(ctx);
        all["role"].ErrorCode.Should().Be("INVALID_CONTEXT");
        all["score"].IsError.Should().BeFalse();
        AssertBatchEqualsPerFlag(ev, ctx);
    }

    [Fact]
    public void RespectsTheCompileCacheLimitWhenMissesAreCompiled()
    {
        using var ev = New(cache: true, poolSize: 1, limit: 1);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["role"] = "admin", ["score"] = 70, ["targetingKey"] = "u" };
        for (int i = 0; i < 3; i++)
        {
            AssertBatchEqualsPerFlag(ev, ctx);
            ev.CompileCacheCount().Should().BeLessThanOrEqualTo(1);
        }
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ResultsAreTheCallersToModify(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["score"] = 70 };
        foreach (var key in new[] { "simple", "off", "score" })
        {
            var first = ev.EvaluateAll(ctx)[key];
            var want = Canonical(first);
            first.FlagMetadata["mutated"] = JsonSerializer.SerializeToElement(1);
            first.FlagMetadata.Remove("owner");
            Canonical(ev.EvaluateAll(ctx)[key]).Should().Be(want);
            Canonical(ev.EvaluateFlag(key, ctx)).Should().Be(want);
        }
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public async Task NeverMixesConfigurationsWhileUpdateStateRuns(bool cache)
    {
        string Cfg(string v) => """
        {"flags": {
          "s": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": "VAL"}},
          "t": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": "VAL"},
                "targeting": {"if": [{"==": [{"var": "k"}, 1]}, "v", null]}}}}
        """.Replace("VAL", v);
        using var ev = New(cache, poolSize: 2);
        ev.UpdateState(Cfg("a")).Success.Should().BeTrue();
        using var stop = new CancellationTokenSource();
        var updater = Task.Run(() =>
        {
            for (int i = 0; !stop.IsCancellationRequested; i++)
                ev.UpdateState(Cfg(i % 2 == 0 ? "b" : "a"));
        });
        var ctx = new Dictionary<string, object?> { ["k"] = 1 };
        for (int i = 0; i < 300; i++)
        {
            var all = ev.EvaluateAll(ctx);
            all["s"].Value!.Value.GetString().Should().Be(all["t"].Value!.Value.GetString());
        }
        stop.Cancel();
        await updater;
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ATrapInTheBatch_FailsTheWasmFlagsWithGeneral_RetiresTheInstance_AndTheNextBatchWorks(bool cache)
    {
        const string cfg = """
        {"flags": {
          "s": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": "A"}},
          "t": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": "A"},
                "targeting": {"if": [{"==": [{"var": "k"}, 1]}, "v", null]}}}}
        """;
        using var ev = New(cache, poolSize: 1);
        ev.UpdateState(cfg).Success.Should().BeTrue();
        var ctx = new Dictionary<string, object?> { ["k"] = 1 };
        var trapped = new List<WasmInstance>();
        ev.BeforeEvaluate = inst =>
        {
            trapped.Add(inst);
            throw new Wasmtime.WasmtimeException("unreachable");
        };

        var all = ev.EvaluateAll(ctx);
        all["t"].IsError.Should().BeTrue();
        all["t"].ErrorCode.Should().Be("GENERAL");
        all["s"].Reason.Should().Be("STATIC");

        ev.BeforeEvaluate = inst => trapped.Add(inst);
        var again = ev.EvaluateAll(ctx);
        again["t"].IsError.Should().BeFalse();
        again["t"].Variant.Should().Be("v");
        trapped.Should().HaveCount(2);
        trapped[1].Should().NotBeSameAs(trapped[0], "the trapped instance is retired, never pooled again");
    }
}

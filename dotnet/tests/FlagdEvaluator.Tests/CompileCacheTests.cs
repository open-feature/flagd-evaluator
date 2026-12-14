using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Compile-cache mode (<see cref="FlagEvaluatorOptions.UseCompileCache"/>, the default) must behave
/// exactly like stateful mode. Mirrors go/cache_test.go (TestCompileCacheMatchesStateful).
/// </summary>
public class CompileCacheTests : IDisposable
{
    private const string Config = """
    {
      "$evaluators": {"isAdmin": {"==": [{"var": "role"}, "admin"]}},
      "metadata": {"flagSetId": "set-1"},
      "flags": {
        "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
        "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
        "const": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
          "targeting": {"if": [{"==": [1, 1]}, "b", "a"]}},
        "single-bucket": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
          "targeting": {"fractional": [["b", 100]]}},
        "targeted": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
          "targeting": {"if": [{"$ref": "isAdmin"}, "granted", null]}},
        "ab": {"state": "ENABLED", "defaultVariant": "control", "variants": {"control": "c", "treatment": "t"},
          "targeting": {"fractional": [{"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]}, ["control", 50], ["treatment", 50]]}},
        "meta": {"state": "ENABLED", "defaultVariant": "x", "variants": {"x": 1, "y": 2},
          "metadata": {"owner": "team-a"},
          "targeting": {"if": [{">": [{"var": "score"}, 50]}, "y", null]}}
      }
    }
    """;

    // "targeted" now defaults to granted for non-admins; "off" is removed.
    private static readonly string NextConfig = Config
        .Replace("\"granted\", null", "\"denied\", \"granted\"")
        .Replace("""
        "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
        """.Trim(), "");

    private static readonly string[] Keys = ["simple", "off", "const", "single-bucket", "targeted", "ab", "meta", "missing"];
    private static readonly string[] TargetingKeys = ["single-bucket", "targeted", "ab", "meta"];

    private static readonly Dictionary<string, object?>[] Contexts =
    [
        new() { ["role"] = "admin", ["targetingKey"] = "u1", ["score"] = 90 },
        new() { ["role"] = "user", ["targetingKey"] = "u2", ["score"] = 10 },
        new(),
    ];

    private readonly FlagEvaluator _stateful = New(cache: false);
    private readonly FlagEvaluator _cached = New(cache: true);

    public void Dispose()
    {
        _stateful.Dispose();
        _cached.Dispose();
    }

    private static FlagEvaluator New(bool cache, int poolSize = 2, int limit = 0, bool permissive = true, long bytes = 0) =>
        new(new FlagEvaluatorOptions
        {
            PoolMin = poolSize,
            PoolMax = poolSize,
            PermissiveValidation = permissive,
            UseCompileCache = cache,
            CompileCacheLimit = limit,
            CompileCacheBytes = bytes,
        });

    /// <summary>JSON of a result with object keys sorted, for order-insensitive deep comparison.</summary>
    private static string Canonical(EvaluationResult r) => Sort(JsonNode.Parse(JsonSerializer.Serialize(r)))?.ToJsonString() ?? "null";

    private static JsonNode? Sort(JsonNode? n) => n switch
    {
        JsonObject o => new JsonObject(o.OrderBy(p => p.Key, StringComparer.Ordinal)
            .Select(p => KeyValuePair.Create(p.Key, Sort(p.Value)))),
        JsonArray a => new JsonArray(a.Select(Sort).ToArray()),
        null => null,
        _ => n.DeepClone(),
    };

    private void AssertAllEqual()
    {
        foreach (var key in Keys)
        {
            foreach (var ctx in Contexts)
            {
                for (int i = 0; i < 3; i++) // miss, then hits on either instance
                {
                    var a = _stateful.EvaluateFlag(key, ctx);
                    var b = _cached.EvaluateFlag(key, ctx);
                    Canonical(b).Should().Be(Canonical(a), $"flag {key}, context {JsonSerializer.Serialize(ctx)}");
                }
            }
        }
    }

    [Fact]
    public void DefaultOptionsUseTheCompileCache()
    {
        new FlagEvaluatorOptions().UseCompileCache.Should().BeTrue();
        const string config = """
        {"flags": {"t": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
          "targeting": {"if": [{"==": [{"var": "k"}, 1]}, "b", null]}}}}
        """;
        var ctx = new Dictionary<string, object?> { ["targetingKey"] = "u", ["k"] = 1 };
        using var byDefault = new FlagEvaluator();
        using var byOptions = new FlagEvaluator(new FlagEvaluatorOptions { PoolMin = 1, PoolMax = 1 });
        foreach (var ev in new[] { byDefault, byOptions })
        {
            ev.UpdateState(config).Success.Should().BeTrue();
            ev.EvaluateFlag("t", ctx).Variant.Should().Be("b");
            // Only compile-cache mode compiles the targeting flag into an instance's cache.
            ev.CompileCacheCount().Should().Be(1);
        }
        _stateful.UpdateState(config).Success.Should().BeTrue();
        _stateful.EvaluateFlag("t", ctx).Variant.Should().Be("b");
        _stateful.CompileCacheCount().Should().Be(0);
    }

    [Fact]
    public void MatchesStateful()
    {
        var r1 = _stateful.UpdateState(Config);
        var r2 = _cached.UpdateState(Config);
        r1.Success.Should().BeTrue();
        r2.Success.Should().BeTrue();
        r2.ChangedFlags.Should().Equal(r1.ChangedFlags!.OrderBy(k => k, StringComparer.Ordinal));

        AssertAllEqual();

        // Changed flags across updates: "targeted" changed, "off" removed.
        r1 = _stateful.UpdateState(NextConfig);
        r2 = _cached.UpdateState(NextConfig);
        r2.ChangedFlags.Should().Equal(r1.ChangedFlags!.OrderBy(k => k, StringComparer.Ordinal));
        r2.ChangedFlags.Should().Equal("off", "targeted");

        AssertAllEqual();
        _cached.EvaluateFlag("targeted", Contexts[1]).Variant.Should().Be("granted");
    }

    [Fact]
    public void UnchangedConfigReportsNoChangedFlags()
    {
        _stateful.UpdateState(Config);
        _cached.UpdateState(Config);
        var r1 = _stateful.UpdateState(Config);
        var r2 = _cached.UpdateState(Config);
        r1.ChangedFlags.Should().BeEmpty();
        r2.ChangedFlags.Should().BeEmpty();
    }

    [Fact]
    public void ConstantFoldingPreEvaluatesContextIndependentRules()
    {
        _cached.UpdateState(Config);
        var pre = _cached.Cache.PreEvaluated;
        pre.Should().ContainKey("const");
        pre["const"].Variant.Should().Be("b");
        pre.Should().ContainKey("simple").And.ContainKey("off");
        // A single-bucket fractional depends on the targeting key: never folded.
        pre.Should().NotContainKey("single-bucket");

        // Folded flags are served by the host without compiling anything.
        _cached.EvaluateFlag("const", Contexts[0]).Value!.Value.GetString().Should().Be("B");
        _cached.CompileCacheCount().Should().Be(0);
    }

    [Fact]
    public void FlagNotFoundCarriesFlagSetMetadata()
    {
        _stateful.UpdateState(Config);
        _cached.UpdateState(Config);
        var a = _stateful.EvaluateFlag("missing", Contexts[0]);
        var b = _cached.EvaluateFlag("missing", Contexts[0]);

        b.Reason.Should().Be("ERROR");
        b.ErrorCode.Should().Be("FLAG_NOT_FOUND");
        b.ErrorMessage.Should().Be("Flag 'missing' not found in configuration");
        b.FlagMetadata!["flagSetId"].GetString().Should().Be("set-1");
        Canonical(b).Should().Be(Canonical(a));
        _cached.CompileCacheCount().Should().Be(0);
    }

    [Fact]
    public void BeforeFirstUpdateMatchesStateful()
    {
        Canonical(_cached.EvaluateFlag("any", Contexts[0]))
            .Should().Be(Canonical(_stateful.EvaluateFlag("any", Contexts[0])));
    }

    [Fact]
    public void MissesCompileOnEveryInstanceThenHit()
    {
        _stateful.UpdateState(Config);
        _cached.UpdateState(Config);
        _cached.PoolCount.Should().Be(2);

        // Each of the 2 instances misses once per targeting flag and compiles it.
        _cached.EvaluateOnEveryInstance(TargetingKeys, Contexts[0]);
        _cached.CompileCacheCount().Should().Be(2 * TargetingKeys.Length);

        // Everything after that is a hit on whichever instance serves it: nothing new compiles.
        AssertAllEqual();
        _cached.CompileCacheCount().Should().Be(2 * TargetingKeys.Length);
    }

    [Fact]
    public void UpdateForgetsChangedFlagsLazily()
    {
        _stateful.UpdateState(Config);
        _cached.UpdateState(Config);
        _cached.EvaluateOnEveryInstance(TargetingKeys, Contexts[0]);
        _cached.CompileCacheCount().Should().Be(2 * TargetingKeys.Length);

        _stateful.UpdateState(NextConfig);
        _cached.UpdateState(NextConfig);
        // Instances are not touched by the update itself ...
        _cached.CompileCacheCount().Should().Be(2 * TargetingKeys.Length);

        // ... each drops the changed flag ("targeted") on its next use and keeps the others.
        _cached.EvaluateOnEveryInstance(["ab"], Contexts[1]);
        _cached.CompileCacheCount().Should().Be(2 * (TargetingKeys.Length - 1));
        _cached.EvaluateOnEveryInstance(["targeted"], Contexts[1]);
        _cached.CompileCacheCount().Should().Be(2 * TargetingKeys.Length);
        _cached.EvaluateFlag("targeted", Contexts[1]).Variant.Should().Be("granted");
        AssertAllEqual();
    }

    [Fact]
    public void CompileCacheLimitBoundsEachInstance()
    {
        using var limited = New(cache: true, poolSize: 1, limit: 2);
        limited.UpdateState(Config);
        limited.EvaluateOnEveryInstance(TargetingKeys, Contexts[0]);
        limited.CompileCacheCount().Should().BeLessThanOrEqualTo(2);

        _stateful.UpdateState(Config);
        foreach (var key in TargetingKeys)
        {
            Canonical(limited.EvaluateFlag(key, Contexts[0]))
                .Should().Be(Canonical(_stateful.EvaluateFlag(key, Contexts[0])));
        }
    }

    /// <summary>
    /// <paramref name="n"/> flags whose rule is a 300-item list: one rule text for all of them, or a
    /// different one of the same length per flag (<paramref name="distinct"/>).
    /// </summary>
    private static string ListRules(int n, bool distinct)
    {
        var flags = Enumerable.Range(0, n).Select(i =>
        {
            int start = distinct ? 10000 + 1000 * i : 10000;
            var list = string.Join(",", Enumerable.Range(start, 300));
            return $$$"""
                "f{{{i}}}": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                  "targeting": {"if": [{"in": [{"var": "n"}, [{{{list}}}]]}, "on", "off"]}}
                """;
        });
        return $$$"""{"flags": { {{{string.Join(",", flags)}}} }}""";
    }

    [Fact]
    public void FlagsWithTheSameRuleShareItsCompiledBytes()
    {
        using var one = New(cache: true, poolSize: 1);
        one.UpdateState(ListRules(1, distinct: false)).Success.Should().BeTrue();
        one.EvaluateFlag("f0", Contexts[0]);
        long single = one.CompileCacheBytes();
        single.Should().BePositive();

        using var shared = New(cache: true, poolSize: 1);
        shared.UpdateState(ListRules(20, distinct: false)).Success.Should().BeTrue();
        for (int i = 0; i < 20; i++)
            shared.EvaluateFlag($"f{i}", new Dictionary<string, object?> { ["n"] = 10005 }).Variant.Should().Be("on");
        shared.CompileCacheCount().Should().Be(20);
        // 20 flags, one rule: well under 2 single flags' worth.
        shared.CompileCacheBytes().Should().BeLessThan(2 * single);
    }

    [Fact]
    public void CompileCacheBytesBoundsEachInstance()
    {
        using var probe = New(cache: true, poolSize: 1);
        probe.UpdateState(ListRules(1, distinct: true)).Success.Should().BeTrue();
        probe.EvaluateFlag("f0", Contexts[0]);
        long one = probe.CompileCacheBytes();

        var config = ListRules(10, distinct: true);
        using var limited = New(cache: true, poolSize: 1, bytes: 3 * one);
        limited.UpdateState(config).Success.Should().BeTrue();
        _stateful.UpdateState(config);
        for (int round = 0; round < 2; round++)
        {
            for (int i = 0; i < 10; i++)
            {
                var ctx = new Dictionary<string, object?> { ["n"] = 10000 + 1000 * i + round };
                Canonical(limited.EvaluateFlag($"f{i}", ctx))
                    .Should().Be(Canonical(_stateful.EvaluateFlag($"f{i}", ctx)));
                // At most the budget plus the flag that reached it.
                limited.CompileCacheBytes().Should().BeLessThanOrEqualTo(4 * one);
            }
            var all = limited.EvaluateAll(new Dictionary<string, object?> { ["n"] = 13001 });
            all["f3"].Variant.Should().Be("on");
            limited.CompileCacheBytes().Should().BeLessThanOrEqualTo(4 * one);
        }
        limited.CompileCacheCount().Should().BeLessThanOrEqualTo(4);
    }

    /// <summary>
    /// A module built before #344 has no <c>cache_bytes</c> export: an instance works without a
    /// byte budget, and with one fails naming the export.
    /// </summary>
    [Fact]
    public void ModuleWithoutCacheBytesWorksWithoutABudget()
    {
        var module = WasmRuntime.EmbeddedModule();
        var name = System.Text.Encoding.ASCII.GetBytes("cache_bytes");
        int renamed = 0;
        for (int i = module.AsSpan().IndexOf(name); i >= 0; i = module.AsSpan().IndexOf(name))
        {
            module[i + name.Length - 1] = (byte)'z'; // cache_bytez
            renamed++;
        }
        renamed.Should().BePositive();
        using var runtime = new WasmRuntime(module);

        using (var inst = WasmInstance.Create(runtime, permissiveValidation: true, compileCache: true))
        {
            inst.CompileCacheCount.Should().Be(0);
        }
        var act = () => WasmInstance.Create(runtime, permissiveValidation: true, compileCache: true, cacheBytes: true);
        act.Should().Throw<EvaluatorException>().WithMessage("*cache_bytes*");
    }

    [Fact]
    public void FailedUpdateKeepsPreviousState()
    {
        const string valid = """
        {"flags": {"targeted": {"state": "ENABLED", "defaultVariant": "denied",
          "variants": {"denied": false, "granted": true},
          "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "granted", "denied"]}}}}
        """;
        using var strict = New(cache: true, permissive: false);
        var first = strict.UpdateState(valid);
        first.Success.Should().BeTrue(first.Error);
        strict.EvaluateFlag("targeted", Contexts[0]).Variant.Should().Be("granted");

        var bad = strict.UpdateState("""{"flags": {"x": {"state": "NOPE"}}}""");
        bad.Success.Should().BeFalse();
        bad.Error.Should().NotBeNullOrEmpty();

        strict.EvaluateFlag("targeted", Contexts[0]).Variant.Should().Be("granted");
        strict.EvaluateFlag("x", Contexts[0]).ErrorCode.Should().Be("FLAG_NOT_FOUND");
        // The next good update still diffs against the last good state.
        strict.UpdateState(valid).ChangedFlags.Should().BeEmpty();
    }

    [Fact]
    public async Task ConcurrentEvaluationsDuringUpdates()
    {
        using var ev = New(cache: true, poolSize: 4);
        ev.UpdateState(Config);
        using var cts = new CancellationTokenSource();
        var errors = 0;
        string? firstError = null;

        // LongRunning: dedicated threads, so these 8 busy loops don't hold thread-pool threads that
        // this test's own continuations and tests running in parallel need (on a 2-core runner the
        // pool grows by about one thread a second).
        var workers = Enumerable.Range(0, 8).Select(t => Task.Factory.StartNew(() =>
        {
            var ctx = Contexts[t % 3];
            while (!cts.IsCancellationRequested)
            {
                foreach (var key in Keys)
                {
                    var r = ev.EvaluateFlag(key, ctx);
                    var ok = key switch
                    {
                        "missing" => r.ErrorCode == "FLAG_NOT_FOUND",
                        // removed by NextConfig: either still there or not found
                        "off" => (r.Reason == "DISABLED" && r.ErrorCode == null) || (r.Reason == "ERROR" && r.ErrorCode == "FLAG_NOT_FOUND"),
                        // either definition, but never a mix: value must match the variant
                        "targeted" => (r.Variant == "granted" && r.Value!.Value.GetBoolean())
                            || (r.Variant == "denied" && !r.Value!.Value.GetBoolean()),
                        _ => !r.IsError,
                    };
                    if (!ok && Interlocked.Increment(ref errors) == 1) firstError = $"{key} t{t}: {JsonSerializer.Serialize(r)}";
                }
            }
        }, CancellationToken.None, TaskCreationOptions.LongRunning, TaskScheduler.Default)).ToArray();

        for (int i = 0; i < 20; i++)
        {
            ev.UpdateState(i % 2 == 0 ? NextConfig : Config).Success.Should().BeTrue();
            await Task.Delay(5);
        }
        cts.Cancel();
        await Task.WhenAll(workers);
        errors.Should().Be(0, firstError);
    }
}

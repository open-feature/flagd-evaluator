using System.Diagnostics;
using System.Reflection;
using System.Runtime.InteropServices;
using System.Text.Json;
using System.Text.Json.Nodes;
using OpenFeature.Model;
using OpenFeature.Providers.Flagd.Core;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// Shared fixture for the unified cross-language comparison suite (benchmarks/shared/SPEC.md):
/// flag config, contexts, generated flag sets and expected-value checks for both implementations.
/// </summary>
public static class UnifiedFixture
{
    /// <summary>benchmarks/shared/flags.json, embedded byte-for-byte.</summary>
    public static readonly string FlagsJson = LoadFlagsJson();

    private static string LoadFlagsJson()
    {
        using var stream = typeof(UnifiedFixture).Assembly.GetManifestResourceStream("unified-flags.json")
            ?? throw new InvalidOperationException("embedded resource unified-flags.json not found");
        using var reader = new StreamReader(stream);
        return reader.ReadToEnd();
    }

    /// <summary>
    /// Generated config for L1/M1: flag-&lt;i&gt;, even i = copy of simple-bool, odd i = copy of targeted-access.
    /// </summary>
    public static string GenerateFlags(int n)
    {
        var src = JsonNode.Parse(FlagsJson)!["flags"]!;
        var simple = src["simple-bool"]!;
        var targeted = src["targeted-access"]!;
        var flags = new JsonObject();
        for (int i = 0; i < n; i++)
        {
            flags[$"flag-{i}"] = (i % 2 == 0 ? simple : targeted).DeepClone();
        }
        return new JsonObject { ["flags"] = flags }.ToJsonString();
    }

    // ---------------------------------------------------------------------
    // Contexts. API-level attrs are merged in, as the OpenFeature SDK merges
    // API/client/invocation contexts before calling the provider.
    // ---------------------------------------------------------------------

    private static IEnumerable<KeyValuePair<string, object>> ApiAttrs() =>
    [
        new("environment", "production"),
        new("service", "checkout"),
    ];

    private static IEnumerable<KeyValuePair<string, object>> SmallAttrs() =>
    [
        new("tier", "premium"),
        new("role", "admin"),
        new("region", "us-east"),
        new("score", 85),
    ];

    private static IEnumerable<KeyValuePair<string, object>> LargeExtraAttrs()
    {
        for (int i = 0; i < 100; i++)
        {
            object v = (i % 4) switch
            {
                0 => $"value-{i}",
                1 => i * 7,
                2 => i % 2 == 0,
                _ => i * 1.5,
            };
            yield return new($"attr_{i}", v);
        }
    }

    public enum Ctx { Empty, Small, Large, SmallSemver }

    private static (string? targetingKey, List<KeyValuePair<string, object>> attrs) Attrs(Ctx ctx)
    {
        var attrs = ApiAttrs().ToList();
        if (ctx == Ctx.Empty) return (null, attrs);
        attrs.AddRange(SmallAttrs());
        if (ctx == Ctx.Large) attrs.AddRange(LargeExtraAttrs());
        if (ctx == Ctx.SmallSemver) attrs.Add(new("appVersion", "2.4.1"));
        return ("user-123", attrs);
    }

    /// <summary>Context in the evaluator's natural type (Dictionary, targetingKey as a regular key).</summary>
    public static Dictionary<string, object?> EvaluatorContext(Ctx ctx)
    {
        var (tk, attrs) = Attrs(ctx);
        var d = new Dictionary<string, object?>();
        foreach (var (k, v) in attrs) d[k] = v;
        if (tk != null) d["targetingKey"] = tk;
        return d;
    }

    /// <summary>Context in flagd-core's natural type (OpenFeature EvaluationContext).</summary>
    public static EvaluationContext CoreContext(Ctx ctx)
    {
        var (tk, attrs) = Attrs(ctx);
        var b = EvaluationContext.Builder();
        if (tk != null) b.SetTargetingKey(tk);
        foreach (var (k, v) in attrs)
        {
            switch (v)
            {
                case string s: b.Set(k, s); break;
                case int i: b.Set(k, i); break;
                case bool bo: b.Set(k, bo); break;
                case double d: b.Set(k, d); break;
                default: throw new InvalidOperationException($"unsupported attr type {v.GetType()}");
            }
        }
        return b.Build();
    }

    // ---------------------------------------------------------------------
    // Implementation factories (mirroring production usage)
    // ---------------------------------------------------------------------

    /// <summary>
    /// The evaluator as a provider would construct it: strict validation and an explicit
    /// pool (PoolMin 2, PoolMax ProcessorCount, the defaults), then UpdateState with the synced config.
    /// <paramref name="compileCache"/> selects compile-cache mode, the default ("evaluator-cache");
    /// false selects stateful mode ("evaluator").
    /// </summary>
    public static Eval.FlagEvaluator NewEvaluator(string? config = null, bool compileCache = false)
    {
        var ev = new Eval.FlagEvaluator(new Eval.FlagEvaluatorOptions { PoolMin = 2, PoolMax = Environment.ProcessorCount, UseCompileCache = compileCache });
        if (config != null)
        {
            var r = ev.UpdateState(config);
            if (!r.Success) throw new InvalidOperationException($"evaluator UpdateState failed: {r.Error}");
        }
        return ev;
    }

    /// <summary>
    /// flagd-core as OpenFeature.Providers.Flagd's InProcessResolver uses it:
    /// new FlagdCore(options), InitializeAsync() (loads schemas), then SetConfigurations(json) per sync.
    /// </summary>
    public static FlagdCore NewCore(string? config = null)
    {
        var core = new FlagdCore(new FlagdCoreOptions());
        core.InitializeAsync().GetAwaiter().GetResult();
        if (config != null) core.SetConfigurations(config);
        return core;
    }

    // ---------------------------------------------------------------------
    // Expected-value checks (fail loudly on correctness differences)
    // ---------------------------------------------------------------------

    public static object? EvaluatorValue(Eval.EvaluationResult r, string flag)
    {
        if (r.IsError || r.Value is null)
            throw new InvalidOperationException($"evaluator: {flag} -> error {r.ErrorCode}: {r.ErrorMessage}");
        var v = r.Value.Value;
        return v.ValueKind switch
        {
            JsonValueKind.True => true,
            JsonValueKind.False => false,
            JsonValueKind.String => v.GetString(),
            _ => v.GetRawText(),
        };
    }

    private static void Expect(string impl, string scenario, object? actual, Func<object?, bool> ok, string expected)
    {
        if (!ok(actual))
            throw new InvalidOperationException(
                $"{impl} {scenario}: expected {expected}, got '{actual ?? "null"}' — correctness mismatch");
    }

    private static readonly (string Id, string Flag, Ctx Ctx, bool IsString)[] Scenarios =
    [
        ("U1", "simple-bool", Ctx.Empty, false),
        ("U2", "targeted-access", Ctx.Small, false),
        ("U3", "targeted-access", Ctx.Large, false),
        ("U4", "ab-test", Ctx.Small, true),
        ("U5", "semver-gate", Ctx.SmallSemver, false),
    ];

    private static bool ExpectedOk(string id, object? v) => id == "U4"
        ? v is "control" or "treatment"
        : v is true;

    /// <summary>Returns (scenario, value) for every scenario; throws on mismatch.</summary>
    public static List<(string Scenario, object? Value)> VerifyEvaluator(Eval.FlagEvaluator ev)
    {
        var res = new List<(string, object?)>();
        foreach (var (id, flag, ctx, _) in Scenarios)
        {
            var v = EvaluatorValue(ev.EvaluateFlag(flag, EvaluatorContext(ctx)), flag);
            Expect("evaluator", id, v, x => ExpectedOk(id, x), id == "U4" ? "control|treatment" : "true");
            res.Add((id, v));
        }
        return res;
    }

    public static List<(string Scenario, object? Value)> VerifyCore(FlagdCore core)
    {
        var res = new List<(string, object?)>();
        foreach (var (id, flag, ctx, isString) in Scenarios)
        {
            object? v = isString
                ? core.ResolveString(flag, "fallback", CoreContext(ctx)).Value
                : core.ResolveBoolean(flag, false, CoreContext(ctx)).Value;
            Expect("flagd-core", id, v, x => ExpectedOk(id, x), id == "U4" ? "control|treatment" : "true");
            res.Add((id, v));
        }
        return res;
    }

    /// <summary>Verifies both implementations and that they agree (e.g. on the U4 bucket).</summary>
    public static int RunVerify()
    {
        using var ev = NewEvaluator(FlagsJson);
        using var evCache = NewEvaluator(FlagsJson, compileCache: true);
        var core = NewCore(FlagsJson);
        var a = VerifyEvaluator(ev);
        var c = VerifyEvaluator(evCache);
        var b = VerifyCore(core);
        for (int i = 0; i < a.Count; i++)
        {
            if (!Equals(a[i].Value, c[i].Value))
            {
                Console.WriteLine($"{a[i].Scenario}: evaluator {a[i].Value} != evaluator-cache {c[i].Value} MISMATCH");
                return 1;
            }
        }
        int mismatches = 0;
        Console.WriteLine($"{"scenario",-9}{"evaluator",-12}{"flagd-core",-12}");
        for (int i = 0; i < a.Count; i++)
        {
            bool same = Equals(a[i].Value, b[i].Value);
            if (!same) mismatches++;
            Console.WriteLine($"{a[i].Scenario,-9}{a[i].Value,-12}{b[i].Value,-12}{(same ? "" : "MISMATCH")}");
        }
        return mismatches == 0 ? 0 : 1;
    }

    // ---------------------------------------------------------------------
    // M1: retained memory after loading 10,000 generated flags
    // ---------------------------------------------------------------------

    private static long FullGc()
    {
        for (int i = 0; i < 3; i++)
        {
            GC.Collect();
            GC.WaitForPendingFinalizers();
        }
        return GC.GetTotalMemory(forceFullCollection: true);
    }

    private static long Rss()
    {
        using var p = Process.GetCurrentProcess();
        p.Refresh();
        return p.WorkingSet64;
    }

    /// <summary>
    /// Measures, in this (fresh) process, the managed-heap delta (GC.GetTotalMemory(true)) and
    /// the RSS delta between "nothing loaded" and "one instance holding 10,000 flags".
    /// Assemblies/JIT are warmed with a throwaway instance first so they are not counted.
    /// Prints one JSON object on stdout.
    /// <para>
    /// impl = evaluator | evaluator-cache | evaluator-cache-worst | flagd-core. The worst case loads
    /// with the compile cache, then evaluates every targeting flag on every pool instance, so each
    /// instance holds all of them compiled.
    /// </para>
    /// </summary>
    public static int RunM1(string impl, int n = 10_000)
    {
        var config = GenerateFlags(n);
        bool cache = impl is "evaluator-cache" or "evaluator-cache-worst";

        // Warm-up: load code paths with a tiny config, then drop the instance.
        if (impl == "evaluator" || cache)
        {
            using var w = NewEvaluator(FlagsJson, cache);
            if (impl == "evaluator-cache-worst") w.EvaluateOnEveryInstance(["targeted-access"], EvaluatorContext(Ctx.Small));
        }
        else if (impl == "flagd-core") { var w = NewCore(FlagsJson); GC.KeepAlive(w); }
        else throw new ArgumentException($"unknown impl {impl}");

        long heap0 = FullGc();
        long rss0 = Rss();

        object instance;
        if (impl == "evaluator" || cache)
        {
            var ev = NewEvaluator(config, cache);
            if (impl == "evaluator-cache-worst")
                ev.EvaluateOnEveryInstance(Enumerable.Range(0, n).Select(i => $"flag-{i}"), EvaluatorContext(Ctx.Small));
            instance = ev;
        }
        else instance = NewCore(config);

        long heap1 = FullGc();
        long rss1 = Rss();
        GC.KeepAlive(instance);
        GC.KeepAlive(config);

        var poolSize = instance is Eval.FlagEvaluator fe ? fe.PoolCount : (int?)null;
        Console.WriteLine(JsonSerializer.Serialize(new
        {
            impl,
            flags = n,
            heap_bytes = heap1 - heap0,
            rss_bytes = rss1 - rss0,
            pool_size = poolSize,
        }));
        (instance as IDisposable)?.Dispose();
        return 0;
    }

    /// <summary>
    /// Compile-cache miss latency: with 10,000 generated flags loaded (pool size 1), evaluates each
    /// of the 5,000 targeting flags once (every call a miss: compile + evaluate), then again (every
    /// call a hit), SMALL context. Repeats a few rounds (re-loading to clear the cache) and reports
    /// the per-call means of the best round as JSON. Fresh process.
    /// </summary>
    public static int RunMiss(int n = 10_000, int rounds = 5)
    {
        var config = GenerateFlags(n);
        var ctx = EvaluatorContext(Ctx.Small);
        var keys = Enumerable.Range(0, n).Where(i => i % 2 == 1).Select(i => $"flag-{i}").ToArray();
        using var ev = new Eval.FlagEvaluator(new Eval.FlagEvaluatorOptions { PoolMin = 1, PoolMax = 1, UseCompileCache = true });

        double bestMiss = double.MaxValue, bestHit = double.MaxValue;
        for (int r = 0; r < rounds; r++)
        {
            // A fresh config text bumps the generation (and the content stays the same, so no
            // flag is reported changed); the instance clears its cache on next use.
            var u = ev.UpdateState(config);
            if (!u.Success) throw new InvalidOperationException(u.Error);

            var sw = Stopwatch.StartNew();
            foreach (var k in keys) Check(ev.EvaluateFlag(k, ctx), k);
            double miss = sw.Elapsed.TotalNanoseconds / keys.Length;
            if (ev.CompileCacheCount() != keys.Length) throw new InvalidOperationException("expected every call to miss");

            sw.Restart();
            foreach (var k in keys) Check(ev.EvaluateFlag(k, ctx), k);
            double hit = sw.Elapsed.TotalNanoseconds / keys.Length;

            bestMiss = Math.Min(bestMiss, miss);
            bestHit = Math.Min(bestHit, hit);
        }
        Console.WriteLine(JsonSerializer.Serialize(new { flags = keys.Length, rounds, miss_ns = bestMiss, hit_ns = bestHit }));
        return 0;

        static void Check(Eval.EvaluationResult r, string k)
        {
            if (r.IsError || r.Variant != "granted") throw new InvalidOperationException($"{k}: {r.ErrorCode} {r.Variant}");
        }
    }

    public static string RuntimeVersion => RuntimeInformation.FrameworkDescription;

    public static string FlagdCoreVersion => InfoVersion(typeof(FlagdCore).Assembly);

    public static string EvaluatorVersion => InfoVersion(typeof(Eval.FlagEvaluator).Assembly);

    private static string InfoVersion(Assembly a) =>
        a.GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion ?? a.GetName().Version?.ToString() ?? "unknown";

}

using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Incremental compile-cache updates (prepare_flags_since, #274 / #329). Mirrors
/// go/incremental_test.go.
/// </summary>
public class IncrementalTests
{
    /// <summary>A flag set: flag i exists unless removed, and its definition depends on Ver[i].</summary>
    internal sealed class IncFlags
    {
        internal readonly int[] Ver;
        internal readonly HashSet<int> Removed = new();
        internal string Evaluator = "admin";
        internal string Set = "s1";

        internal IncFlags(int n) => Ver = new int[n];

        internal string Config()
        {
            var b = new StringBuilder();
            b.Append($$$"""{"$evaluators":{"isAdmin":{"==":[{"var":"role"},"{{{Evaluator}}}"]}},"flags":{""");
            bool first = true;
            for (int i = 0; i < Ver.Length; i++)
            {
                if (Removed.Contains(i))
                    continue;
                if (!first)
                    b.Append(',');
                first = false;
                int v = Ver[i];
                b.Append((i % 6) switch
                {
                    0 => $$$"""
                        "flag-{{{i}}}":{"state":"ENABLED","defaultVariant":"on","variants":{"on":{{{v + 1}}},"off":0}}
                        """,
                    1 => $$$"""
                        "flag-{{{i}}}":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"in":[{"var":"email"},["a{{{v}}}@x.io","b@x.io"]]},"on","off"]},"metadata":{"v":{{{v}}}}}
                        """,
                    2 => $$$"""
                        "flag-{{{i}}}":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",{{{10 + v}}}],["green",50]]}}
                        """,
                    3 => $$$"""
                        "flag-{{{i}}}":{"state":"ENABLED","defaultVariant":"no","variants":{"yes":"Y","no":"N"},"targeting":{"if":[{"$ref":"isAdmin"},"yes",{"sem_ver":[{"var":"version"},">=","1.{{{v}}}.0"]},"yes",null]}}
                        """,
                    4 => $$$"""
                        "flag-{{{i}}}":{"state":"DISABLED","defaultVariant":"off","variants":{"on":{{{v + 1}}},"off":0}}
                        """,
                    _ => $$$"""
                        "flag-{{{i}}}":{"state":"ENABLED","defaultVariant":"a","variants":{"a":"A","b":"B"},"targeting":{"if":[{"==":[{{{v % 2}}},0]},"b","a"]}}
                        """,
                });
            }
            b.Append($$$"""},"metadata":{"flagSetId":"{{{Set}}}"}}""");
            return b.ToString();
        }

        internal string[] Keys() => ["missing", .. Enumerable.Range(0, Ver.Length).Select(i => $"flag-{i}")];

        /// <summary>Changes the set as a sync does: some definitions, a removed or restored flag, now and then the $evaluators or the metadata.</summary>
        internal void Mutate(Random r)
        {
            for (int n = r.Next(4); n >= 0; n--)
                Ver[r.Next(Ver.Length)]++;
            if (r.Next(3) == 0)
            {
                int i = r.Next(Ver.Length);
                if (!Removed.Remove(i))
                    Removed.Add(i);
            }
            switch (r.Next(8))
            {
                case 0:
                    Evaluator += "x";
                    break;
                case 1:
                    Set += "x";
                    break;
            }
        }
    }

    internal static readonly Dictionary<string, object?>[] Contexts =
    [
        new(),
        new() { ["targetingKey"] = "u-1", ["role"] = "admin", ["email"] = "a3@x.io", ["version"] = "1.4.0" },
        new() { ["targetingKey"] = "u-2", ["email"] = "b@x.io", ["version"] = "1.0.1" },
    ];

    private static FlagEvaluator New(int pool, bool cache = true) =>
        new(new FlagEvaluatorOptions { PoolMin = pool, PoolMax = pool, UseCompileCache = cache, PermissiveValidation = true });

    internal static string Canonical(object? r) => Sort(JsonNode.Parse(JsonSerializer.Serialize(r)))?.ToJsonString() ?? "null";

    private static JsonNode? Sort(JsonNode? n) => n switch
    {
        JsonObject o => new JsonObject(o.OrderBy(p => p.Key, StringComparer.Ordinal)
            .Select(p => KeyValuePair.Create(p.Key, Sort(p.Value)))),
        JsonArray a => new JsonArray(a.Select(Sort).ToArray()),
        null => null,
        _ => n.DeepClone(),
    };

    private static void Update(FlagEvaluator e, string config)
    {
        var r = e.UpdateState(config);
        r.Success.Should().BeTrue(r.Error);
    }

    /// <summary>
    /// An evaluator updated incrementally answers every flag as a fresh one loaded with the same
    /// configuration, and reports the changed flags stateful mode reports.
    /// </summary>
    [Fact]
    public void IncrementalUpdateMatchesFresh()
    {
        using var e = New(2);
        using var stateful = New(1, cache: false);
        var r = new Random(274);
        var f = new IncFlags(40);
        for (int step = 0; step < 14; step++)
        {
            if (step > 0)
                f.Mutate(r);
            var cfg = f.Config();
            var got = e.UpdateState(cfg);
            var want = stateful.UpdateState(cfg);
            got.Success.Should().BeTrue(got.Error);
            want.Success.Should().BeTrue(want.Error);
            got.ChangedFlags.Should().Equal(want.ChangedFlags!.Order(StringComparer.Ordinal), $"step {step}");

            using var fresh = New(1);
            Update(fresh, cfg);
            foreach (var ctx in Contexts)
            {
                foreach (var k in f.Keys())
                    Canonical(e.EvaluateFlag(k, ctx)).Should().Be(Canonical(fresh.EvaluateFlag(k, ctx)), $"step {step}, flag {k}");
                Canonical(e.EvaluateAll(ctx)).Should().Be(Canonical(fresh.EvaluateAll(ctx)), $"step {step}: EvaluateAll");
            }
            Canonical(e.GetFlagSetMetadata()).Should().Be(Canonical(fresh.GetFlagSetMetadata()), $"step {step}");
        }
    }

    /// <summary>After an update that changes one flag, the instances keep the compiled flags that did not change.</summary>
    [Fact]
    public void IncrementalUpdateKeepsCompiledFlags()
    {
        using var e = New(1);
        var f = new IncFlags(60);
        Update(e, f.Config());
        var keys = f.Keys();
        var ctx = Contexts[1];
        e.EvaluateOnEveryInstance(keys, ctx);
        int cached = e.CompileCacheCount();
        cached.Should().Be(e.Cache.CacheFlags!.Count);

        f.Ver[1]++; // a targeting flag
        var res = e.UpdateState(f.Config());
        res.Success.Should().BeTrue(res.Error);
        res.ChangedFlags.Should().Equal("flag-1");
        e.EvaluateOnEveryInstance(["flag-3"], ctx); // unchanged: the instance only forgets flag-1
        e.CompileCacheCount().Should().Be(cached - 1);
        e.EvaluateOnEveryInstance(keys, ctx);
        e.CompileCacheCount().Should().Be(cached);

        // A removed flag is forgotten.
        f.Removed.Add(1);
        Update(e, f.Config());
        e.EvaluateOnEveryInstance(keys, ctx);
        e.CompileCacheCount().Should().Be(cached - 1);
    }

    /// <summary>
    /// Evaluations during incremental updates see one generation or the other (never an error),
    /// and leave no compiled flag of an old generation behind.
    /// </summary>
    [Fact]
    public async Task IncrementalUpdateConcurrent()
    {
        const int pool = 4;
        using var e = New(pool);
        var f = new IncFlags(60);
        Update(e, f.Config());
        var keys = f.Keys();
        using var cts = new CancellationTokenSource();
        int failures = 0;
        string? first = null;

        void Check(string key, EvaluationResult res)
        {
            if (res.ErrorCode != null && res.ErrorCode != "FLAG_NOT_FOUND" && Interlocked.Increment(ref failures) == 1)
                first = $"{key}: {JsonSerializer.Serialize(res)}";
        }

        var workers = Enumerable.Range(0, 8).Select(g => Task.Factory.StartNew(() =>
        {
            for (int i = 0; !cts.IsCancellationRequested; i++)
            {
                var ctx = Contexts[i % Contexts.Length];
                if (g % 2 == 0)
                {
                    foreach (var (k, res) in e.EvaluateAll(ctx))
                        Check(k, res);
                    continue;
                }
                var key = keys[i % keys.Length];
                Check(key, e.EvaluateFlag(key, ctx));
            }
        }, CancellationToken.None, TaskCreationOptions.LongRunning, TaskScheduler.Default)).ToArray();

        var r = new Random(1);
        var deadline = DateTime.UtcNow.AddSeconds(2);
        while (DateTime.UtcNow < deadline)
        {
            f.Mutate(r);
            Update(e, f.Config());
        }
        cts.Cancel();
        await Task.WhenAll(workers);
        failures.Should().Be(0, first);

        // Every instance compiles every current flag once more: its cache then holds exactly them.
        e.EvaluateOnEveryInstance(keys, Contexts[1]);
        e.CompileCacheCount().Should().Be(e.PoolCount * e.Cache.CacheFlags!.Count);
    }

    /// <summary>
    /// An update that changes 30% of the compiled flags logs each of their hashes once for the
    /// instances to forget, and does not reset the log (which would clear every instance's cache).
    /// </summary>
    [Fact]
    public void IncrementalUpdateForgetsChangedOnce()
    {
        using var e = New(1);
        var f = new IncFlags(300);
        Update(e, f.Config());
        var old = e.Cache;
        int changed = 0;
        for (int i = 0; i < f.Ver.Length; i++)
        {
            if (old.CacheFlags!.ContainsKey($"flag-{i}") && changed * 10 < 3 * old.CacheFlags.Count)
            {
                f.Ver[i]++;
                changed++;
            }
        }
        ulong logBase = e.Forgets.Base, epoch = e.Forgets.Epoch;
        var res = e.UpdateState(f.Config());
        res.Success.Should().BeTrue(res.Error);
        res.ChangedFlags.Should().HaveCount(changed);
        e.Forgets.Base.Should().Be(logBase, "the log is not reset at 30% changed");
        (e.Forgets.Epoch - epoch).Should().Be((ulong)changed);

        // Most flags changed: the log is reset.
        for (int i = 0; i < f.Ver.Length; i++)
            f.Ver[i]++;
        Update(e, f.Config());
        e.Forgets.Base.Should().BeGreaterThan(logBase);
    }

    /// <summary>An update that changes nothing keeps the snapshot and the generation.</summary>
    [Fact]
    public void IncrementalUpdateNoChange()
    {
        using var e = New(1);
        var f = new IncFlags(50);
        Update(e, f.Config());
        var snap = e.Cache;
        var res = e.UpdateState(f.Config());
        res.Success.Should().BeTrue(res.Error);
        res.ChangedFlags.Should().NotBeNull().And.BeEmpty();
        e.Cache.Should().BeSameAs(snap);

        // Any change does replace it.
        f.Ver[1]++;
        e.UpdateState(f.Config()).ChangedFlags.Should().Equal("flag-1");
        e.Cache.Should().NotBeSameAs(snap);
        e.Cache.Generation.Should().Be(snap.Generation + 1);
    }

    /// <summary>A flag compiled from a replaced snapshot is forgotten later only when the current snapshot holds it with another hash or not at all.</summary>
    [Fact]
    public void NoteCompiledOnlyStale()
    {
        using var e = New(1);
        var f = new IncFlags(12);
        Update(e, f.Config());
        var old = e.Cache;
        f.Ver[1]++;
        f.Removed.Add(2);
        Update(e, f.Config());
        var inst = e.Pool.TakeAllFree().Single();
        try
        {
            foreach (var k in new[] { "flag-1", "flag-2", "flag-3" })
                e.NoteCompiled(inst, old, k, old.CacheFlags![k].Hash);
            e.NoteCompiled(inst, e.Cache, "flag-1", 42); // the current snapshot: nothing to do
            inst.StaleCompiled.Should().Equal(old.CacheFlags!["flag-1"].Hash, old.CacheFlags["flag-2"].Hash);
        }
        finally
        {
            e.Pool.Return(inst);
        }
    }

    /// <summary>
    /// The recycle reference follows the flag set through incremental updates: it grows with it
    /// (an instance with every flag compiled is not recycled) and shrinks back, within a factor of
    /// what a whole prepare of the same set gives.
    /// </summary>
    [Fact]
    public void IncrementalUpdateRecycleReference()
    {
        using var e = New(1);
        long Whole(string cfg)
        {
            using var fresh = New(1);
            Update(fresh, cfg);
            return fresh.Pool.RecycleAbovePages;
        }
        void Within(string what, long got, long want) =>
            ((double)got).Should().BeInRange(0.6 * want, 1.5 * want, $"{what}: recycle reference {got} pages, a whole prepare {want}");

        const int step = 1000, steps = 5;
        var f = new IncFlags(step * steps);
        for (int i = step; i < f.Ver.Length; i++)
            f.Removed.Add(i);
        var small = f.Config();
        Update(e, small);
        for (int s = 2; s <= steps; s++)
        {
            for (int i = (s - 1) * step; i < s * step; i++)
                f.Removed.Remove(i);
            e.UpdateState(f.Config()).ChangedFlags.Should().HaveCount(step);
        }
        Within($"grown to {step * steps} flags", e.Pool.RecycleAbovePages, Whole(f.Config()));
        // Every flag compiled on the instance: it is still pooled, not recycled.
        e.EvaluateOnEveryInstance(f.Keys(), Contexts[1]);
        e.CompileCacheCount().Should().Be(e.Cache.CacheFlags!.Count,
            $"an instance with the grown set compiled was recycled (reference {e.Pool.RecycleAbovePages} pages)");
        Update(e, small);
        Within($"shrunk to {step} flags", e.Pool.RecycleAbovePages, Whole(small));
    }
    /// <summary>The free instances' compile calls (one instance per test below), taken and returned.</summary>
    private static long Compiles(FlagEvaluator e)
    {
        var all = e.Pool.TakeAllFree();
        try
        {
            return all.Sum(i => i.Compiles);
        }
        finally
        {
            foreach (var i in all) e.Pool.Return(i);
        }
    }

    /// <summary>Every free instance counts the flags its compile cache really holds.</summary>
    private static void AssertCountsMatch(FlagEvaluator e)
    {
        var all = e.Pool.TakeAllFree();
        try
        {
            foreach (var i in all)
                i.CountedCacheFlags.Should().Be(i.CompileCacheCount);
        }
        finally
        {
            foreach (var i in all) e.Pool.Return(i);
        }
    }

    /// <summary>
    /// A configuration with a flag the module gives no reuse token ("deep": its resolved targeting
    /// nests past the limit, so its payload is an error) and two ordinary targeting flags.
    /// </summary>
    private static string UntokenedConfig(string variant)
    {
        static string Nest(int n, string leaf) => string.Concat(Enumerable.Repeat("""{"!":""", n)) + leaf + new string('}', n);
        return $$$"""
            {"$evaluators":{"e0":{{{Nest(100, """{"$ref":"e1"}""")}}},"e1":{{{Nest(100, """{"$ref":"e2"}""")}}},"e2":{{{Nest(100, """{"var":"x"}""")}}}},
             "flags":{
              "deep":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"e0"},"on","off"]}},
              "a":{"state":"ENABLED","defaultVariant":"{{{variant}}}","variants":{"on":true,"off":false},"targeting":{"if":[{"==":[{"var":"k"},1]},"on","off"]}},
              "b":{"state":"ENABLED","defaultVariant":"on","variants":{"on":"x","off":"y"},"targeting":{"if":[{"==":[{"var":"k"},2]},"off",null]}}
            """ + "}}";
    }

    /// <summary>
    /// A flag held without a token is prepared on every update, so an update of an unchanged
    /// configuration is not a no-op (the snapshot is replaced), reports no change, and leaves
    /// the other flags incremental.
    /// </summary>
    [Fact]
    public void UntokenedFlagIsPreparedEverySync()
    {
        using var e = New(1);
        Update(e, UntokenedConfig("on"));
        e.Cache.Untokened.Should().Equal("deep");
        e.Cache.Reuse.Keys.Should().BeEquivalentTo("a", "b");

        var snap = e.Cache;
        var res = e.UpdateState(UntokenedConfig("on"));
        res.Success.Should().BeTrue(res.Error);
        res.ChangedFlags.Should().BeEmpty();
        e.LastPrepareIncremental.Should().BeTrue();
        e.Cache.Should().NotBeSameAs(snap, "the untokened flag is prepared again");
        e.Cache.Untokened.Should().Equal("deep");

        e.UpdateState(UntokenedConfig("off")).ChangedFlags.Should().Equal("a");
        e.LastPrepareIncremental.Should().BeTrue();

        using var fresh = New(1);
        Update(fresh, UntokenedConfig("off"));
        var ctx = new Dictionary<string, object?> { ["k"] = 2, ["x"] = true };
        foreach (var k in new[] { "deep", "a", "b" })
            Canonical(e.EvaluateFlag(k, ctx)).Should().Be(Canonical(fresh.EvaluateFlag(k, ctx)), k);
    }

    /// <summary>
    /// A flag whose evaluation is an error result is counted in the instance's cache only when the
    /// cache gained it (the module is asked), so the count matches the module's after repeated
    /// evaluations.
    /// </summary>
    [Fact]
    public void ErrorResultsCountOnlyWhatTheCacheGained()
    {
        using var e = New(1);
        Update(e, UntokenedConfig("on"));
        var ctx = new Dictionary<string, object?> { ["k"] = 1 };
        for (int i = 0; i < 5; i++)
        {
            e.EvaluateFlag("deep", ctx).IsError.Should().BeTrue();
            e.EvaluateFlag("a", ctx);
            e.EvaluateAll(ctx);
        }
        AssertCountsMatch(e);
    }

    /// <summary>
    /// A change to $evaluators makes every token stale: the module prepares the whole
    /// configuration, yet the instances forget only the flags whose payload changed (the ones
    /// referencing the evaluator) and keep the others compiled.
    /// </summary>
    [Fact]
    public void WholePrepareFallbackForgetsOnlyChangedPayloads()
    {
        using var e = New(1);
        using var stateful = New(1, cache: false);
        var f = new IncFlags(30);
        Update(e, f.Config());
        Update(stateful, f.Config());
        e.LastPrepareIncremental.Should().BeFalse("the first update has no tokens to send");
        e.EvaluateOnEveryInstance(f.Keys(), Contexts[1]);
        int compiled = e.CompileCacheCount();
        compiled.Should().Be(e.Cache.CacheFlags!.Count);

        ulong logBase = e.Forgets.Base, epoch = e.Forgets.Epoch;
        f.Evaluator += "x";
        var res = e.UpdateState(f.Config());
        res.Success.Should().BeTrue(res.Error);
        e.LastPrepareIncremental.Should().BeFalse("a changed $evaluators makes every token stale");
        res.ChangedFlags.Should().Equal(stateful.UpdateState(f.Config()).ChangedFlags!.Order(StringComparer.Ordinal));
        // flag-3, 9, 15, 21, 27 reference isAdmin: only their payloads changed.
        int referencing = Enumerable.Range(0, 30).Count(i => i % 6 == 3);
        e.Forgets.Base.Should().Be(logBase);
        (e.Forgets.Epoch - epoch).Should().Be((ulong)referencing);

        long before = Compiles(e);
        e.EvaluateOnEveryInstance(f.Keys(), Contexts[1]);
        (Compiles(e) - before).Should().Be(referencing);
        e.CompileCacheCount().Should().Be(compiled);

        using var fresh = New(1);
        Update(fresh, f.Config());
        foreach (var ctx in Contexts)
            Canonical(e.EvaluateAll(ctx)).Should().Be(Canonical(fresh.EvaluateAll(ctx)));
    }

    /// <summary>EvaluateAll (the batch path) after an update compiles only the changed flag and keeps the rest.</summary>
    [Fact]
    public void BatchKeepsCompiledFlags()
    {
        using var e = New(1);
        var f = new IncFlags(60);
        Update(e, f.Config());
        var ctx = Contexts[1];
        e.EvaluateAll(ctx);
        int compiled = e.CompileCacheCount();
        compiled.Should().Be(e.Cache.CacheFlags!.Count);
        long before = Compiles(e);
        e.EvaluateAll(ctx);
        Compiles(e).Should().Be(before, "every flag is a hit");

        f.Ver[1]++;
        e.UpdateState(f.Config()).ChangedFlags.Should().Equal("flag-1");
        e.EvaluateAll(ctx);
        (Compiles(e) - before).Should().Be(1, "only the changed flag compiles again");
        e.CompileCacheCount().Should().Be(compiled, "the old flag-1 is forgotten");
        AssertCountsMatch(e);

        using var fresh = New(1);
        Update(fresh, f.Config());
        Canonical(e.EvaluateAll(ctx)).Should().Be(Canonical(fresh.EvaluateAll(ctx)));
    }

    /// <summary>
    /// An evaluation that compiles a flag from a snapshot an update replaced (and logged) just
    /// before the compile leaves that hash noted on its instance, which drops it on its next use.
    /// </summary>
    [Fact]
    public void RacingCompileIsDroppedOnNextUse()
    {
        using var e = New(1);
        var f = new IncFlags(12);
        Update(e, f.Config());
        var old = e.Cache;
        var oldHash = old.CacheFlags!["flag-1"].Hash;
        f.Ver[1]++;
        var next = f.Config();
        bool raced = false;
        e.BeforeEvaluate = _ =>
        {
            if (raced)
                return;
            raced = true;
            // The evaluation has read the old snapshot and holds the instance: update now, on
            // another thread (the update takes no instance from the pool).
            Task.Run(() => Update(e, next)).Wait();
        };
        e.EvaluateFlag("flag-1", Contexts[1]); // compiles the old flag-1 after the update logged it
        e.BeforeEvaluate = null;
        e.Cache.Should().NotBeSameAs(old);
        e.CompileCacheCount().Should().Be(1, "the old flag-1, compiled from the replaced snapshot");

        var inst = e.Pool.TakeAllFree().Single();
        try
        {
            inst.StaleCompiled.Should().Equal(oldHash);
        }
        finally
        {
            e.Pool.Return(inst);
        }
        e.EvaluateFlag("flag-2", Contexts[1]);
        e.CompileCacheCount().Should().Be(1, "the old flag-1 is dropped, flag-2 compiled");
        e.EvaluateFlag("flag-1", Contexts[1]);
        e.CompileCacheCount().Should().Be(2);
        AssertCountsMatch(e);
    }

    /// <summary>The log keeps at most MaxLength hashes; an instance behind what it keeps clears its whole cache.</summary>
    [Fact]
    public void ForgetLogOverflowClearsInstancesBehind()
    {
        var log = new ForgetLog();
        log.Add(Enumerable.Range(1, ForgetLog.MaxLength + 10).Select(i => (ulong)i).ToArray());
        log.Base.Should().BeGreaterThan(0);
        log.Epoch.Should().Be((ulong)ForgetLog.MaxLength + 10);
        log.Since(0).All.Should().BeTrue();
        var (hashes, epoch, all) = log.Since(log.Base);
        all.Should().BeFalse();
        epoch.Should().Be(log.Epoch);
        hashes.Should().HaveCount((int)(log.Epoch - log.Base));
        hashes[^1].Should().Be((ulong)ForgetLog.MaxLength + 10);
        log.Since(log.Epoch).Hashes.Should().BeEmpty();

        ulong before = log.Epoch;
        log.Reset();
        log.Epoch.Should().Be(before + 1);
        log.Since(before).All.Should().BeTrue();
        log.Since(log.Epoch).All.Should().BeFalse();

        // An instance behind the trimmed log.
        using var e = New(1);
        var f = new IncFlags(30);
        Update(e, f.Config());
        e.EvaluateOnEveryInstance(f.Keys(), Contexts[1]);
        e.CompileCacheCount().Should().Be(e.Cache.CacheFlags!.Count);
        e.Forgets.Add(Enumerable.Range(1, ForgetLog.MaxLength + 1).Select(i => (ulong)i).ToArray());
        e.EvaluateFlag("flag-1", Contexts[1]);
        e.CompileCacheCount().Should().Be(1, "the instance cleared its cache, then compiled flag-1");
        AssertCountsMatch(e);
    }
}

using System.Text.Json;
using FluentAssertions;
using Xunit;
using static FlagdEvaluator.Tests.IncrementalTests;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Incremental stateful updates (load_flags_since, #330 / #331): an update loads only the flags
/// that changed, in an instance spawned from the current generation, and gives what a whole load
/// gives. Mirrors go/stateful_incremental_test.go.
/// </summary>
public class StatefulIncrementalTests
{
    private static FlagEvaluator New(int poolMin, int poolMax, bool permissive = false) =>
        new(new FlagEvaluatorOptions
        {
            PoolMin = poolMin,
            PoolMax = poolMax,
            UseCompileCache = false,
            PermissiveValidation = permissive,
        });

    private static UpdateStateResult Update(FlagEvaluator e, string config)
    {
        var r = e.UpdateState(config);
        r.Success.Should().BeTrue(r.Error);
        return r;
    }

    /// <summary>
    /// An evaluator updated incrementally reports the changed flags a whole load reports and answers
    /// every flag as a fresh evaluator loaded with the same configuration; a rejected update keeps
    /// the generation serving.
    /// </summary>
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void IncrementalMatchesWhole(bool permissive)
    {
        using var e = New(2, 2, permissive);
        using var whole = New(2, 2, permissive);
        var r = new Random(330);
        var f = new IncFlags(60);
        for (int step = 0; step < 24; step++)
        {
            if (step > 0)
                f.Mutate(r);
            var cfg = f.Config();
            if (step % 7 == 6)
            {
                // A rejected configuration (an unknown default variant).
                const string bad = """{"flags":{"x":{"state":"ENABLED","defaultVariant":"nope","variants":{"a":1}}}}""";
                var gen = e.Cache.Generation;
                e.UpdateState(bad).Success.Should().BeFalse($"step {step}: a bad configuration loaded");
                e.Cache.Generation.Should().Be(gen, $"step {step}: a rejection changed the generation");
            }
            whole.WholeOnly();
            var got = e.UpdateState(cfg);
            var want = whole.UpdateState(cfg);
            got.Success.Should().BeTrue(got.Error);
            want.Success.Should().BeTrue(want.Error);
            got.ChangedFlags.Should().Equal(want.ChangedFlags, $"step {step}");

            using var fresh = New(1, 1, permissive);
            Update(fresh, cfg);
            foreach (var ctx in Contexts)
            {
                foreach (var k in f.Keys())
                    Canonical(e.EvaluateFlag(k, ctx)).Should().Be(Canonical(fresh.EvaluateFlag(k, ctx)), $"step {step}, flag {k}");
                Canonical(e.EvaluateAll(ctx)).Should().Be(Canonical(fresh.EvaluateAll(ctx)), $"step {step}: EvaluateAll");
            }
            Canonical(e.GetFlagSetMetadata()).Should().Be(Canonical(fresh.GetFlagSetMetadata()), $"step {step}");
        }
        var stats = e.IncrementalStats;
        stats.Loads.Should().BeGreaterThanOrEqualTo(10);
        stats.Errors.Should().Be(0, stats.LastError);
        whole.IncrementalStats.Loads.Should().Be(0);
    }

    /// <summary>
    /// An incremental load whose memory would be larger than the last whole load's is dropped: the
    /// update loads the whole configuration, so a generation never holds more than a whole load.
    /// </summary>
    [Fact]
    public void PageGuard()
    {
        using var e = New(1, 1);
        var f = new IncFlags(50);
        Update(e, f.Config());
        long whole = e.WholePages;
        f.Ver[7]++;
        Update(e, f.Config()).ChangedFlags.Should().Equal("flag-7");
        e.IncrementalStats.Loads.Should().Be(1);
        e.Pool.Current.Pages.Should().BeLessThanOrEqualTo(whole);

        // Pretend the last whole load was smaller than any image.
        e.WholePages = 1;
        f.Ver[8]++;
        Update(e, f.Config()).ChangedFlags.Should().Equal("flag-8");
        e.IncrementalStats.Loads.Should().Be(1, "the guard kept an incremental load");
        e.WholePages.Should().Be(e.Pool.Current.Pages);
        e.IncrementalStats.Errors.Should().Be(0);
    }

    /// <summary>
    /// A sync that removes most flags is loaded whole: WASM memory never shrinks, so an incremental
    /// copy would keep the larger set's size. The generation then takes what a whole load of the
    /// remaining flags takes.
    /// </summary>
    [Fact]
    public void ShrinkingSet()
    {
        using var e = New(1, 1);
        var f = new IncFlags(3000);
        Update(e, f.Config());
        long big = e.Pool.Current.Pages;
        // A few removals stay incremental.
        for (int i = 0; i < 30; i++)
            f.Removed.Add(i);
        Update(e, f.Config()).ChangedFlags.Should().HaveCount(30);
        e.IncrementalStats.Loads.Should().Be(1);
        // Then 90% go: below 3/4 of the whole load's count, loaded whole.
        for (int i = 300; i < 3000; i++)
            f.Removed.Add(i);
        Update(e, f.Config());
        e.IncrementalStats.Loads.Should().Be(1);

        using var fresh = New(1, 1);
        Update(fresh, f.Config());
        long got = e.Pool.Current.Pages, want = fresh.Pool.Current.Pages;
        got.Should().BeLessThan(big);
        got.Should().BeLessThanOrEqualTo(want);
        foreach (var ctx in Contexts)
            Canonical(e.EvaluateAll(ctx)).Should().Be(Canonical(fresh.EvaluateAll(ctx)));
        e.IncrementalStats.Errors.Should().Be(0);
    }

    /// <summary>
    /// Evaluations running during incremental syncs (EvaluateFlag on four threads, EvaluateAll on
    /// two) see one generation or the other: none is an error, and EvaluateAll always has every
    /// flag.
    /// </summary>
    [Fact]
    public async Task Concurrent()
    {
        using var e = New(2, 4);
        // flag-0 (static) carries the version: each sync changes it and a few targeting flags.
        var f = new IncFlags(200);
        Update(e, f.Config());
        using var cts = new CancellationTokenSource();
        int failures = 0;
        long evals = 0;
        string? first = null;

        void Fail(string message)
        {
            if (Interlocked.Increment(ref failures) == 1)
                first = message;
        }

        var workers = Enumerable.Range(0, 6).Select(g => Task.Factory.StartNew(() =>
        {
            var ctx = Contexts[g % Contexts.Length];
            while (!cts.IsCancellationRequested)
            {
                if (g >= 4)
                {
                    var all = e.EvaluateAll(ctx);
                    if (all.Count != 200)
                        Fail($"EvaluateAll: {all.Count} flags");
                    foreach (var (k, res) in all)
                    {
                        if (res.Reason == "ERROR")
                            Fail($"EvaluateAll {k}: {res.ErrorMessage}");
                    }
                    Interlocked.Add(ref evals, all.Count);
                    continue;
                }
                foreach (var k in new[] { "flag-0", "flag-1", "flag-3", "flag-7", "flag-199" })
                {
                    var res = e.EvaluateFlag(k, ctx);
                    if (res.Reason == "ERROR")
                        Fail($"{k}: {res.ErrorMessage}");
                    Interlocked.Increment(ref evals);
                }
            }
        }, CancellationToken.None, TaskCreationOptions.LongRunning, TaskScheduler.Default)).ToArray();

        var r = new Random(7);
        for (int step = 0; step < 40; step++)
        {
            f.Ver[0]++;
            for (int n = 0; n < 3; n++)
                f.Ver[1 + r.Next(199)]++;
            Update(e, f.Config());
        }
        cts.Cancel();
        await Task.WhenAll(workers);
        failures.Should().Be(0, first);
        e.IncrementalStats.Loads.Should().BeGreaterThanOrEqualTo(35);
        JsonSerializer.Serialize(e.EvaluateFlag("flag-0", null).Value).Should().Be("41");
        Interlocked.Read(ref evals).Should().BePositive();
    }
}

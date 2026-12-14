using System.Collections.Concurrent;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The elastic instance pool (issue #160): snapshot spawn, grow, shrink, recycle, replace on
/// update and recovery from a trap.
/// </summary>
public class PoolTests
{
    private const string ConfigA = """
        {"flags": {"probe": {"state": "ENABLED", "defaultVariant": "a-off",
          "variants": {"a-on": "a1", "a-off": "a0"},
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "a-on", "a-off"]}}}}
        """;

    // Different variant names, values and flag order: an instance of one generation evaluated
    // with the other's variant table or indices would show up as a mixed pair or an error.
    private const string ConfigB = """
        {"flags": {
          "other": {"state": "ENABLED", "defaultVariant": "x", "variants": {"x": 1, "y": 2},
            "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "y", "x"]}},
          "probe": {"state": "ENABLED", "defaultVariant": "b-off",
            "variants": {"b-off": "b0", "b-on": "b1", "b-mid": "bm"},
            "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "b-on", "b-off"]}}}}
        """;

    private static readonly Dictionary<string, object?> Premium = new() { ["tier"] = "premium", ["targetingKey"] = "u" };

    /// A pool on its own runtime, from a set-up instance, as the evaluator builds it.
    private sealed class TestPool : IDisposable
    {
        internal readonly WasmRuntime Runtime = new();
        internal readonly InstancePool Pool;
        internal long Now;

        internal TestPool(int min, int max, TimeSpan idleTimeout)
        {
            var first = WasmInstance.Create(Runtime, false, false);
            Pool = new InstancePool(first.CaptureSnapshot(0, null), s => WasmInstance.Spawn(Runtime, s, false),
                min, max, idleTimeout, first, clock: () => Interlocked.Read(ref Now));
        }

        public void Dispose()
        {
            Pool.Dispose();
            Runtime.Dispose();
        }
    }

    private static FlagEvaluator New(bool cache, int min = 2, int max = 4) => new(new FlagEvaluatorOptions
    {
        PoolMin = min,
        PoolMax = max,
        UseCompileCache = cache,
    });

    [Fact]
    public void InvalidValidationModeIsRejected()
    {
        using var runtime = new WasmRuntime();
        using var inst = WasmInstance.Create(runtime, false, false);
        inst.SetValidationMode(1);
        inst.SetValidationMode(2);
        inst.SetValidationMode(0);
        var act = () => inst.SetValidationMode(3);
        act.Should().Throw<EvaluatorException>().WithMessage("*invalid mode*");
    }

    [Fact]
    public void DefaultsToTwoInstancesGrowingToTheProcessorCount()
    {
        using var ev = new FlagEvaluator();
        ev.Pool.Min.Should().Be(2);
        ev.Pool.Max.Should().Be(Math.Max(Environment.ProcessorCount, 2));
        ev.PoolCount.Should().Be(2);
    }

    [Fact]
    public void PoolMaxIsRaisedToPoolMin()
    {
        using var ev = New(cache: false, min: 3, max: 1);
        ev.Pool.Max.Should().Be(3);
    }

    [Fact]
    public void StartsWithMinInstancesSpawnedFromTheSetupSnapshot()
    {
        using var ev = New(cache: false);
        ev.PoolCount.Should().Be(2);
        var all = ev.Pool.TakeAllFree();
        all.Should().HaveCount(2);
        all.Count(i => i.Spawned).Should().Be(1, "one instance ran setup, the other is its copy");
        all.Should().OnlyContain(i => i.Generation == 0);
        foreach (var i in all) ev.Pool.Return(i);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void GrowsToMaxUnderSustainedContentionAndNeverBeyond(bool cache)
    {
        using var ev = New(cache, min: 2, max: 4);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        ev.PoolCount.Should().Be(2);

        using var cts = new CancellationTokenSource(TimeSpan.FromSeconds(30));
        var errors = new ConcurrentBag<string>();
        var threads = Enumerable.Range(0, 16).Select(_ => new Thread(() =>
        {
            while (!cts.IsCancellationRequested && ev.PoolCount < 4)
            {
                var r = ev.EvaluateFlag("probe", Premium);
                if (r.Variant != "a-on") errors.Add($"{r.Variant} {r.ErrorMessage}");
            }
        })).ToList();
        threads.ForEach(t => t.Start());
        threads.ForEach(t => t.Join());

        errors.Should().BeEmpty();
        ev.PoolCount.Should().Be(4);
        ev.Pool.Peak.Should().Be(4);
    }

    [Fact]
    public void ShrinksToMinAfterIdle()
    {
        using var p = new TestPool(min: 2, max: 4, idleTimeout: TimeSpan.FromSeconds(60));
        // One thread holding every instance grows the pool to max: each take beyond the free
        // ones waits out the grow rule, then spawns.
        var held = Enumerable.Range(0, 4).Select(_ => p.Pool.Take()).ToList();
        p.Pool.Count.Should().Be(4);
        held.ForEach(p.Pool.Return);

        // The first window saw no free instance (all four were taken): nothing was idle all along.
        Interlocked.Add(ref p.Now, 61_000);
        p.Pool.Return(p.Pool.Take());
        p.Pool.Count.Should().Be(4);

        // In the next window at least three stayed free throughout: retire down to min.
        Interlocked.Add(ref p.Now, 61_000);
        p.Pool.Return(p.Pool.Take());
        p.Pool.Count.Should().Be(2);

        // Never below min.
        Interlocked.Add(ref p.Now, 61_000);
        p.Pool.Return(p.Pool.Take());
        Interlocked.Add(ref p.Now, 61_000);
        p.Pool.Return(p.Pool.Take());
        p.Pool.Count.Should().Be(2);
    }

    [Fact]
    public void ShrinksWithTheRealClock()
    {
        using var ev = new FlagEvaluator(new FlagEvaluatorOptions
        {
            PoolMin = 1,
            PoolMax = 3,
            IdleTimeout = TimeSpan.FromMilliseconds(20),
        });
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        var held = Enumerable.Range(0, 3).Select(_ => ev.Pool.Take()).ToList();
        held.ForEach(ev.Pool.Return);
        ev.PoolCount.Should().Be(3);

        var deadline = DateTime.UtcNow.AddSeconds(10);
        while (ev.PoolCount > 1 && DateTime.UtcNow < deadline)
        {
            Thread.Sleep(25);
            ev.EvaluateFlag("probe", Premium).Variant.Should().Be("a-on");
        }
        ev.PoolCount.Should().Be(1);
    }

    [Fact]
    public void RecyclesAnInstanceWhoseMemoryGrewPastTwiceTheSnapshot()
    {
        using var p = new TestPool(min: 1, max: 2, idleTimeout: TimeSpan.FromMinutes(1));
        var pages = p.Pool.Current.Pages;

        var inst = p.Pool.Take();
        inst.GrowMemoryForTest(pages); // exactly twice: still pooled
        p.Pool.Return(inst);
        inst.Disposed.Should().BeFalse();
        p.Pool.Count.Should().Be(1);

        inst = p.Pool.Take();
        inst.GrowMemoryForTest(1); // past twice: retired
        p.Pool.Return(inst);
        inst.Disposed.Should().BeTrue();
        // The returning thread spawned the replacement, at the snapshot's size.
        p.Pool.Count.Should().Be(1);

        var fresh = p.Pool.Take();
        fresh.Should().NotBeSameAs(inst);
        fresh.MemoryPages.Should().Be(pages);
        p.Pool.Return(fresh);
        p.Pool.Count.Should().Be(1);
    }

    [Fact]
    public void UpdateReplacesInstancesWithTheNewGeneration()
    {
        using var ev = New(cache: false, min: 2, max: 4);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        var gen = ev.Pool.Current.Generation;
        gen.Should().Be(1);

        var held = ev.Pool.Take(); // checked out across the update
        ev.UpdateState(ConfigB).Success.Should().BeTrue();
        ev.Pool.Current.Generation.Should().Be(2);

        // The free instances were replaced; the one checked out is retired when returned.
        held.Generation.Should().Be(1);
        ev.Pool.Return(held);
        held.Disposed.Should().BeTrue();

        var all = ev.Pool.TakeAllFree();
        all.Should().NotBeEmpty().And.OnlyContain(i => i.Generation == 2);
        foreach (var i in all) ev.Pool.Return(i);
        ev.EvaluateFlag("probe", Premium).Variant.Should().Be("b-on");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void UpdateIsAtomicForConcurrentEvaluations(bool cache)
    {
        using var ev = New(cache, min: 2, max: 4);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();

        var valid = new HashSet<string> { "a-on=a1", "b-on=b1" };
        var errors = new ConcurrentBag<string>();
        using var cts = new CancellationTokenSource();
        var threads = Enumerable.Range(0, 8).Select(_ => new Thread(() =>
        {
            while (!cts.IsCancellationRequested)
            {
                var r = ev.EvaluateFlag("probe", Premium);
                var pair = $"{r.Variant}={(r.Value.HasValue ? r.Value.Value.ToString() : "null")}";
                if (!valid.Contains(pair)) errors.Add($"{pair} {r.Reason} {r.ErrorCode} {r.ErrorMessage}");
            }
        })).ToList();
        threads.ForEach(t => t.Start());
        for (int i = 0; i < 60; i++)
            ev.UpdateState(i % 2 == 0 ? ConfigB : ConfigA).Success.Should().BeTrue();
        cts.Cancel();
        threads.ForEach(t => t.Join());

        errors.Should().BeEmpty();
        ev.Pool.Peak.Should().BeLessThanOrEqualTo(4);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void AFailedUpdateLeavesTheOldGenerationServing(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        var current = ev.Pool.Current;
        var instances = ev.Pool.TakeAllFree();
        foreach (var i in instances) ev.Pool.Return(i);

        var failed = ev.UpdateState("""{"flags": {"probe": {"state": "ENABLED"}}}""");
        failed.Success.Should().BeFalse();
        failed.Error.Should().NotBeNullOrEmpty();
        ev.UpdateState("{ not json").Success.Should().BeFalse();

        ev.Pool.Current.Should().BeSameAs(current);
        var after = ev.Pool.TakeAllFree();
        after.Should().HaveCount(instances.Count).And.OnlyContain(i => instances.Contains(i) && !i.Disposed);
        foreach (var i in after) ev.Pool.Return(i);
        ev.EvaluateFlag("probe", Premium).Variant.Should().Be("a-on");
    }

    [Theory]
    [InlineData(false, 1)]
    [InlineData(true, 1)]
    [InlineData(false, 2)]
    [InlineData(true, 2)]
    public void ATrapRetiresTheInstanceAndTheNextEvaluationRunsOnAFreshOne(bool cache, int min)
    {
        using var ev = New(cache, min: min, max: min);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        ev.EvaluateFlag("probe", Premium).Variant.Should().Be("a-on");

        WasmInstance? trapped = null;
        ev.BeforeEvaluate = inst =>
        {
            trapped = inst;
            ev.BeforeEvaluate = null;
            inst.TrapForTest(); // a real guest trap: out-of-bounds memory access
        };
        var r = ev.EvaluateFlag("probe", Premium);
        r.Reason.Should().Be("ERROR");
        r.ErrorCode.Should().Be("GENERAL");
        r.ErrorMessage.Should().StartWith("WASM instance trapped");
        trapped.Should().NotBeNull();
        trapped!.Disposed.Should().BeTrue();
        ev.PoolCount.Should().Be(min, "the evaluation that trapped spawned the replacement");
        var free = ev.Pool.TakeAllFree();
        free.Should().HaveCount(min).And.NotContain(trapped);
        foreach (var i in free) ev.Pool.Return(i);

        var used = new List<WasmInstance>();
        ev.BeforeEvaluate = used.Add;
        for (int i = 0; i < 4; i++)
            ev.EvaluateFlag("probe", Premium).Variant.Should().Be("a-on");
        used.Should().NotContain(trapped);
        ev.PoolCount.Should().Be(min);
        if (min == 1)
            used.Should().OnlyContain(i => i.Spawned, "the replacement is spawned from the snapshot");
    }

    /// Checks out <paramref name="n"/> instances, growing the pool as sustained contention would.
    private static List<WasmInstance> CheckOut(FlagEvaluator ev, int n) =>
        Enumerable.Range(0, n).Select(_ => ev.Pool.Take()).ToList();

    [Fact]
    public void InstancesReturnedAfterAnUpdateAreReplacedUpToMinWithoutAnotherEvaluation()
    {
        using var ev = New(cache: false, min: 2, max: 4);
        ev.UpdateState(ConfigA).Success.Should().BeTrue();
        var held = CheckOut(ev, 4);
        ev.PoolCount.Should().Be(4);
        ev.UpdateState(ConfigB).Success.Should().BeTrue();
        ev.PoolCount.Should().Be(4, "full: the loader is not kept");

        foreach (var inst in held)
        {
            ev.Pool.Return(inst);
            inst.Disposed.Should().BeTrue();
            ev.PoolCount.Should().BeInRange(2, 4);
        }
        ev.PoolCount.Should().Be(2);
        var all = ev.Pool.TakeAllFree();
        all.Should().HaveCount(2).And.OnlyContain(i => i.Generation == 2 && !i.Disposed);
        foreach (var i in all) ev.Pool.Return(i);
        ev.EvaluateFlag("probe", Premium).Variant.Should().Be("b-on");
    }

    [Fact]
    public void ConcurrentRetiresRefillToMinAndNeverPassMax()
    {
        for (int round = 0; round < 20; round++)
        {
            using var ev = New(cache: false, min: 2, max: 4);
            ev.UpdateState(ConfigA).Success.Should().BeTrue();
            var held = CheckOut(ev, 4);
            ev.UpdateState(ConfigB).Success.Should().BeTrue();

            using var go = new ManualResetEventSlim();
            var threads = held.Select((inst, i) => new Thread(() =>
            {
                go.Wait();
                if (i % 2 == 0)
                    ev.Pool.Retire(inst); // as after a trap
                else
                    ev.Pool.Return(inst); // old generation
            })).ToList();
            threads.ForEach(t => t.Start());
            go.Set();
            threads.ForEach(t => t.Join());

            ev.Pool.Peak.Should().Be(4, "replacements never take the pool past max");
            ev.PoolCount.Should().Be(2);
            var all = ev.Pool.TakeAllFree();
            all.Should().HaveCount(2).And.OnlyContain(i => i.Generation == 2 && !i.Disposed);
            foreach (var i in all) ev.Pool.Return(i);
        }
    }
}

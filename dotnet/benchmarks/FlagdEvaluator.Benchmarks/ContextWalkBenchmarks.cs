using BenchmarkDotNet.Attributes;
using BenchmarkDotNet.Jobs;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// The two context filters over (filter keys, context keys) pairs around the gate (#343): the
/// numbers behind <c>ContextFilter.WalkContext</c>. Every context key is a filter key (the context
/// walk's worst case). Mirrors BenchmarkFilteredContextWalks in go/.
/// Run: <c>dotnet run -c Release -- --filter '*ContextWalkBenchmarks*'</c>.
/// </summary>
[SimpleJob(RuntimeMoniker.HostProcess, launchCount: 1, warmupCount: 3, iterationCount: 5)]
public class ContextWalkBenchmarks
{
    [Params("9/8", "32/2", "32/8", "64/4", "64/8", "64/16", "64/40", "256/16", "256/32", "256/64", "4096/2", "4096/256", "4096/512", "4096/2048")]
    public string Case { get; set; } = "";

    private ContextFilter _filter = null!;
    private Dictionary<string, object?> _ctx = null!;

    [GlobalSetup]
    public void Setup()
    {
        var parts = Case.Split('/');
        int plan = int.Parse(parts[0]), ctx = int.Parse(parts[1]);
        var keys = Enumerable.Range(0, plan).Select(i => $"key{i:D5}").ToArray();
        _filter = new ContextFilter(keys);
        _ctx = Enumerable.Range(0, ctx).ToDictionary(i => keys[i * plan / ctx], _ => (object?)"value");
    }

    [Benchmark(Baseline = true)]
    public int FilterWalk() => ContextSerializer.SerializeFilterWalk(_ctx, _filter).Length;

    [Benchmark]
    public int ContextWalk() => ContextSerializer.SerializeContextWalk(_ctx, _filter).Length;
}

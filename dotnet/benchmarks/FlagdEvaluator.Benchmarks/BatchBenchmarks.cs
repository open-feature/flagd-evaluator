using BenchmarkDotNet.Attributes;
using static FlagdEvaluator.Benchmarks.UnifiedFixture;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// Bulk evaluation (OFREP bulk, ResolveAll): EvaluateAll against an EvaluateFlag per flag, over
/// N generated flags (half static, half targeting), serial, parallel (one task per core) and
/// oversubscribed (4x the cores, where per-flag bulk collapses on the busy pool, #178). Mirrors
/// BenchmarkBulk in go/. Reported per bulk request (OperationsPerInvoke = 1 for serial; the
/// parallel ones run <see cref="Requests"/> requests per task).
/// Run: <c>dotnet run -c Release -- --filter '*BatchBenchmarks*'</c>.
/// </summary>
[MemoryDiagnoser]
public class BatchBenchmarks
{
    private const int Requests = 20;

    [Params(56, 1006)]
    public int Flags { get; set; }

    [Params(false, true)]
    public bool CompileCache { get; set; }

    private Eval.FlagEvaluator _ev = null!;
    private string[] _keys = null!;
    private Dictionary<string, object?> _ctx = null!;

    [GlobalSetup]
    public void Setup()
    {
        var config = GenerateFlags(Flags);
        _ev = NewEvaluator(config, CompileCache);
        _ctx = EvaluatorContext(Ctx.Small);
        _keys = Enumerable.Range(0, Flags).Select(i => $"flag-{i}").ToArray();
        // Fail loudly when the batch differs from per-flag evaluation (throws).
        var all = _ev.EvaluateAll(_ctx);
        foreach (var k in _keys)
        {
            var a = all[k];
            var b = _ev.EvaluateFlag(k, _ctx);
            if (a.Variant != b.Variant || a.Reason != b.Reason || a.ErrorCode != b.ErrorCode)
                throw new InvalidOperationException($"EvaluateAll differs from EvaluateFlag for {k}");
        }
    }

    [GlobalCleanup]
    public void Cleanup() => _ev.Dispose();

    private int PerFlag()
    {
        int n = 0;
        foreach (var k in _keys)
            if (!_ev.EvaluateFlag(k, _ctx).IsError) n++;
        return n;
    }

    private int Batch() => _ev.EvaluateAll(_ctx).Count;

    private void Run(Func<int> work, int tasks)
    {
        var ts = new Task[tasks];
        for (int t = 0; t < tasks; t++)
            ts[t] = Task.Run(() => { for (int i = 0; i < Requests; i++) work(); });
        Task.WaitAll(ts);
    }

    [Benchmark] public int Serial_PerFlag() => PerFlag();
    [Benchmark] public int Serial_Batch() => Batch();

    [Benchmark(OperationsPerInvoke = Requests)]
    public void Parallel_PerFlag() => Run(PerFlag, Environment.ProcessorCount);

    [Benchmark(OperationsPerInvoke = Requests)]
    public void Parallel_Batch() => Run(Batch, Environment.ProcessorCount);

    [Benchmark(OperationsPerInvoke = Requests)]
    public void Oversubscribed_PerFlag() => Run(PerFlag, 4 * Environment.ProcessorCount);

    [Benchmark(OperationsPerInvoke = Requests)]
    public void Oversubscribed_Batch() => Run(Batch, 4 * Environment.ProcessorCount);
}

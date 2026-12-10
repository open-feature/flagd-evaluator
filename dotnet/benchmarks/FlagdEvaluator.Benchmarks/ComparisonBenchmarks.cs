using BenchmarkDotNet.Attributes;
using OpenFeature.Model;
using OpenFeature.Providers.Flagd.Core;
using static FlagdEvaluator.Benchmarks.UnifiedFixture;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// Unified cross-language comparison suite (benchmarks/shared/SPEC.md), U1–U7:
/// this repo's Wasmtime-based evaluator (stateful mode, and compile-cache mode, the default, as
/// <c>EvaluatorCache</c>) vs the published OpenFeature.Providers.Flagd.Core (NuGet).
///
/// Method names are <c>{Scenario}_{Impl}</c>; benchmarks/run-dotnet.sh relies on that to build
/// the spec-schema JSON.
///
/// U6/U7 (concurrency): each invocation starts N tasks on the thread pool (min threads = core count,
/// so N &lt;= cores run truly in parallel); each task performs <see cref="OpsPerThread"/> evaluations.
/// <c>OperationsPerInvoke = N * OpsPerThread</c>, so the reported Mean is wall-clock time divided by the
/// total number of evaluations, i.e. the inverse of aggregate throughput (ops/s = 1e9 / Mean).
/// Per-thread latency is approximately Mean * N. Allocated bytes (MemoryDiagnoser uses the process-wide
/// GC.GetTotalAllocatedBytes) are likewise per evaluation and include a negligible share of task overhead.
/// </summary>
[MemoryDiagnoser]
public class ComparisonBenchmarks
{
    public const int OpsPerThread = 1000;

    private Eval.FlagEvaluator _evaluator = null!;
    private Eval.FlagEvaluator _evaluatorCache = null!;
    private FlagdCore _core = null!;

    private Dictionary<string, object?> _evEmpty = null!, _evSmall = null!, _evLarge = null!, _evSemver = null!;
    private EvaluationContext _coreEmpty = null!, _coreSmall = null!, _coreLarge = null!, _coreSemver = null!;

    [GlobalSetup]
    public void Setup()
    {
        _evaluator = NewEvaluator(FlagsJson);
        _evaluatorCache = NewEvaluator(FlagsJson, compileCache: true);
        _core = NewCore(FlagsJson);

        _evEmpty = EvaluatorContext(Ctx.Empty);
        _evSmall = EvaluatorContext(Ctx.Small);
        _evLarge = EvaluatorContext(Ctx.Large);
        _evSemver = EvaluatorContext(Ctx.SmallSemver);
        _coreEmpty = CoreContext(Ctx.Empty);
        _coreSmall = CoreContext(Ctx.Small);
        _coreLarge = CoreContext(Ctx.Large);
        _coreSemver = CoreContext(Ctx.SmallSemver);

        // Fail loudly on any correctness difference (throws).
        VerifyEvaluator(_evaluator);
        VerifyEvaluator(_evaluatorCache);
        VerifyCore(_core);
    }

    [GlobalCleanup]
    public void Cleanup()
    {
        _evaluator.Dispose();
        _evaluatorCache.Dispose();
    }

    // U1: simple-bool, EMPTY
    [Benchmark] public Eval.EvaluationResult U1_Evaluator() => _evaluator.EvaluateFlag("simple-bool", _evEmpty);
    [Benchmark] public Eval.EvaluationResult U1_EvaluatorCache() => _evaluatorCache.EvaluateFlag("simple-bool", _evEmpty);
    [Benchmark] public ResolutionDetails<bool> U1_FlagdCore() => _core.ResolveBoolean("simple-bool", false, _coreEmpty);

    // U2: targeted-access, SMALL
    [Benchmark] public Eval.EvaluationResult U2_Evaluator() => _evaluator.EvaluateFlag("targeted-access", _evSmall);
    [Benchmark] public Eval.EvaluationResult U2_EvaluatorCache() => _evaluatorCache.EvaluateFlag("targeted-access", _evSmall);
    [Benchmark] public ResolutionDetails<bool> U2_FlagdCore() => _core.ResolveBoolean("targeted-access", false, _coreSmall);

    // U3: targeted-access, LARGE
    [Benchmark] public Eval.EvaluationResult U3_Evaluator() => _evaluator.EvaluateFlag("targeted-access", _evLarge);
    [Benchmark] public Eval.EvaluationResult U3_EvaluatorCache() => _evaluatorCache.EvaluateFlag("targeted-access", _evLarge);
    [Benchmark] public ResolutionDetails<bool> U3_FlagdCore() => _core.ResolveBoolean("targeted-access", false, _coreLarge);

    // U4: ab-test (fractional), SMALL
    [Benchmark] public Eval.EvaluationResult U4_Evaluator() => _evaluator.EvaluateFlag("ab-test", _evSmall);
    [Benchmark] public Eval.EvaluationResult U4_EvaluatorCache() => _evaluatorCache.EvaluateFlag("ab-test", _evSmall);
    [Benchmark] public ResolutionDetails<string> U4_FlagdCore() => _core.ResolveString("ab-test", "fallback", _coreSmall);

    // U5: semver-gate, SMALL + appVersion=2.4.1
    [Benchmark] public Eval.EvaluationResult U5_Evaluator() => _evaluator.EvaluateFlag("semver-gate", _evSemver);
    [Benchmark] public Eval.EvaluationResult U5_EvaluatorCache() => _evaluatorCache.EvaluateFlag("semver-gate", _evSemver);
    [Benchmark] public ResolutionDetails<bool> U5_FlagdCore() => _core.ResolveBoolean("semver-gate", false, _coreSemver);

    // U6: targeted-access, SMALL, 4 concurrent threads
    [Benchmark(OperationsPerInvoke = 4 * OpsPerThread)]
    public void U6_Evaluator() => RunConcurrent(4, () => _evaluator.EvaluateFlag("targeted-access", _evSmall));

    [Benchmark(OperationsPerInvoke = 4 * OpsPerThread)]
    public void U6_EvaluatorCache() => RunConcurrent(4, () => _evaluatorCache.EvaluateFlag("targeted-access", _evSmall));

    [Benchmark(OperationsPerInvoke = 4 * OpsPerThread)]
    public void U6_FlagdCore() => RunConcurrent(4, () => _core.ResolveBoolean("targeted-access", false, _coreSmall));

    // U7: targeted-access, LARGE, 16 concurrent threads
    [Benchmark(OperationsPerInvoke = 16 * OpsPerThread)]
    public void U7_Evaluator() => RunConcurrent(16, () => _evaluator.EvaluateFlag("targeted-access", _evLarge));

    [Benchmark(OperationsPerInvoke = 16 * OpsPerThread)]
    public void U7_EvaluatorCache() => RunConcurrent(16, () => _evaluatorCache.EvaluateFlag("targeted-access", _evLarge));

    [Benchmark(OperationsPerInvoke = 16 * OpsPerThread)]
    public void U7_FlagdCore() => RunConcurrent(16, () => _core.ResolveBoolean("targeted-access", false, _coreLarge));

    private static void RunConcurrent<T>(int threads, Func<T> op)
    {
        var tasks = new Task[threads];
        for (int t = 0; t < threads; t++)
        {
            tasks[t] = Task.Run(() =>
            {
                for (int i = 0; i < OpsPerThread; i++) op();
            });
        }
        Task.WaitAll(tasks);
    }
}

/// <summary>
/// L1: replace the whole flag state with 1,000 generated flags on an already-initialized instance
/// (evaluator.UpdateState / FlagdCore.SetConfigurations — the call a provider makes on every sync).
/// Neither implementation short-circuits on an unchanged config, so re-applying the same JSON
/// measures a full load each time. Mean is reported in ms by run-dotnet.sh.
/// </summary>
[MemoryDiagnoser]
public class ComparisonLoadBenchmarks
{
    public const int FlagCount = 1000;

    private Eval.FlagEvaluator _evaluator = null!;
    private Eval.FlagEvaluator _evaluatorCache = null!;
    private FlagdCore _core = null!;
    private string _config = null!;

    [GlobalSetup]
    public void Setup()
    {
        _config = GenerateFlags(FlagCount);
        _evaluator = NewEvaluator();
        _evaluatorCache = NewEvaluator(compileCache: true);
        _core = NewCore();
    }

    [GlobalCleanup]
    public void Cleanup()
    {
        _evaluator.Dispose();
        _evaluatorCache.Dispose();
    }

    [Benchmark]
    public Eval.UpdateStateResult L1_Evaluator()
    {
        var r = _evaluator.UpdateState(_config);
        if (!r.Success) throw new InvalidOperationException(r.Error);
        return r;
    }

    [Benchmark]
    public Eval.UpdateStateResult L1_EvaluatorCache()
    {
        var r = _evaluatorCache.UpdateState(_config);
        if (!r.Success) throw new InvalidOperationException(r.Error);
        return r;
    }

    [Benchmark]
    public IReadOnlyList<string> L1_FlagdCore() => _core.SetConfigurations(_config);
}

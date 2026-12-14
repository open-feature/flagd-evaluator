using System.Text;
using BenchmarkDotNet.Attributes;
using static FlagdEvaluator.Benchmarks.UnifiedFixture;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// A rule that reads 4,096 context keys, evaluated with a 2-key context (#343): filtering the
/// context should cost the context, not the rule. <c>First</c> matches the first branch of the
/// <c>if</c> chain, <c>Last</c> the last one. Mirrors BenchmarkE14_WideRule_SmallContext in go/.
/// Run: <c>dotnet run -c Release -- --filter '*WideRuleBenchmarks*'</c>.
/// </summary>
[MemoryDiagnoser]
public class WideRuleBenchmarks
{
    private const int Keys = 4096;

    private Eval.FlagEvaluator _ev = null!;
    private Dictionary<string, object?> _first = null!;
    private Dictionary<string, object?> _last = null!;

    /// <summary>One flag whose branch i matches when k&lt;i&gt; is "v" (as in #336).</summary>
    internal static string WideConfig(int n)
    {
        var sb = new StringBuilder(n * 40);
        sb.Append("{\"flags\":{\"wide\":{\"state\":\"ENABLED\",\"variants\":{\"on\":true,\"off\":false},")
          .Append("\"defaultVariant\":\"off\",\"targeting\":{\"if\":[");
        for (int i = 0; i < n; i++)
            sb.Append("{\"==\":[{\"var\":\"k").Append(i).Append("\"},\"v\"]},\"on\",");
        return sb.Append("\"off\"]}}}}").ToString();
    }

    [GlobalSetup]
    public void Setup()
    {
        _ev = NewEvaluator(WideConfig(Keys));
        _first = new() { ["targetingKey"] = "user-1", ["k0"] = "v" };
        _last = new() { ["targetingKey"] = "user-1", [$"k{Keys - 1}"] = "v" };
        foreach (var ctx in new[] { _first, _last })
            if (_ev.EvaluateFlag("wide", ctx).Variant != "on")
                throw new InvalidOperationException("unexpected result");
    }

    [GlobalCleanup]
    public void Cleanup() => _ev.Dispose();

    [Benchmark]
    public EvaluationResult First() => _ev.EvaluateFlag("wide", _first);

    [Benchmark]
    public EvaluationResult Last() => _ev.EvaluateFlag("wide", _last);
}

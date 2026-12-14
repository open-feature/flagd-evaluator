using BenchmarkDotNet.Running;

namespace FlagdEvaluator.Benchmarks;

public class Program
{
    /// <summary>
    /// Default: BenchmarkDotNet switcher (all args forwarded).
    /// Extra modes for the unified suite (see benchmarks/run-dotnet.sh):
    ///   --verify            evaluate U1–U5 with both impls, print values, exit 1 on mismatch
    ///   --m1 &lt;impl&gt;        M1 retained-memory measurement (impl = evaluator | evaluator-cache |
    ///                       evaluator-cache-worst | flagd-core); JSON on stdout
    ///   --miss              compile-cache miss vs hit latency; JSON on stdout
    ///   --sync-cost [case]  what a compile-cache sync costs, or a stateful one with
    ///                       FLAGD_SYNC_MODE=stateful (see SyncCost); markdown table
    ///   --versions          print impl/runtime versions as JSON
    /// </summary>
    public static int Main(string[] args)
    {
        if (args.Length > 0)
        {
            switch (args[0])
            {
                case "--verify":
                    return UnifiedFixture.RunVerify();
                case "--m1":
                    return UnifiedFixture.RunM1(args.Length > 1 ? args[1] : throw new ArgumentException("--m1 <impl>"));
                case "--miss":
                    return UnifiedFixture.RunMiss();
                case "--sync-cost":
                    return SyncCost.Run(args.Length > 1 ? args[1] : null);
                case "--versions":
                    Console.WriteLine(System.Text.Json.JsonSerializer.Serialize(new
                    {
                        evaluator = UnifiedFixture.EvaluatorVersion,
                        flagd_core = UnifiedFixture.FlagdCoreVersion,
                        runtime = UnifiedFixture.RuntimeVersion,
                    }));
                    return 0;
            }
        }

        BenchmarkSwitcher
            .FromTypes([
                typeof(ComparisonBenchmarks),
                typeof(ComparisonLoadBenchmarks),
                typeof(BoundaryBreakdownBenchmarks),
                typeof(BatchBenchmarks),
                typeof(WideRuleBenchmarks),
                typeof(ContextWalkBenchmarks),
            ])
            .Run(args);
        return 0;
    }
}

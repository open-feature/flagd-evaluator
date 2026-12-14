using System.Diagnostics;
using System.Text;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// What a sync costs in compile-cache mode (#274, #329), or in stateful mode with
/// <c>FLAGD_SYNC_MODE=stateful</c> (#330, #331), as go/sync_cost_test.go measures it:
/// UpdateState, then evaluating every flag once on every pool instance (what the instances
/// compile again after the sync; in stateful mode one EvaluateAll), for n flags with 1, 10%, 90%
/// or 100% of them changed. The changed flags of the 1 and 10% cases are targeting flags
/// (compiled on the instances), so the instances forget and compile them again.
/// <para>
/// <c>--sync-cost [case]</c>: every case, or one ("1000/1", "20000/10pct", ...), so a driver runs
/// each in a process of its own for its peak RSS. Columns: update and recompile are medians over
/// the syncs (alternating between two versions of the configuration), in ms; heap is the managed
/// heap and rss the resident memory after the syncs (MiB), sync_peak the process peak RSS during
/// the syncs (MiB; VmHWM, reset after the first load), recycle the recycle reference (pages), inst
/// the largest free instance's memory (MiB, compile-cache mode), image the current generation's
/// snapshot (pages), incr the updates that loaded incrementally (stateful mode).
/// </para>
/// </summary>
internal static class SyncCost
{
    /// <summary>
    /// n flags of the #309 footprint kinds (i % 5: 0 static, 1 to 3 targeting, 4 disabled) with no
    /// two rules alike, as go/sync_cost_test.go; the flags i with <paramref name="changed"/>(i)
    /// take <paramref name="version"/> in their variant or rule, so a sync between version 0 and 1
    /// changes exactly those.
    /// </summary>
    internal static string Config(int n, Func<int, bool> changed, int version)
    {
        var b = new StringBuilder();
        b.Append("{\"flags\":{");
        for (int i = 0; i < n; i++)
        {
            if (i > 0)
                b.Append(',');
            int v = changed(i) ? version : 0;
            switch (i % 5)
            {
                case 0:
                    b.Append($"\"flag-{i}\":{{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{{\"on\":{v + 1},\"off\":0}}}}");
                    break;
                case 1:
                    b.Append($"\"flag-{i}\":{{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{{\"on\":true,\"off\":false}},\"targeting\":{{\"if\":[{{\"and\":[{{\"==\":[{{\"var\":\"tier\"}},\"premium-{i}-{v}\"]}},{{\"in\":[{{\"var\":\"email\"}},[\"a{i}@x.io\",\"b@x.io\"]]}}]}},\"on\",\"off\"]}},\"metadata\":{{\"team\":\"t{i % 7}\"}}}}");
                    break;
                case 2:
                    b.Append($"\"flag-{i}\":{{\"state\":\"ENABLED\",\"defaultVariant\":\"red\",\"variants\":{{\"red\":\"#f00\",\"green\":\"#0f0\",\"blue\":\"#00f\"}},\"targeting\":{{\"fractional\":[{{\"cat\":[{{\"var\":\"$flagd.flagKey\"}},{{\"var\":\"targetingKey\"}}]}},[\"red\",50],[\"green\",{30 + v}],[\"blue\",{20 + i}]]}}}}");
                    break;
                case 3:
                    b.Append($"\"flag-{i}\":{{\"state\":\"ENABLED\",\"defaultVariant\":\"v1\",\"variants\":{{\"v1\":{{\"limit\":10,\"name\":\"basic\"}},\"v2\":{{\"limit\":100,\"name\":\"pro\"}}}},\"targeting\":{{\"if\":[{{\"sem_ver\":[{{\"var\":\"version\"}},\">=\",\"2.{i}.{v}\"]}},\"v2\",{{\"starts_with\":[{{\"var\":\"email\"}},\"admin{i}\"]}},\"v2\",\"v1\"]}}}}");
                    break;
                default:
                    b.Append($"\"flag-{i}\":{{\"state\":\"DISABLED\",\"defaultVariant\":\"off\",\"variants\":{{\"on\":{v + 1},\"off\":0}}}}");
                    break;
            }
        }
        b.Append("},\"metadata\":{\"flagSetId\":\"sync-cost\"}}");
        return b.ToString();
    }

    public static int Run(string? only)
    {
        const int pool = 4;
        bool stateful = Environment.GetEnvironmentVariable("FLAGD_SYNC_MODE") == "stateful";
        // 1: flag 1 (an "if" rule). 10%: i % 30 in {1, 12, 23}, one flag of each targeting kind
        // (i % 5 = 1, 2, 3) per 30. 1%: one flag per 100, at offset 1 + j % 3 of block j (a
        // targeting flag, as go/sync_cost_test.go). 90%: all but every tenth flag. 100%: every flag.
        (string Name, Func<int, bool> Changed)[] changes =
        [
            ("1", i => i == 1),
            ("1pct", i => i % 100 == 1 + i / 100 % 3),
            ("10pct", i => i % 30 is 1 or 12 or 23),
            ("90pct", i => i % 10 != 0),
            ("100pct", _ => true),
        ];
        Console.WriteLine("| flags | changed | update_ms | recompile_ms | heap_MiB | rss_MiB | sync_peak_MiB | recycle | inst_MiB | image | incr |");
        Console.WriteLine("|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|");
        foreach (int n in new[] { 1000, 20000 })
        {
            foreach (var c in changes)
            {
                var name = $"{n}/{c.Name}";
                if (only != null && only != name)
                    continue;
                string[] configs = [Config(n, c.Changed, 0), Config(n, c.Changed, 1)];
                var keys = Enumerable.Range(0, n).Select(i => $"flag-{i}").ToArray();
                var ctx = new Dictionary<string, object?>
                {
                    ["targetingKey"] = "u-1",
                    ["tier"] = "premium",
                    ["email"] = "a1@x.io",
                    ["version"] = "2.1.0",
                };

                using var e = new Eval.FlagEvaluator(new Eval.FlagEvaluatorOptions { PoolMin = pool, PoolMax = pool, UseCompileCache = !stateful });
                Check(e.UpdateState(configs[0]));
                void Evaluate()
                {
                    if (stateful)
                        e.EvaluateAll(ctx);
                    else
                        e.EvaluateOnEveryInstance(keys, ctx);
                }
                Evaluate();
                GC.Collect();
                try
                {
                    File.WriteAllText("/proc/self/clear_refs", "5"); // resets VmHWM
                }
                catch (Exception ex) when (ex is IOException or UnauthorizedAccessException)
                {
                    Console.Error.WriteLine($"VmHWM not reset: {ex.Message}");
                }
                int syncs = n > 1000 ? 7 : 21;
                var update = new List<double>();
                var recompile = new List<double>();
                int want = Enumerable.Range(0, n).Count(c.Changed);
                for (int i = 1; i <= syncs; i++)
                {
                    var sw = Stopwatch.StartNew();
                    var r = e.UpdateState(configs[i % 2]);
                    update.Add(sw.Elapsed.TotalMilliseconds);
                    Check(r);
                    if (r.ChangedFlags!.Count != want)
                        throw new InvalidOperationException($"{name}: {r.ChangedFlags.Count} changed flags, want {want}");
                    sw.Restart();
                    Evaluate();
                    recompile.Add(sw.Elapsed.TotalMilliseconds);
                }
                long heap = GC.GetTotalMemory(forceFullCollection: true);
                using var p = Process.GetCurrentProcess();
                p.Refresh();
                string inst = stateful ? "-" : Mib(e.MaxFreeInstancePages() * 65536);
                Console.WriteLine($"| {n} | {c.Name} | {Median(update):F1} | {Median(recompile):F1} | {Mib(heap)} | {Mib(p.WorkingSet64)} | {Mib(PeakRss(p))} | {e.Pool.RecycleAbovePages} | {inst} | {e.Pool.Current.Pages} | {e.IncrementalStats.Loads} |");
            }
        }
        return 0;
    }

    private static void Check(Eval.UpdateStateResult r)
    {
        if (!r.Success)
            throw new InvalidOperationException(r.Error);
    }

    /// <summary>The process peak RSS (VmHWM, which clear_refs resets), else the peak working set.</summary>
    private static long PeakRss(Process p)
    {
        try
        {
            foreach (var line in File.ReadLines("/proc/self/status"))
            {
                if (line.StartsWith("VmHWM:", StringComparison.Ordinal))
                    return 1024 * long.Parse(line.Split(' ', StringSplitOptions.RemoveEmptyEntries)[1]);
            }
        }
        catch (IOException)
        {
        }
        return p.PeakWorkingSet64;
    }

    private static double Median(List<double> d)
    {
        var s = d.OrderBy(x => x).ToList();
        return s[s.Count / 2];
    }

    private static string Mib(long bytes) => (bytes / (1024.0 * 1024.0)).ToString("F1");
}

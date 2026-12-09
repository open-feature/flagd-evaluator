using System.Collections.Concurrent;
using System.Text.Json;
using BenchmarkDotNet.Attributes;
using Wasmtime;
using static FlagdEvaluator.Benchmarks.UnifiedFixture;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// Per-step cost of one targeted evaluation (U2: targeted-access, SMALL context) at the host↔WASM
/// boundary, following the model in issue #135: context serialization, copy in, the WASM call
/// (evaluate_by_index_bin), rebuilding the result from the binary code, and the pool handoff. Each step is measured on its
/// own so the end-to-end number can be broken down; the steps do not add up exactly (JIT, caches).
/// </summary>
[MemoryDiagnoser]
public class BoundaryBreakdownBenchmarks
{
    private Eval.FlagEvaluator _evaluator = null!;
    private Dictionary<string, object?> _small = null!;
    private Dictionary<string, object?> _large = null!;

    // A raw Wasmtime instance of the same module with the same state, to time the exports alone.
    private Eval.WasmRuntime _runtime = null!;
    private Store _store = null!;
    private Memory _memory = null!;
    private Func<int, int, int, long, int> _evaluateByIndexBin = null!;
    private Action<int, int> _dealloc = null!;
    private Func<int> _cacheLen = null!;
    private int _ctxPtr;
    private byte[] _ctxBytes = null!;
    private int _flagIndex;
    private int _code;
    private Eval.FlagTableEntry _entry = null!;
    private readonly Func<string> _noMessage = () => "";
    private BlockingCollection<object> _pool = null!;
    private Eval.InstancePool _instancePool = null!;

    [GlobalSetup]
    public void Setup()
    {
        _evaluator = NewEvaluator(FlagsJson);
        _small = EvaluatorContext(Ctx.Small);
        _large = EvaluatorContext(Ctx.Large);

        _runtime = new Eval.WasmRuntime();
        var (store, instance) = _runtime.CreateInstance();
        _store = store;
        _memory = instance.GetMemory("memory")!;
        var alloc = instance.GetFunction<int, int>("alloc")!;
        _dealloc = instance.GetAction<int, int>("dealloc")!;
        _evaluateByIndexBin = instance.GetFunction<int, int, int, long, int>("evaluate_by_index_bin")!;
        var variantTable = instance.GetFunction<long>("variant_table")!;
        _cacheLen = instance.GetFunction<int>("cache_len")!;
        var updateState = instance.GetFunction<int, int, long>("update_state")!;

        var config = System.Text.Encoding.UTF8.GetBytes(FlagsJson);
        int cfgPtr = alloc(config.Length);
        config.CopyTo(_memory.GetSpan(cfgPtr, config.Length));
        long packed = updateState(cfgPtr, config.Length);
        var update = JsonSerializer.Deserialize<Eval.UpdateStateResult>(Read(packed))!;
        _flagIndex = (int)update.FlagIndices!["targeted-access"];
        var required = new Eval.ContextFilter(update.RequiredContextKeys!["targeted-access"]);

        _ctxPtr = alloc(1024 * 1024);
        _ctxBytes = SerializeFilteredToArray(_small, required);
        _ctxBytes.CopyTo(_memory.GetSpan(_ctxPtr, _ctxBytes.Length));
        _code = _evaluateByIndexBin(_flagIndex, _ctxPtr, _ctxBytes.Length, Timestamp);
        long table = variantTable();
        int tablePtr = (int)((ulong)table >> 32);
        int tableLen = (int)((ulong)table & 0xFFFFFFFFL);
        _entry = Eval.BinaryResult.ParseVariantTable(_memory.GetSpan(tablePtr, tableLen))[_flagIndex];
        _dealloc(tablePtr, tableLen);
        _required = required;

        var first = Eval.WasmInstance.Create(_runtime, false, false);
        _instancePool = new Eval.InstancePool(first.CaptureSnapshot(0, null),
            s => Eval.WasmInstance.Spawn(_runtime, s, false), 1, 1, TimeSpan.FromSeconds(60), first);

        _pool = new BlockingCollection<object>(4);
        for (int i = 0; i < 4; i++) _pool.Add(new object());
    }

    private Eval.ContextFilter _required = null!;

    private const long Timestamp = 1_765_000_000;

    private static byte[] SerializeFilteredToArray(Dictionary<string, object?> ctx, Eval.ContextFilter required) =>
        Eval.ContextSerializer.SerializeFiltered(ctx, required).ToArray();

    private string Read(long packed)
    {
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        var s = _memory.ReadString(ptr, len);
        _dealloc(ptr, len);
        return s;
    }

    [GlobalCleanup]
    public void Cleanup()
    {
        _evaluator.Dispose();
        _instancePool.Dispose();
        _store.Dispose();
        _runtime.Dispose();
    }

    /// <summary>End to end, as U2.</summary>
    [Benchmark(Baseline = true)]
    public Eval.EvaluationResult EndToEnd_U2() => _evaluator.EvaluateFlag("targeted-access", _small);

    /// <summary>End to end, as U3 (100 extra context keys, filtered out).</summary>
    [Benchmark]
    public Eval.EvaluationResult EndToEnd_U3() => _evaluator.EvaluateFlag("targeted-access", _large);

    /// <summary>Step 1: filter + serialize the SMALL context into the per-thread buffer.</summary>
    [Benchmark]
    public int Step1_SerializeFiltered() => Eval.ContextSerializer.SerializeFiltered(_small, _required).Length;

    /// <summary>Part of step 3: the $flagd.timestamp clock read (an export argument).</summary>
    [Benchmark]
    public long Step1_Timestamp() => DateTimeOffset.UtcNow.ToUnixTimeSeconds();

    /// <summary>Part of step 1: the dictionary lookups (role, tier, targetingKey).</summary>
    [Benchmark]
    public int Step1_Lookups()
    {
        int n = 0;
        foreach (var k in _required.Keys) if (_small.TryGetValue(k, out _)) n++;
        if (_small.TryGetValue("targetingKey", out _)) n++;
        return n;
    }

    /// <summary>Step 1 for the LARGE context.</summary>
    [Benchmark]
    public int Step1_SerializeFiltered_Large() => Eval.ContextSerializer.SerializeFiltered(_large, _required).Length;

    /// <summary>Step 2: copy the serialized context into WASM memory.</summary>
    [Benchmark]
    public int Step2_CopyIn()
    {
        _ctxBytes.CopyTo(_memory.GetSpan(_ctxPtr, _ctxBytes.Length));
        return _ctxBytes.Length;
    }

    /// <summary>One boundary crossing: a trivial export (cache_len).</summary>
    [Benchmark]
    public int Crossing_Trivial() => _cacheLen();

    /// <summary>Step 3: evaluate_by_index_bin (1 crossing, no result memory).</summary>
    [Benchmark]
    public int Step3_WasmCall() => _evaluateByIndexBin(_flagIndex, _ctxPtr, _ctxBytes.Length, Timestamp);

    /// <summary>Step 3+4 as the wrapper does it: evaluate_by_index_bin, then the result rebuilt from the code.</summary>
    [Benchmark]
    public Eval.EvaluationResult Step4_WasmCall_Decode() =>
        Eval.BinaryResult.Decode(_evaluateByIndexBin(_flagIndex, _ctxPtr, _ctxBytes.Length, Timestamp), _entry, _noMessage);

    /// <summary>Step 4: the result rebuilt from the code and the flag's variant table entry.</summary>
    [Benchmark]
    public Eval.EvaluationResult Step4_Decode() => Eval.BinaryResult.Decode(_code, _entry, _noMessage);

    /// <summary>Step 6 before: BlockingCollection Take + Add, uncontended.</summary>
    [Benchmark]
    public object Step6_PoolTakeAdd()
    {
        var o = _pool.Take();
        _pool.Add(o);
        return o;
    }

    /// <summary>Step 6 after: InstancePool Take + Return, uncontended.</summary>
    [Benchmark]
    public object Step6_InstancePoolTakeReturn()
    {
        var o = _instancePool.Take();
        _instancePool.Return(o);
        return o;
    }
}

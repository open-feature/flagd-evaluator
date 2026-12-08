using System.Collections.Concurrent;
using System.Text.Json;
using BenchmarkDotNet.Attributes;
using Wasmtime;
using static FlagdEvaluator.Benchmarks.UnifiedFixture;
using Eval = FlagdEvaluator;

namespace FlagdEvaluator.Benchmarks;

/// <summary>
/// Per-step cost of one targeted evaluation (U2: targeted-access, SMALL context) at the host↔WASM
/// boundary, following the model in issue #135: context serialization, copy in, the WASM call, the
/// copy out and <c>dealloc</c>, result parsing, and the pool handoff. Each step is measured on its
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
    private Func<int, int, int, long> _evaluateByIndex = null!;
    private Action<int, int> _dealloc = null!;
    private Func<int> _cacheLen = null!;
    private int _ctxPtr;
    private byte[] _ctxBytes = null!;
    private int _flagIndex;
    private string _resultJson = null!;
    private byte[] _resultBytes = null!;
    private BlockingCollection<object> _pool = null!;
    private Eval.InstancePool _instancePool = null!;
    private Eval.WasmInstance _poolInstance = null!;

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
        _evaluateByIndex = instance.GetFunction<int, int, int, long>("evaluate_by_index")!;
        _cacheLen = instance.GetFunction<int>("cache_len")!;
        var updateState = instance.GetFunction<int, int, long>("update_state")!;

        var config = System.Text.Encoding.UTF8.GetBytes(FlagsJson);
        int cfgPtr = alloc(config.Length);
        config.CopyTo(_memory.GetSpan(cfgPtr, config.Length));
        long packed = updateState(cfgPtr, config.Length);
        var update = JsonSerializer.Deserialize<Eval.UpdateStateResult>(Read(packed))!;
        _flagIndex = (int)update.FlagIndices!["targeted-access"];
        var required = new Eval.ContextFilter("targeted-access", update.RequiredContextKeys!["targeted-access"]);

        _ctxPtr = alloc(1024 * 1024);
        _ctxBytes = SerializeFilteredToArray(_small, required);
        _ctxBytes.CopyTo(_memory.GetSpan(_ctxPtr, _ctxBytes.Length));
        _resultJson = Read(_evaluateByIndex(_flagIndex, _ctxPtr, _ctxBytes.Length));
        _resultBytes = System.Text.Encoding.UTF8.GetBytes(_resultJson);
        _required = required;

        _instancePool = new Eval.InstancePool();
        _poolInstance = new Eval.WasmInstance(_runtime, false);
        _instancePool.Return(_poolInstance);

        _pool = new BlockingCollection<object>(4);
        for (int i = 0; i < 4; i++) _pool.Add(new object());
    }

    private Eval.ContextFilter _required = null!;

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
        _poolInstance.Dispose();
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

    /// <summary>Part of step 1: the $flagd.timestamp clock read.</summary>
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

    /// <summary>Step 3+4a: evaluate_by_index plus dealloc of the result (2 crossings), no read.</summary>
    [Benchmark]
    public long Step3_WasmCall_Dealloc()
    {
        long packed = _evaluateByIndex(_flagIndex, _ctxPtr, _ctxBytes.Length);
        _dealloc((int)((ulong)packed >> 32), (int)((ulong)packed & 0xFFFFFFFFL));
        return packed;
    }

    /// <summary>Step 3+4: evaluate_by_index, ReadString (managed copy) and dealloc.</summary>
    [Benchmark]
    public string Step4_WasmCall_ReadString_Dealloc() => Read(_evaluateByIndex(_flagIndex, _ctxPtr, _ctxBytes.Length));

    /// <summary>Step 4 as the wrapper does it: evaluate_by_index, parse straight from WASM memory, dealloc.</summary>
    [Benchmark]
    public Eval.EvaluationResult Step4_WasmCall_ParseFromWasm_Dealloc()
    {
        long packed = _evaluateByIndex(_flagIndex, _ctxPtr, _ctxBytes.Length);
        int ptr = (int)((ulong)packed >> 32);
        int len = (int)((ulong)packed & 0xFFFFFFFFL);
        var r = Eval.EvaluationResultReader.Read(_memory.GetSpan(ptr, len));
        _dealloc(ptr, len);
        return r;
    }

    /// <summary>Step 5 before: parse the result JSON from a string (JsonSerializer).</summary>
    [Benchmark]
    public Eval.EvaluationResult Step5_ParseFromString() => JsonSerializer.Deserialize<Eval.EvaluationResult>(_resultJson)!;

    /// <summary>Step 5 alternative: JsonSerializer from UTF-8 bytes (a span over WASM memory).</summary>
    [Benchmark]
    public Eval.EvaluationResult Step5_ParseFromUtf8_JsonSerializer() => JsonSerializer.Deserialize<Eval.EvaluationResult>(_resultBytes.AsSpan())!;

    /// <summary>Step 5 after: EvaluationResultReader from UTF-8 bytes.</summary>
    [Benchmark]
    public Eval.EvaluationResult Step5_ParseFromUtf8_Reader() => Eval.EvaluationResultReader.Read(_resultBytes);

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

using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The host↔WASM boundary (issue #135): oversized inputs fail with a clear error before anything is
/// written to WASM memory, unknown flags are answered on the host, and the instance pool stays
/// correct under contention. Each test runs in both modes (stateful and compile cache).
/// </summary>
public class BoundaryTests
{
    private const string Config = """
    {
      "metadata": {"flagSetId": "set-1"},
      "flags": {
        "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
        "targeted": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
          "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "granted", null]}},
        "echo": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
          "metadata": {"owner": "team-a", "weight": 3, "beta": true},
          "targeting": {"if": [{"==": [{"var": "name"}, "b"]}, "b", "a"]}}
      }
    }
    """;

    private const int MaxContextSize = 1024 * 1024;

    private static FlagEvaluator New(bool cache, int poolSize = 2)
    {
        var ev = new FlagEvaluator(new FlagEvaluatorOptions { PoolMin = poolSize, PoolMax = poolSize, UseCompileCache = cache });
        ev.UpdateState(Config).Success.Should().BeTrue();
        return ev;
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void OversizedContext_ReturnsAnErrorResult_AndEvaluatorStaysUsable(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        var huge = new Dictionary<string, object?> { ["role"] = new string('x', MaxContextSize + 1) };

        var result = ev.EvaluateFlag("targeted", huge);
        result.IsError.Should().BeTrue();
        result.Reason.Should().Be("ERROR");
        result.ErrorCode.Should().Be("INVALID_CONTEXT");
        result.ErrorMessage.Should().Match("Context size * exceeds the maximum of 1048576 bytes");

        // The typed methods promise defaultValue on error, an oversized context included.
        ev.EvaluateBoolean("targeted", huge, true).Value.Should().BeTrue();
        ev.EvaluateBoolean("targeted", huge, false).Value.Should().BeFalse();
        ev.EvaluateString("targeted", huge, "dflt").Value.Should().Be("dflt");
        ev.EvaluateInteger("targeted", huge, 7).Value.Should().Be(7);
        ev.EvaluateDouble("targeted", huge, 1.5).Value.Should().Be(1.5);
        ev.EvaluateBoolean("targeted", huge, true).ErrorCode.Should().Be("INVALID_CONTEXT");

        // The instance went back to the pool (pool size 1) and its buffers are intact.
        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
        ev.EvaluateFlag("targeted", new() { ["role"] = "user" }).Variant.Should().Be("denied");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ADecodeFailure_ReturnsAnErrorResult_AndThePoolStaysIntact(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        // Stands in for a malformed binary code or a variant-index miss: the hook runs in the
        // evaluation's try block, where Decode and the variant-table check throw.
        ev.BeforeEvaluate = _ => throw new EvaluatorException("Invalid binary evaluation result 80000001");

        var result = ev.EvaluateFlag("targeted", new() { ["role"] = "admin" });
        result.IsError.Should().BeTrue();
        result.ErrorCode.Should().Be("GENERAL");
        result.ErrorMessage.Should().Be("Evaluation failed: Invalid binary evaluation result 80000001");
        ev.EvaluateBoolean("targeted", new() { ["role"] = "admin" }, false).Value.Should().BeFalse();

        // Not a trap: the only instance is back in the pool, not retired.
        ev.BeforeEvaluate = null;
        ev.PoolCount.Should().Be(1);
        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void AnOversizedConfig_FailsTheUpdate_AndThePreviousFlagsKeepServing(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        var huge = "{\"flags\":{},\"pad\":\"" + new string('x', WasmInstance.MaxConfigSize) + "\"}";

        var update = ev.UpdateState(huge);
        update.Success.Should().BeFalse();
        update.Error.Should().Contain("exceeds max");

        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
        ev.EvaluateBoolean("simple", null, false).Value.Should().BeTrue();
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void CallerMisuseStillThrows(bool cache)
    {
        var ev = New(cache, poolSize: 1);
        var nullKey = () => ev.EvaluateFlag(null!, null);
        nullKey.Should().Throw<ArgumentNullException>();

        ev.Dispose();
        var disposed = () => ev.EvaluateFlag("targeted", new() { ["role"] = "admin" });
        disposed.Should().Throw<ObjectDisposedException>();
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ContextJustBelowTheLimit_Evaluates(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        // {"role":"<v>"} — leave room for the rest.
        var ctx = new Dictionary<string, object?> { ["role"] = new string('x', MaxContextSize - 200) };
        ev.EvaluateFlag("targeted", ctx).Variant.Should().Be("denied");
    }

    // Contexts larger than an instance's initial context buffer (16 KiB) grow it, up to the 1 MiB
    // limit; small contexts after a large one still evaluate correctly (#277).
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ContextBufferGrows_AndSmallContextsStillEvaluate(bool cache)
    {
        using var ev = new FlagEvaluator(new FlagEvaluatorOptions { PoolMin = 1, PoolMax = 1, UseCompileCache = cache });
        ev.UpdateState("""
        {"flags": {"eq": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": "ON", "off": "OFF"},
          "targeting": {"if": [{"==": [{"var": "attr"}, {"var": "want"}]}, "on", "off"]}}}}
        """).Success.Should().BeTrue();

        // The serialized context is the value twice plus a few bytes of JSON.
        foreach (var size in new[] { 100, 16 << 10, 40 << 10, 300 << 10, MaxContextSize - 64 })
        {
            var big = new string('y', size / 2);
            var r = ev.EvaluateFlag("eq", new() { ["attr"] = big, ["want"] = big });
            r.IsError.Should().BeFalse($"a context of {size} bytes evaluates: {r.ErrorMessage}");
            r.Variant.Should().Be("on", $"a context of {size} bytes");

            ev.EvaluateFlag("eq", new() { ["attr"] = "a", ["want"] = "b" }).Variant
                .Should().Be("off", $"a small context after {size} bytes");
        }
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void LongUnknownFlagKeys_AreNotFound(bool cache)
    {
        // Unknown keys are answered on the host: no key is sent to WASM, so there is no key limit.
        using var ev = New(cache, poolSize: 1);
        foreach (var key in new[] { new string('k', 256), new string('€', 86), new string('k', 10_000) })
        {
            var r = ev.EvaluateFlag(key);
            r.Reason.Should().Be("ERROR");
            r.ErrorCode.Should().Be("FLAG_NOT_FOUND");
            r.ErrorMessage.Should().Be($"Flag '{key}' not found in configuration");
            r.FlagMetadata!["flagSetId"].GetString().Should().Be("set-1");
        }
        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void NonAsciiContextAndKeys_RoundTrip(bool cache)
    {
        using var ev = New(cache);
        ev.EvaluateFlag("echo", new() { ["name"] = "b", ["targetingKey"] = "ü-\"quoted\"-" + (char)0x2028 }).Value!.Value.GetString().Should().Be("B");
        ev.EvaluateFlag("echo", new() { ["name"] = "bé" }).Value!.Value.GetString().Should().Be("A");
        ev.EvaluateFlag("flag-ü").ErrorCode.Should().Be("FLAG_NOT_FOUND");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void Contention_ManyThreadsSmallPool_AllResultsCorrect(bool cache)
    {
        using var ev = New(cache, poolSize: 2);
        var admin = new Dictionary<string, object?> { ["role"] = "admin", ["targetingKey"] = "a" };
        var user = new Dictionary<string, object?> { ["role"] = "user", ["targetingKey"] = "u" };

        // Dedicated threads, not the thread pool: tests in other classes run in parallel and can
        // occupy every pool thread (CompileCacheTests.ConcurrentEvaluationsDuringUpdates keeps 8
        // busy), and on a 2-core CI runner the pool then adds threads for queued work about once a
        // second. Pool tasks made this test wait for threads, not for instances, past its timeout.
        Exception? failure = null;
        var threads = Enumerable.Range(0, 16).Select(t => new Thread(() =>
        {
            try
            {
                for (int i = 0; i < 500; i++)
                {
                    bool isAdmin = (i + t) % 2 == 0;
                    var r = ev.EvaluateFlag("targeted", isAdmin ? admin : user);
                    r.Variant.Should().Be(isAdmin ? "granted" : "denied");
                }
            }
            catch (Exception e)
            {
                Interlocked.CompareExchange(ref failure, e, null);
            }
        })
        { IsBackground = true }).ToArray();
        foreach (var th in threads) th.Start();
        var deadline = DateTime.UtcNow + TimeSpan.FromSeconds(60);
        foreach (var th in threads)
        {
            var left = deadline - DateTime.UtcNow;
            th.Join(left > TimeSpan.Zero ? left : TimeSpan.Zero).Should().BeTrue("the pool must not deadlock");
        }
        failure.Should().BeNull();
    }
}

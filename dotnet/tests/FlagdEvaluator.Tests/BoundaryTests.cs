using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The host↔WASM boundary (issue #135): oversized inputs fail with a clear error before anything is
/// written to WASM memory, the result parser matches JsonSerializer, and the instance pool stays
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

    private const int MaxFlagKeySize = 256;
    private const int MaxContextSize = 1024 * 1024;

    private static FlagEvaluator New(bool cache, int poolSize = 2)
    {
        var ev = new FlagEvaluator(new FlagEvaluatorOptions { PoolSize = poolSize, UseCompileCache = cache });
        ev.UpdateState(Config).Success.Should().BeTrue();
        return ev;
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void OversizedContext_ThrowsClearError_AndEvaluatorStaysUsable(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        var huge = new Dictionary<string, object?> { ["role"] = new string('x', MaxContextSize + 1) };

        var act = () => ev.EvaluateFlag("targeted", huge);
        act.Should().Throw<EvaluatorException>().WithMessage("Context size * exceeds the maximum of 1048576 bytes");

        // The instance went back to the pool (pool size 1) and its buffers are intact.
        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
        ev.EvaluateFlag("targeted", new() { ["role"] = "user" }).Variant.Should().Be("denied");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ContextJustBelowTheLimit_Evaluates(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        // {"role":"<v>","targetingKey":"","$flagd":{"flagKey":"targeted","timestamp":N}} — leave room for the rest.
        var ctx = new Dictionary<string, object?> { ["role"] = new string('x', MaxContextSize - 200) };
        ev.EvaluateFlag("targeted", ctx).Variant.Should().Be("denied");
    }

    [Fact]
    public void OversizedFlagKey_ThrowsClearError_AndEvaluatorStaysUsable()
    {
        // Stateful mode sends unknown keys to WASM through the fixed-size key buffer.
        using var ev = New(cache: false, poolSize: 1);

        var act = () => ev.EvaluateFlag(new string('k', MaxFlagKeySize + 1));
        act.Should().Throw<EvaluatorException>().WithMessage("Flag key size 257 bytes exceeds the maximum of 256 bytes");

        // Multi-byte characters count as UTF-8 bytes: 86 x '€' (3 bytes each) = 258 bytes.
        var multiByte = () => ev.EvaluateFlag(new string('€', 86));
        multiByte.Should().Throw<EvaluatorException>().WithMessage("Flag key size 258 bytes exceeds the maximum of 256 bytes");

        ev.EvaluateFlag("targeted", new() { ["role"] = "admin" }).Variant.Should().Be("granted");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void FlagKeyAtTheLimit_IsNotFound(bool cache)
    {
        using var ev = New(cache, poolSize: 1);
        foreach (var key in new[] { new string('k', MaxFlagKeySize), new string('€', 85) + "k" })
        {
            Encoding.UTF8.GetByteCount(key).Should().Be(MaxFlagKeySize);
            var r = ev.EvaluateFlag(key);
            r.ErrorCode.Should().Be("FLAG_NOT_FOUND");
        }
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
        }) { IsBackground = true }).ToArray();
        foreach (var th in threads) th.Start();
        var deadline = DateTime.UtcNow + TimeSpan.FromSeconds(60);
        foreach (var th in threads)
        {
            var left = deadline - DateTime.UtcNow;
            th.Join(left > TimeSpan.Zero ? left : TimeSpan.Zero).Should().BeTrue("the pool must not deadlock");
        }
        failure.Should().BeNull();
    }

    public static TheoryData<string> ResultJson() => new()
    {
        """{"value":true,"variant":"on","reason":"TARGETING_MATCH"}""",
        """{"value":false,"variant":"off","reason":"DEFAULT","flagMetadata":{"owner":"team-a","weight":3,"beta":true,"nested":{"a":[1,2]}}}""",
        """{"value":null,"reason":"ERROR","errorCode":"PARSE_ERROR","errorMessage":"bad \"input\" ü"}""",
        """{"value":"str","variant":"vé","reason":"STATIC","errorCode":null,"errorMessage":null,"flagMetadata":null}""",
        """{"value":{"obj":[1,{"x":null}],"n":1.5e3},"variant":"o","reason":"SPLIT","extra":{"ignored":[1,2]}}""",
        """{"value":12345678901234,"variant":"big","reason":"FALLBACK"}""",
        """{"reason":"FLAG_NOT_FOUND","errorCode":"FLAG_NOT_FOUND","errorMessage":"Flag 'x' not found","flagMetadata":{}}""",
        """ { "value" : [ ] , "reason" : "DISABLED" } """,
        """{"value":"x","variant":"TARGETING_MATCH","reason":"TARGETING_MATCH"}""",
    };

    [Theory]
    [MemberData(nameof(ResultJson))]
    public void ResultReader_MatchesJsonSerializer(string json)
    {
        var expected = JsonSerializer.Deserialize<EvaluationResult>(json)!;
        var actual = EvaluationResultReader.Read(Encoding.UTF8.GetBytes(json));
        JsonNode.Parse(JsonSerializer.Serialize(actual))!.ToJsonString()
            .Should().Be(JsonNode.Parse(JsonSerializer.Serialize(expected))!.ToJsonString());
        actual.IsError.Should().Be(expected.IsError);
    }

    [Theory]
    [InlineData("[]")]
    [InlineData("""{"reason":1}""")]
    [InlineData("""{"flagMetadata":[1]}""")]
    public void ResultReader_RejectsMalformedResults(string json)
    {
        var act = () => EvaluationResultReader.Read(Encoding.UTF8.GetBytes(json));
        act.Should().Throw<EvaluatorException>();
    }
}

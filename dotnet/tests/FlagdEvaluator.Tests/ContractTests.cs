using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>The wrapper contract's exception paths and lifecycle (ARCHITECTURE.md, "Wrapper API Contract").</summary>
public class ContractTests
{
    private const string Config = """
        {"flags": {
          "on": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
          "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
          "targeted": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                       "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", "off"]}}
        }}
        """;

    private static FlagEvaluator New(bool cache)
    {
        var ev = new FlagEvaluator(new FlagEvaluatorOptions { PoolMin = 1, PoolMax = 2, UseCompileCache = cache });
        ev.UpdateState(Config).Success.Should().BeTrue();
        return ev;
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void Dispose_IsIdempotent_AndEveryCallThrowsAfterwards(bool cache)
    {
        var ev = New(cache);
        ev.Dispose();
        ev.Dispose();

        // Host-answered (static, disabled, unknown) and targeting flags alike.
        foreach (var key in new[] { "on", "off", "targeted", "missing" })
        {
            ((Action)(() => ev.EvaluateFlag(key))).Should().Throw<ObjectDisposedException>(key);
            ((Action)(() => ev.EvaluateBoolean(key, null, false))).Should().Throw<ObjectDisposedException>(key);
        }
        ((Action)(() => ev.UpdateState(Config))).Should().Throw<ObjectDisposedException>();
    }

    [Fact]
    public void NullKeyOrConfig_Throws_EmptyKeyIsAResult()
    {
        using var ev = New(false);
        ((Action)(() => ev.EvaluateFlag(null!))).Should().Throw<ArgumentNullException>();
        ((Action)(() => ev.EvaluateString(null!, null, "d"))).Should().Throw<ArgumentNullException>();
        ((Action)(() => ev.UpdateState(null!))).Should().Throw<ArgumentNullException>();
        ev.EvaluateFlag("").ErrorCode.Should().Be("FLAG_NOT_FOUND");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void UnserializableContext_IsAnInvalidContextResult(bool cache)
    {
        using var ev = New(cache);
        var cycle = new List<object?>();
        cycle.Add(cycle);
        var result = ev.EvaluateFlag("targeted", new() { ["role"] = cycle });
        result.IsError.Should().BeTrue();
        result.Reason.Should().Be("ERROR");
        result.ErrorCode.Should().Be("INVALID_CONTEXT");

        var typed = ev.EvaluateBoolean("targeted", new() { ["role"] = cycle }, true);
        typed.ErrorCode.Should().Be("INVALID_CONTEXT");
        typed.Value.Should().BeTrue();

        // The evaluator keeps working.
        ev.EvaluateBoolean("targeted", new() { ["role"] = "admin" }, false).Value.Should().BeTrue();
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ResultShape_NullVariantAndEmptyMetadata(bool cache)
    {
        using var ev = New(cache);
        var missing = ev.EvaluateFlag("missing");
        missing.Variant.Should().BeNull();
        missing.FlagMetadata.Should().NotBeNull().And.BeEmpty();

        var disabled = ev.EvaluateBoolean("off", null, true);
        disabled.Reason.Should().Be("DISABLED");
        disabled.ErrorCode.Should().BeNull();
        disabled.IsError.Should().BeFalse();
        disabled.Variant.Should().BeNull();
        disabled.Value.Should().BeTrue();
    }

    [Fact]
    public void Coercion_FollowsTheContractTable()
    {
        using var ev = new FlagEvaluator(new FlagEvaluatorOptions { PoolMin = 1, PoolMax = 1 });
        ev.UpdateState("""
            {"flags": {
              "i2": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 2}},
              "f2": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 2.0}},
              "f15": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 1.5}},
              "big": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 2147483648}},
              "s": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": "x"}},
              "o": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": {"a": 1}}},
              "b": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": true}}
            }}
            """).Success.Should().BeTrue();

        ev.EvaluateInteger("i2", null, -1).Value.Should().Be(2);
        ev.EvaluateInteger("f2", null, -1).Value.Should().Be(2);
        ev.EvaluateDouble("i2", null, -1).Value.Should().Be(2.0);
        foreach (var key in new[] { "f15", "big", "s", "b", "o" })
        {
            var r = ev.EvaluateInteger(key, null, -1);
            (r.ErrorCode, r.Value, r.Variant).Should().Be(("TYPE_MISMATCH", -1, (string?)null), key);
        }
        ev.EvaluateString("i2", null, "d").ErrorCode.Should().Be("TYPE_MISMATCH");
        ev.EvaluateDouble("b", null, 0.5).ErrorCode.Should().Be("TYPE_MISMATCH");
        ev.EvaluateBoolean("s", null, false).ErrorCode.Should().Be("TYPE_MISMATCH");
        ev.EvaluateObject("o", null, default).Value.GetProperty("a").GetInt32().Should().Be(1);
        ev.EvaluateObject("i2", null, JsonDocument.Parse("{}").RootElement).ErrorCode.Should().Be("TYPE_MISMATCH");
    }
}

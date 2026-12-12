using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The update result contract (ARCHITECTURE.md, Update result and Flag-set metadata getter): the
/// public result is success, error and changedFlags; the module's plumbing feeds the host caches only.
/// </summary>
public class UpdateResultContractTests
{
    private const string Config = """
    {
        "metadata": { "flagSet": "set-a", "$internal": "x" },
        "flags": {
            "static": { "state": "ENABLED", "variants": { "on": true }, "defaultVariant": "on" },
            "targeted": {
                "state": "ENABLED", "variants": { "on": true, "off": false }, "defaultVariant": "off",
                "targeting": { "if": [{ "==": [{ "var": "tier" }, "gold"] }, "on", "off"] }
            }
        }
    }
    """;

    private static FlagEvaluator New(bool cache) => new(new FlagEvaluatorOptions
    {
        UseCompileCache = cache,
        PoolMin = 1,
        PoolMax = 1,
    });

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void TheResultHasSuccessErrorAndChangedFlags(bool cache)
    {
        using var ev = New(cache);
        var result = ev.UpdateState(Config);
        result.Success.Should().BeTrue();
        result.Error.Should().BeNull();
        result.ChangedFlags.Should().BeEquivalentTo("static", "targeted");

        using var doc = JsonDocument.Parse(JsonSerializer.Serialize(result));
        doc.RootElement.EnumerateObject().Select(p => p.Name).Should()
            .BeEquivalentTo("success", "error", "changedFlags");

        ev.UpdateState(Config).ChangedFlags.Should().NotBeNull().And.BeEmpty();

        // The host caches are still built from the module's output.
        ev.Cache.PreEvaluated.Should().ContainKey("static");
        ev.Cache.ContextFilters["targeted"].Keys.Should().Contain("tier");
        if (!cache)
            ev.Cache.FlagIndices.Should().ContainKeys("static", "targeted");
        ev.EvaluateFlag("targeted", new Dictionary<string, object?> { ["tier"] = "gold" }).Variant.Should().Be("on");
        ev.EvaluateFlag("static").Reason.Should().Be("STATIC");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ARejectedUpdateHasAnErrorAndNoChangedFlags(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(Config).Success.Should().BeTrue();
        var result = ev.UpdateState("""{"flags": {"bad": {"state": "NOPE"}}}""");
        result.Success.Should().BeFalse();
        result.Error.Should().NotBeNullOrEmpty();
        result.ChangedFlags.Should().NotBeNull().And.BeEmpty();
        ev.GetFlagSetMetadata().Keys.Should().BeEquivalentTo("flagSet");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void TheMetadataGetterIsEmptyFirstAndHasNoDollarKeys(bool cache)
    {
        using var ev = New(cache);
        ev.GetFlagSetMetadata().Should().NotBeNull().And.BeEmpty();
        ev.UpdateState("not json").Success.Should().BeFalse();
        ev.GetFlagSetMetadata().Should().NotBeNull().And.BeEmpty();

        ev.UpdateState(Config).Success.Should().BeTrue();
        var md = ev.GetFlagSetMetadata();
        md.Keys.Should().BeEquivalentTo("flagSet");
        md["flagSet"].GetString().Should().Be("set-a");
    }
}

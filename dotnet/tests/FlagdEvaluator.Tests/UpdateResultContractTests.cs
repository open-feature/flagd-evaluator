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

    // Keys include U+FFFD and U+1F600: UTF-16 order differs from code point order.
    private const string ExactA = "{\"flags\":{\"keep\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"change\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"gone\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false}},\"rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"a@x\"]},\"on\",\"off\"]}},\"same-rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"s@x\"]},\"on\",\"off\"]}},\"\\uFFFD\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"\\uD83D\\uDE00\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}}}}";
    private const string ExactB = "{\"flags\":{\"keep\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"change\":{\"state\":\"DISABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"new\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"b@x\"]},\"on\",\"off\"]}},\"same-rule\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"==\":[{\"var\":\"email\"},\"s@x\"]},\"on\",\"off\"]}},\"\\uFFFD\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}},\"\\uD83D\\uDE00\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":true,\"off\":false}}}}";

    /// <summary>
    /// ChangedFlags exactly, in both modes: every flag on the first load, sorted by code point; a
    /// rejected update changes nothing, so the reload is compared with the configuration that kept
    /// serving (modified, added and removed flags, unchanged ones absent); the same configuration
    /// again changes nothing.
    /// </summary>
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ChangedFlagsAreExactAcrossARejectedUpdate(bool cache)
    {
        using var ev = New(cache);
        ev.UpdateState(ExactA).ChangedFlags.Should()
            .Equal("change", "gone", "keep", "rule", "same-rule", "\uFFFD", "\U0001F600");
        var rejected = ev.UpdateState("{\"flags\":{\"keep\":");
        rejected.Success.Should().BeFalse();
        rejected.ChangedFlags.Should().BeEmpty();
        ev.UpdateState(ExactB).ChangedFlags.Should().Equal("change", "gone", "new", "rule");
        ev.UpdateState(ExactB).ChangedFlags.Should().BeEmpty();
    }

    [Fact]
    public void CodePointOrderIsUtf8ByteOrder()
    {
        string[] keys = ["\U0001F600", "\uFFFD", "a", "", "\uE000", "\U00010000"];
        var byCodePoint = keys.ToList();
        byCodePoint.Sort(LoadedConfig.CompareCodePoints);
        var byUtf8 = keys.OrderBy(k => Convert.ToHexString(System.Text.Encoding.UTF8.GetBytes(k)), StringComparer.Ordinal).ToList();
        byCodePoint.Should().Equal(byUtf8);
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

using System.Text;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The context walk (#343) writes the filter walk's bytes for the same input, and
/// SerializeFiltered picks it only for a sorted filter, a small enough context and an ordinal
/// dictionary.
/// </summary>
public class ContextSerializerTests
{
    private static readonly string[] Keys = Enumerable.Range(0, 64).Select(i => $"k{i:D2}").ToArray();

    private static string Text(ReadOnlySpan<byte> bytes) => Encoding.UTF8.GetString(bytes);

    public static IEnumerable<object[]> Contexts()
    {
        yield return new object[] { "none", new Dictionary<string, object?> { ["other"] = 1, ["$flagd"] = 2 } };
        yield return new object[] { "two", new Dictionary<string, object?> { ["k00"] = "v", ["targetingKey"] = "u" } };
        yield return new object[] { "order", new Dictionary<string, object?> { ["k01"] = 1, ["k50"] = "x", ["k07"] = true, ["k63"] = null } };
        yield return new object[] { "rented", Enumerable.Range(0, 40).ToDictionary(i => $"k{i:D2}", i => (object?)i) };
        yield return new object[] { "large", Enumerable.Range(0, 100).ToDictionary(i => $"k{i:D2}", i => (object?)i) };
    }

    [Theory]
    [MemberData(nameof(Contexts))]
    public void ContextWalkWritesTheFilterWalksBytes(string name, Dictionary<string, object?> context)
    {
        var filter = new ContextFilter(Keys);
        filter.Sorted.Should().BeTrue();
        var want = Text(ContextSerializer.SerializeFilterWalk(context, filter));
        Text(ContextSerializer.SerializeContextWalk(context, filter)).Should().Be(want, name);
        Text(ContextSerializer.SerializeFiltered(context, filter)).Should().Be(want, name);
    }

    [Fact]
    public void TheGateWalksOnlySmallContextsOfLargeSortedFilters()
    {
        var filter = new ContextFilter(Keys);
        // 64 keys: log2 + 1 = 7 comparisons a context key, so up to 9 context keys.
        filter.WalkContext(9).Should().BeTrue();
        filter.WalkContext(10).Should().BeFalse();
        new ContextFilter(Keys.Take(ContextFilter.MinWalkFilter - 1)).Sorted.Should().BeFalse();
        new ContextFilter(Keys.Reverse()).Sorted.Should().BeFalse();
    }

    [Fact]
    public void AnIgnoreCaseDictionaryIsFilterWalked()
    {
        var filter = new ContextFilter(Keys);
        var context = new Dictionary<string, object?>(StringComparer.OrdinalIgnoreCase) { ["K01"] = 1, ["k02"] = 2 };
        Text(ContextSerializer.SerializeFiltered(context, filter))
            .Should().Be(Text(ContextSerializer.SerializeFilterWalk(context, filter)))
            .And.Be("{\"k01\":1,\"k02\":2}");
    }
}

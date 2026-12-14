using System.Text;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// A context smaller than a large filter is walked instead of the filter (#343): it must write the
/// same bytes as the filter walk, in the filter's order.
/// </summary>
public class ContextSerializerTests
{
    private static readonly string[] Keys = Enumerable.Range(0, 64).Select(i => $"k{63 - i}").ToArray();

    /// <summary>The reference: the filter walked key by key with TryGetValue.</summary>
    private static string FilterWalk(Dictionary<string, object?> context, ContextFilter filter)
    {
        var sb = new StringBuilder("{");
        foreach (var key in filter.Keys)
        {
            if (!context.TryGetValue(key, out var value))
                continue;
            if (sb.Length > 1)
                sb.Append(',');
            sb.Append(System.Text.Json.JsonSerializer.Serialize(key)).Append(':')
              .Append(System.Text.Json.JsonSerializer.Serialize(value));
        }
        return sb.Append('}').ToString();
    }

    public static IEnumerable<object[]> Contexts()
    {
        yield return new object[] { "none", new Dictionary<string, object?> { ["other"] = 1, ["$flagd"] = 2 } };
        yield return new object[] { "two", new Dictionary<string, object?> { ["k0"] = "v", ["targetingKey"] = "u" } };
        yield return new object[] { "order", new Dictionary<string, object?> { ["k1"] = 1, ["k50"] = "x", ["k7"] = true, ["k63"] = null } };
        yield return new object[] { "rented", Enumerable.Range(0, 40).ToDictionary(i => $"k{i}", i => (object?)i) };
        yield return new object[] { "filter-walked", Enumerable.Range(0, 100).ToDictionary(i => $"k{i}", i => (object?)i) };
        yield return new object[] { "ignore-case", new Dictionary<string, object?>(StringComparer.OrdinalIgnoreCase) { ["K1"] = 1, ["k2"] = 2 } };
    }

    [Theory]
    [MemberData(nameof(Contexts))]
    public void ContextWalkWritesTheFilterWalksBytes(string name, Dictionary<string, object?> context)
    {
        var filter = new ContextFilter(Keys);
        filter.Index.Should().NotBeNull();
        var got = Encoding.UTF8.GetString(ContextSerializer.SerializeFiltered(context, filter));
        got.Should().Be(FilterWalk(context, filter), name);
    }

    [Fact]
    public void SmallFilterHasNoIndex() =>
        new ContextFilter(Keys.Take(ContextFilter.SmallFilter)).Index.Should().BeNull();
}

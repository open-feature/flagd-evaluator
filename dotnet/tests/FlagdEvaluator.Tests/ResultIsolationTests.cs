using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Results are the caller's: whatever a caller does to one, the next evaluation returns the
/// configuration's result. The counterpart of js/tests/result-isolation.test.ts, in both modes
/// (stateful and compile cache). Values are <see cref="JsonElement"/>s, which are immutable, so
/// a caller can change the result's properties and its metadata dictionary only.
/// </summary>
public class ResultIsolationTests
{
    private const string Variants =
        """{"obj": {"nested": {"a": 1}, "list": [1, 2]}, "other": {"nested": {"a": 2}}}""";
    private const string Metadata = """{"owner": "team-a", "version": 1}""";

    private static readonly string Config = """
    {
      "metadata": {"flagSet": "set-a"},
      "flags": {
        "static": {"state": "ENABLED", "variants": VARIANTS, "defaultVariant": "obj", "metadata": METADATA},
        "disabled": {"state": "DISABLED", "variants": VARIANTS, "defaultVariant": "obj", "metadata": METADATA},
        "indexed": {"state": "ENABLED", "variants": VARIANTS, "defaultVariant": "other", "metadata": METADATA,
          "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "obj", "other"]}},
        "fullContext": {"state": "ENABLED", "variants": VARIANTS, "defaultVariant": "other", "metadata": METADATA,
          "targeting": {"if": [{"==": [{"var": {"cat": ["ti", "er"]}}, "gold"]}, "obj", "other"]}}
      }
    }
    """.Replace("VARIANTS", Variants).Replace("METADATA", Metadata);

    private static Dictionary<string, object?> Ctx() => new() { ["tier"] = "gold" };

    private static FlagEvaluator New(bool cache, out UpdateStateResult state, string? config = null, bool permissive = false)
    {
        var ev = new FlagEvaluator(new FlagEvaluatorOptions
        {
            UseCompileCache = cache,
            PermissiveValidation = permissive,
            PoolMin = 1,
            PoolMax = 1,
        });
        state = ev.UpdateState(config ?? Config);
        state.Success.Should().BeTrue(state.Error);
        return ev;
    }

    /// <summary>The result as JSON: an independent, comparable copy.</summary>
    private static string Json(EvaluationResult r) => JsonSerializer.Serialize(new
    {
        value = r.Value?.GetRawText(),
        r.Variant,
        r.Reason,
        r.ErrorCode,
        r.ErrorMessage,
        metadata = r.FlagMetadata?.OrderBy(p => p.Key, StringComparer.Ordinal)
            .Select(p => new[] { p.Key, p.Value.GetRawText() }),
    });

    /// <summary>Mutates everything a caller could reach in a result.</summary>
    private static void Scribble(EvaluationResult r)
    {
        if (r.FlagMetadata != null)
        {
            r.FlagMetadata["owner"] = JsonSerializer.SerializeToElement("mallory");
            r.FlagMetadata.Remove("version");
            r.FlagMetadata["added"] = JsonSerializer.SerializeToElement(true);
        }
        r.FlagMetadata = null;
        r.Value = JsonSerializer.SerializeToElement("scribbled");
        r.Variant = "scribbled";
        r.Reason = "SCRIBBLED";
        r.ErrorCode = "SCRIBBLED";
        r.ErrorMessage = "scribbled";
    }

    public static IEnumerable<object[]> FlagsAndModes() =>
        from flag in new[] { "static", "disabled", "indexed", "fullContext", "missing" }
        from cache in new[] { false, true }
        select new object[] { flag, cache };

    [Theory]
    [MemberData(nameof(FlagsAndModes))]
    public void ACallerMutatingAResultDoesNotChangeLaterResults(string flag, bool cache)
    {
        using var ev = New(cache, out _);
        var first = ev.EvaluateFlag(flag, Ctx());
        var expected = Json(first);
        if (flag == "missing")
        {
            first.ErrorCode.Should().Be("FLAG_NOT_FOUND");
            first.FlagMetadata!["flagSet"].GetString().Should().Be("set-a");
        }
        else
        {
            // A disabled flag has no value, only metadata.
            if (flag == "disabled")
                first.Value.Should().BeNull();
            else
                first.Value!.Value.GetProperty("nested").GetProperty("a").GetInt32().Should().Be(1);
            first.FlagMetadata!["owner"].GetString().Should().Be("team-a");
            first.FlagMetadata["version"].GetInt32().Should().Be(1);
        }

        Scribble(first);

        var second = ev.EvaluateFlag(flag, Ctx());
        second.Should().NotBeSameAs(first);
        Json(second).Should().Be(expected);
        second.FlagMetadata.Should().NotBeSameAs(ev.EvaluateFlag(flag, Ctx()).FlagMetadata);

        // And once more, after changing the second result.
        Scribble(second);
        Json(ev.EvaluateFlag(flag, Ctx())).Should().Be(expected);
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ACallerMutatingTheUpdateStateResultDoesNotChangeLaterResults(bool cache)
    {
        using var ev = New(cache, out var state);
        var expectedStatic = Json(ev.EvaluateFlag("static"));
        var expectedDisabled = Json(ev.EvaluateFlag("disabled"));

        Scribble(state.PreEvaluated!["static"]);
        Scribble(state.PreEvaluated["disabled"]);
        state.PreEvaluated.Remove("static");
        state.FlagSetMetadata!["flagSet"] = JsonSerializer.SerializeToElement("mallory");
        state.FlagSetMetadata["added"] = JsonSerializer.SerializeToElement(true);
        state.FlagIndices?.Clear();
        state.RequiredContextKeys?.Clear();

        Json(ev.EvaluateFlag("static")).Should().Be(expectedStatic);
        Json(ev.EvaluateFlag("disabled")).Should().Be(expectedDisabled);
        ev.EvaluateFlag("indexed", Ctx()).Variant.Should().Be("obj");
        ev.EvaluateFlag("missing").FlagMetadata!["flagSet"].GetString().Should().Be("set-a");
        var md = ev.GetFlagSetMetadata()!;
        md.Should().HaveCount(1);
        md["flagSet"].GetString().Should().Be("set-a");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void TheFlagSetMetadataIsReadOnly(bool cache)
    {
        using var ev = New(cache, out var state);
        var md = ev.GetFlagSetMetadata()!;
        md.Should().NotBeSameAs(state.FlagSetMetadata);
        (md is Dictionary<string, JsonElement>).Should().BeFalse("a caller could cast it and write to it");
        ((IDictionary<string, JsonElement>)md).IsReadOnly.Should().BeTrue();
        var write = () => ((IDictionary<string, JsonElement>)md)["flagSet"] = JsonSerializer.SerializeToElement("mallory");
        write.Should().Throw<NotSupportedException>();
        ev.GetFlagSetMetadata()!["flagSet"].GetString().Should().Be("set-a");
    }

    // Permissive validation lets nested metadata through. Nested values are JsonElements too:
    // replacing one in a result's dictionary is all a caller can do.
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ACallerMutatingNestedMetadataDoesNotChangeLaterResults(bool cache)
    {
        using var ev = New(cache, out _, permissive: true, config: """
            {"flags": {"static": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on",
              "metadata": {"nested": {"a": 1}}}}}
            """);
        var first = ev.EvaluateFlag("static");
        first.FlagMetadata!["nested"] = JsonSerializer.SerializeToElement(new { a = 99 });
        ev.EvaluateFlag("static").FlagMetadata!["nested"].GetProperty("a").GetInt32().Should().Be(1);
    }

    // Callers changing their results while others evaluate: no changed result.
    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void ConcurrentCallersMutatingTheirResultsDoNotAffectEachOther(bool cache)
    {
        using var ev = New(cache, out _);
        string[] flags = ["static", "disabled", "missing"];
        var expected = flags.ToDictionary(f => f, f => Json(ev.EvaluateFlag(f)));
        Parallel.For(0, 8, _ =>
        {
            for (int i = 0; i < 500; i++)
            {
                foreach (var flag in flags)
                {
                    var r = ev.EvaluateFlag(flag);
                    Json(r).Should().Be(expected[flag]);
                    Scribble(r);
                }
                ev.EvaluateBool("static", null, false);
            }
        });
    }
}

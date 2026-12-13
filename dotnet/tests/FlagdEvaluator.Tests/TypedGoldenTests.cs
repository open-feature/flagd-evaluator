using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// The typed methods against tests/fixtures/typed-golden.jsonl (ARCHITECTURE.md, "Typed-evaluation
/// golden fixture"): the details every typed method returns for every flag of
/// typed-golden-flags.json and the unknown key, in both modes. The fixture holds the i64 integer
/// results; .NET's integer is 32-bit, so an integer line outside the int range expects a
/// TYPE_MISMATCH with the caller's default. errorMessage is not compared.
/// </summary>
public class TypedGoldenTests
{
    private static string RepoRoot()
    {
        var dir = new DirectoryInfo(AppContext.BaseDirectory);
        while (dir != null && !File.Exists(Path.Combine(dir.FullName, "tests", "fixtures", "typed-golden.jsonl")))
            dir = dir.Parent;
        return dir?.FullName ?? throw new InvalidOperationException("repository root not found");
    }

    [Theory]
    [InlineData(false)]
    [InlineData(true)]
    public void TypedMethodsMatchTheGoldenDetails(bool cache)
    {
        var root = RepoRoot();
        var lines = File.ReadAllLines(Path.Combine(root, "tests", "fixtures", "typed-golden.jsonl"));
        var header = JsonDocument.Parse(lines[0]).RootElement;
        header.TryGetProperty("path", out _).Should().BeTrue("the first line is the header");
        var missingFlag = header.GetProperty("missingFlag").GetString()!;
        var flagCount = JsonDocument.Parse(File.ReadAllText(Path.Combine(root, header.GetProperty("path").GetString()!)))
            .RootElement.GetProperty("flags").EnumerateObject().Count();
        var types = new HashSet<string>();
        int derived = 0;
        bool sawMissing = false;

        using var ev = new FlagEvaluator(new FlagEvaluatorOptions
        {
            PoolMin = 1,
            PoolMax = 2,
            PermissiveValidation = true, // the array variant is not valid flagd schema
            UseCompileCache = cache,
        });
        var state = ev.UpdateState(File.ReadAllText(Path.Combine(root, header.GetProperty("path").GetString()!)));
        state.Success.Should().BeTrue(state.Error);

        int compared = 0;
        foreach (var text in lines.Skip(1).Where(l => l.Length > 0))
        {
            var line = JsonDocument.Parse(text).RootElement;
            var flag = line.GetProperty("flag").GetString()!;
            var type = line.GetProperty("type").GetString()!;
            var def = line.GetProperty("default");
            var expected = line.GetProperty("expected");
            types.Add(type);
            sawMissing |= flag == missingFlag;
            var what = $"{flag} as {type} ({(cache ? "compile cache" : "stateful")})";

            string? errorCode = Str(expected, "errorCode");
            string reason = expected.GetProperty("reason").GetString()!;
            string? variant = Str(expected, "variant");
            var value = expected.GetProperty("value");
            JsonElement actualValue;
            string? aVariant, aReason, aError;
            Dictionary<string, JsonElement> aMeta;

            switch (type)
            {
                case "boolean":
                    {
                        var r = ev.EvaluateBoolean(flag, null, def.GetBoolean());
                        (aVariant, aReason, aError, aMeta) = (r.Variant, r.Reason, r.ErrorCode, r.FlagMetadata);
                        actualValue = JsonSerializer.SerializeToElement(r.Value);
                        break;
                    }
                case "string":
                    {
                        var r = ev.EvaluateString(flag, null, def.GetString()!);
                        (aVariant, aReason, aError, aMeta) = (r.Variant, r.Reason, r.ErrorCode, r.FlagMetadata);
                        actualValue = JsonSerializer.SerializeToElement(r.Value);
                        break;
                    }
                case "integer":
                    {
                        // The file holds i64 results: outside int32 this binding must mismatch.
                        if (value.ValueKind == JsonValueKind.Number
                            && !(value.TryGetInt64(out var l) && l >= int.MinValue && l <= int.MaxValue))
                        {
                            derived++;
                            (errorCode, reason, variant, value) = ("TYPE_MISMATCH", "ERROR", null, def);
                        }
                        var r = ev.EvaluateInteger(flag, null, def.GetInt32());
                        (aVariant, aReason, aError, aMeta) = (r.Variant, r.Reason, r.ErrorCode, r.FlagMetadata);
                        actualValue = JsonSerializer.SerializeToElement(r.Value);
                        break;
                    }
                case "float":
                    {
                        var r = ev.EvaluateDouble(flag, null, def.GetDouble());
                        (aVariant, aReason, aError, aMeta) = (r.Variant, r.Reason, r.ErrorCode, r.FlagMetadata);
                        actualValue = JsonSerializer.SerializeToElement(r.Value);
                        break;
                    }
                case "object":
                    {
                        var r = ev.EvaluateObject(flag, null, def);
                        (aVariant, aReason, aError, aMeta) = (r.Variant, r.Reason, r.ErrorCode, r.FlagMetadata);
                        actualValue = r.Value;
                        break;
                    }
                default:
                    throw new InvalidOperationException($"unknown type {type}");
            }

            aReason.Should().Be(reason, what);
            aError.Should().Be(errorCode, what);
            aVariant.Should().Be(variant, what);
            Equal(actualValue, value, type).Should().BeTrue($"{what}: value {actualValue} vs {value}");
            var expectedMeta = expected.TryGetProperty("flagMetadata", out var m)
                ? m.EnumerateObject().ToDictionary(p => p.Name, p => p.Value)
                : new Dictionary<string, JsonElement>();
            aMeta.Keys.OrderBy(k => k, StringComparer.Ordinal).Should().Equal(expectedMeta.Keys.OrderBy(k => k, StringComparer.Ordinal), what);
            foreach (var (k, v) in expectedMeta)
                Equal(aMeta[k], v, "object").Should().BeTrue($"{what}: metadata {k}");
            compared++;
        }
        compared.Should().Be((flagCount + 1) * 5, "every flag and the missing key, once per type");
        types.Should().BeEquivalentTo(new[] { "boolean", "string", "integer", "float", "object" });
        sawMissing.Should().BeTrue();
        derived.Should().BeGreaterThanOrEqualTo(3, "int-2-pow-31, int-i64-max and int-neg-2-pow-31-minus-1 derive a mismatch");
    }

    private static string? Str(JsonElement e, string name) =>
        e.TryGetProperty(name, out var p) && p.ValueKind == JsonValueKind.String ? p.GetString() : null;

    /// <summary>Integers compare exactly, floats and nested numbers numerically as doubles.</summary>
    private static bool Equal(JsonElement a, JsonElement b, string type)
    {
        if (type == "integer" && a.ValueKind == JsonValueKind.Number && b.ValueKind == JsonValueKind.Number)
            return a.TryGetInt64(out var x) && b.TryGetInt64(out var y) && x == y;
        if (a.ValueKind != b.ValueKind
            && !(a.ValueKind is JsonValueKind.True or JsonValueKind.False && b.ValueKind is JsonValueKind.True or JsonValueKind.False))
            return false;
        switch (a.ValueKind)
        {
            case JsonValueKind.Number: return a.GetDouble() == b.GetDouble();
            case JsonValueKind.String: return a.GetString() == b.GetString();
            case JsonValueKind.Array:
                return a.GetArrayLength() == b.GetArrayLength()
                    && a.EnumerateArray().Zip(b.EnumerateArray()).All(p => Equal(p.First, p.Second, "object"));
            case JsonValueKind.Object:
                var pa = a.EnumerateObject().ToDictionary(p => p.Name, p => p.Value);
                var pb = b.EnumerateObject().ToDictionary(p => p.Name, p => p.Value);
                return pa.Count == pb.Count && pa.All(p => pb.TryGetValue(p.Key, out var o) && Equal(p.Value, o, "object"));
            default: return true;
        }
    }
}

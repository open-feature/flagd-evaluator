using System.Collections.Concurrent;
using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>
/// Runs the background-validation tests alone, after the parallel collections: the worker is a
/// pool task, and the other tests (blocked pool threads, parallel wasmtime compiles) can starve
/// it for far longer than any sensible wait on a small CI runner (#371).
/// </summary>
[CollectionDefinition(Name, DisableParallelization = true)]
public sealed class ValidationCollection
{
    public const string Name = "validation";
}

/// <summary>Validation modes and Permissive's background validation (#341).</summary>
[Collection(ValidationCollection.Name)]
public class ValidationModeTests
{
    // An upper bound for a hang, never a pacing mechanism: every wait here returns as soon as the
    // worker signals. It covers the worker's cold compile of the validator module (#361) on a
    // starved runner, where the whole suite crawls (#371).
    private static readonly TimeSpan Wait = TimeSpan.FromSeconds(90);

    // Invalid by the schema only: an unknown state is served as enabled.
    private const string Broken = """
        {"flags":{"broken":{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}}}
        """;

    private const string Valid = """
        {"flags":{"ok":{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a"}}}
        """;

    private static FlagEvaluator Create(bool compileCache, ValidationMode? mode = null,
        Action<ValidationWarnings>? handler = null, bool permissive = false)
    {
        var options = new FlagEvaluatorOptions
        {
            PoolMin = 1,
            PoolMax = 1,
            UseCompileCache = compileCache,
            PermissiveValidation = permissive,
            ValidationWarningHandler = handler,
        };
        if (mode is { } m)
            options.ValidationMode = m;
        return new FlagEvaluator(options);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void PermissiveReportsSchemaErrorsInTheBackground(bool compileCache)
    {
        var calls = new ConcurrentQueue<ValidationWarnings>();
        using var ev = Create(compileCache, ValidationMode.Permissive, calls.Enqueue);

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.EvaluateFlag("broken").Value!.Value.GetBoolean().Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().ContainSingle();
        var warnings = calls.Single();
        warnings.Errors.Should().NotBeEmpty();
        warnings.Errors.Should().Contain(e => e.Path.StartsWith("/flags"));
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void ValidConfigurationIsNotReported(bool compileCache)
    {
        var calls = 0;
        using var ev = Create(compileCache, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));

        ev.UpdateState(Valid).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(0);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void NewerUpdateSupersedesValidation(bool compileCache)
    {
        var calls = 0;
        using var ev = Create(compileCache, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));
        // Holds the task before its first validation, until the valid update is in.
        using var gate = new ManualResetEventSlim();
        var validations = 0;
        ev.BeforeValidate = () =>
        {
            Interlocked.Increment(ref validations);
            gate.Wait(Wait);
        };

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.UpdateState(Valid).Success.Should().BeTrue();
        gate.Set();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(0);
        validations.Should().BeLessThanOrEqualTo(2);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void NoReportAfterDispose(bool compileCache)
    {
        var disposed = 0;
        var afterDispose = 0;
        var ev = Create(compileCache, ValidationMode.Permissive, _ =>
        {
            if (Volatile.Read(ref disposed) != 0)
                Interlocked.Increment(ref afterDispose);
        });

        // Holds the task before its validation, until Dispose returned: in flight then.
        using var entered = new ManualResetEventSlim();
        using var gate = new ManualResetEventSlim();
        ev.BeforeValidate = () =>
        {
            entered.Set();
            gate.Wait(Wait);
        };

        ev.UpdateState(Broken).Success.Should().BeTrue();
        entered.Wait(Wait).Should().BeTrue("the validation is in flight");
        ev.Dispose();
        Volatile.Write(ref disposed, 1);
        ev.Freed.Should().BeFalse("the task still holds its reference");
        gate.Set();
        ev.WaitForValidation(Wait).Should().BeTrue();

        afterDispose.Should().Be(0);
        // The task released its reference: the pool and runtime are freed.
        ev.Freed.Should().BeTrue();
    }

    [Fact]
    public void ThrowingHandlerDoesNotStopTheWorker()
    {
        var calls = 0;
        using var ev = Create(true, ValidationMode.Permissive, _ =>
        {
            Interlocked.Increment(ref calls);
            throw new InvalidOperationException("handler failed");
        });

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        ev.UpdateState(Broken.Replace("\"a\"", "\"b\"")).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(2);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void OffLoadsWithoutValidationAndNeverReports(bool compileCache)
    {
        var calls = 0;
        using var ev = Create(compileCache, ValidationMode.Off, _ => Interlocked.Increment(ref calls));

        ev.UpdateState(Broken).Success.Should().BeTrue();
        var result = ev.EvaluateFlag("broken");
        result.Value!.Value.GetBoolean().Should().BeTrue();
        result.Variant.Should().Be("a");
        result.Reason.Should().Be("STATIC");
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(0);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void StrictRejectsAndNeverReports(bool compileCache)
    {
        var calls = 0;
        using var ev = Create(compileCache, handler: _ => Interlocked.Increment(ref calls));

        var result = ev.UpdateState(Broken);
        result.Success.Should().BeFalse();
        result.Error.Should().NotBeNullOrEmpty();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(0);
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void IdenticalConfigurationIsReportedOnce(bool compileCache)
    {
        var calls = 0;
        using var ev = Create(compileCache, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(1);
    }

    [Fact]
    public void ChangedConfigurationIsReportedOncePerChange()
    {
        var calls = 0;
        using var ev = Create(true, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));

        foreach (var config in new[] { Broken, Valid, Broken })
        {
            ev.UpdateState(config).Success.Should().BeTrue();
            ev.WaitForValidation(Wait).Should().BeTrue();
        }

        calls.Should().Be(2);
    }

    [Fact]
    public void IdenticalUpdateDoesNotSupersedeAPendingValidation()
    {
        var calls = 0;
        using var ev = Create(true, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));
        using var gate = new ManualResetEventSlim();
        ev.BeforeValidate = () => gate.Wait(Wait);

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.UpdateState(Broken).Success.Should().BeTrue();
        gate.Set();
        ev.WaitForValidation(Wait).Should().BeTrue();

        calls.Should().Be(1);
    }

    [Fact]
    public void ThrowingBeforeValidateLeavesTheWorkerIdleAndReusable()
    {
        var calls = 0;
        var ev = Create(true, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));
        var throws = 1;
        ev.BeforeValidate = () =>
        {
            if (Interlocked.Exchange(ref throws, 0) == 1)
                throw new InvalidOperationException("hook failed");
        };

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        calls.Should().Be(0);

        ev.UpdateState(Broken.Replace("\"a\"", "\"b\"")).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        calls.Should().Be(1);

        ev.Dispose();
        ev.Freed.Should().BeTrue();
    }

    [Fact]
    public void AJobQueuedWhileTheWorkerFailsIsStillValidated()
    {
        var calls = 0;
        var ev = Create(true, ValidationMode.Permissive, _ => Interlocked.Increment(ref calls));
        using var entered = new ManualResetEventSlim();
        using var release = new ManualResetEventSlim();
        var first = 1;
        ev.BeforeValidate = () =>
        {
            if (Interlocked.Exchange(ref first, 0) != 1)
                return;
            entered.Set();
            release.Wait(Wait);
            throw new InvalidOperationException("hook failed");
        };

        ev.UpdateState(Broken).Success.Should().BeTrue();
        entered.Wait(Wait).Should().BeTrue();
        // Queued while the worker is about to fail: its hash is stored, so it must not be dropped.
        var newer = Broken.Replace("\"a\"", "\"b\"");
        ev.UpdateState(newer).Success.Should().BeTrue();
        release.Set();
        ev.WaitForValidation(Wait).Should().BeTrue();
        calls.Should().Be(1);

        ev.Dispose();
        ev.Freed.Should().BeTrue();
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void StrictRejectionIsTheValidatorJsonAndTheOldConfigurationKeepsServing(bool compileCache)
    {
        using var ev = Create(compileCache);
        ev.ValidatorCreated.Should().BeTrue("Strict compiles the validator module at construction");

        ev.UpdateState(Valid).Success.Should().BeTrue();
        var result = ev.UpdateState(Broken);

        result.Success.Should().BeFalse();
        using var doc = JsonDocument.Parse(result.Error!);
        doc.RootElement.GetProperty("valid").GetBoolean().Should().BeFalse();
        var errors = doc.RootElement.GetProperty("errors");
        errors.GetArrayLength().Should().BeGreaterThan(0);
        errors.EnumerateArray().Should().Contain(e => e.GetProperty("path").GetString()!.StartsWith("/flags"));
        ev.EvaluateFlag("ok").Value!.Value.GetBoolean().Should().BeTrue();
        ev.EvaluateFlag("broken").ErrorCode.Should().Be("FLAG_NOT_FOUND");
    }

    private const string FourFlags = """
        {"flags":{
          "keep1":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",
                   "targeting":{"if":[{"==":[{"var":"tier"},"gold"]},"off","on"]}},
          "keep2":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",
                   "targeting":{"if":[{"==":[{"var":"tier"},"silver"]},"off","on"]}},
          "keep3":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",
                   "targeting":{"if":[{"==":[{"var":"tier"},"bronze"]},"off","on"]}},
          "edit":{"state":"ENABLED","variants":{"a":"x","b":"y"},"defaultVariant":"a",
                  "targeting":{"if":[{"==":[{"var":"tier"},"gold"]},"b","a"]}}
        },"metadata":{"flagSetId":"set"}}
        """;

    /// <summary>
    /// Strict validates what the load or prepare loaded (#362): the whole configuration on the
    /// first load, only the changed flags (and the non-flag members) after an incremental one. An
    /// invalid change is rejected with the validator's JSON, without a whole-load fallback, and
    /// the old configuration keeps serving with its tokens.
    /// </summary>
    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void StrictIncrementalRejectsAnInvalidChangeAndLoadsAValidOne(bool compileCache)
    {
        using var ev = Create(compileCache);
        var validated = new ConcurrentQueue<byte[]>();
        ev.StrictValidated = config => validated.Enqueue(config);

        ev.UpdateState(FourFlags).Success.Should().BeTrue();
        validated.Should().ContainSingle();
        validated.Single().Should().Equal(System.Text.Encoding.UTF8.GetBytes(FourFlags),
            "the first load validates the whole configuration");

        // One flag changed to an unknown state: invalid by the schema only.
        var invalid = ev.UpdateState(FourFlags.Replace("\"edit\":{\"state\":\"ENABLED\"", "\"edit\":{\"state\":\"BROKEN\""));
        invalid.Success.Should().BeFalse();
        using (var doc = JsonDocument.Parse(invalid.Error!))
        {
            doc.RootElement.GetProperty("valid").GetBoolean().Should().BeFalse();
            doc.RootElement.GetProperty("errors").EnumerateArray()
                .Should().Contain(e => e.GetProperty("path").GetString()!.StartsWith("/flags"));
        }
        validated.Should().HaveCount(2, "the rejection is not loaded (and validated) whole");
        FlagKeys(validated.ElementAt(1)).Should().Equal("edit");
        if (!compileCache)
            ev.IncrementalStats.Should().Be((0L, 0L, (string?)null));
        // The old configuration keeps serving.
        ev.EvaluateFlag("edit", new() { ["tier"] = "gold" }).Value!.Value.GetString().Should().Be("y");

        // A valid change loads incrementally, with the tokens the rejection left alone.
        var changed = ev.UpdateState(FourFlags.Replace("\"b\":\"y\"", "\"b\":\"z\""));
        changed.Success.Should().BeTrue(changed.Error);
        changed.ChangedFlags.Should().Equal("edit");
        ev.EvaluateFlag("edit", new() { ["tier"] = "gold" }).Value!.Value.GetString().Should().Be("z");
        ev.EvaluateFlag("keep1", new() { ["tier"] = "gold" }).Value!.Value.GetBoolean().Should().BeFalse();
        validated.Should().HaveCount(3);
        var reduced = validated.ElementAt(2);
        FlagKeys(reduced).Should().Equal("edit");
        using (var doc = JsonDocument.Parse(reduced))
            doc.RootElement.GetProperty("metadata").GetProperty("flagSetId").GetString().Should().Be("set",
                "every non-flag member is validated again");
        if (compileCache)
            ev.LastPrepareIncremental.Should().BeTrue();
        else
            ev.IncrementalStats.Loads.Should().Be(1);
    }

    private static string[] FlagKeys(byte[] config)
    {
        using var doc = JsonDocument.Parse(config);
        return doc.RootElement.GetProperty("flags").EnumerateObject().Select(p => p.Name).ToArray();
    }

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void OffNeverCreatesAValidator(bool compileCache)
    {
        using var ev = Create(compileCache, ValidationMode.Off);
        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.UpdateState(Valid).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        ev.ValidatorCreated.Should().BeFalse();
    }

    [Fact]
    public void PermissiveCompilesTheValidatorOnTheWorkersFirstJob()
    {
        var calls = new ConcurrentQueue<ValidationWarnings>();
        using var ev = Create(true, ValidationMode.Permissive, calls.Enqueue);
        ev.ValidatorCreated.Should().BeFalse("Permissive compiles the validator lazily");

        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();

        ev.ValidatorCreated.Should().BeTrue();
        calls.Should().ContainSingle();
    }

    [Fact]
    public void BooleanAliasSelectsPermissive()
    {
        var options = new FlagEvaluatorOptions { PermissiveValidation = true };
        options.ValidationMode.Should().Be(ValidationMode.Permissive);

        var calls = new ConcurrentQueue<ValidationWarnings>();
        using var ev = Create(true, handler: calls.Enqueue, permissive: true);
        ev.UpdateState(Broken).Success.Should().BeTrue();
        ev.WaitForValidation(Wait).Should().BeTrue();
        calls.Should().ContainSingle();
    }

    [Fact]
    public void ExplicitModeWinsOverTheAlias()
    {
        var options = new FlagEvaluatorOptions { ValidationMode = ValidationMode.Off, PermissiveValidation = true };
        options.ValidationMode.Should().Be(ValidationMode.Off);
        options.PermissiveValidation.Should().BeFalse();

        new FlagEvaluatorOptions().ValidationMode.Should().Be(ValidationMode.Strict);
    }

    /// <summary>
    /// Without a reduced configuration (a whole load, or an incremental one whose
    /// <c>take_load_reduced</c> handed over nothing) Strict validates the whole configuration
    /// (#362): a missing reduced text costs a validation, never skips one.
    /// </summary>
    [Fact]
    public void StrictValidatesTheWholeConfigurationWithoutAReducedOne()
    {
        using var ev = Create(compileCache: false);
        var validated = new ConcurrentQueue<byte[]>();
        ev.StrictValidated = config => validated.Enqueue(config);
        var broken = FourFlags.Replace("ENABLED", "BROKEN");
        var reduced = System.Text.Encoding.UTF8.GetBytes(
            """{"flags":{"x":{"state":"ENABLED","variants":{"on":true},"defaultVariant":"on"}}}""");

        ev.StrictValidate(broken, null).Should().NotBeNull("the whole, invalid configuration is validated");
        validated.Single().Should().Equal(System.Text.Encoding.UTF8.GetBytes(broken));

        validated.Clear();
        ev.StrictValidate(broken, reduced).Should().BeNull("only the reduced configuration is validated");
        validated.Single().Should().Equal(reduced);
    }
}

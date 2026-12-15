using System.Collections.Concurrent;
using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

/// <summary>Validation modes and Permissive's background validation (#341).</summary>
public class ValidationModeTests
{
    private static readonly TimeSpan Wait = TimeSpan.FromSeconds(30);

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

    private const string TwoFlags = """
        {"flags":{
          "keep":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on",
                  "targeting":{"if":[{"==":[{"var":"tier"},"gold"]},"off","on"]}},
          "edit":{"state":"ENABLED","variants":{"a":"x","b":"y"},"defaultVariant":"a",
                  "targeting":{"if":[{"==":[{"var":"tier"},"gold"]},"b","a"]}}
        }}
        """;

    [Theory]
    [InlineData(true)]
    [InlineData(false)]
    public void StrictIncrementalRejectsAnInvalidChangeAndLoadsAValidOne(bool compileCache)
    {
        using var ev = Create(compileCache);
        var records = new ConcurrentQueue<int>();
        ev.StrictValidated = known => records.Enqueue(known.Length);

        ev.UpdateState(TwoFlags).Success.Should().BeTrue();
        // One flag changed to an unknown state: invalid by the schema only.
        var invalid = ev.UpdateState(TwoFlags.Replace("\"edit\":{\"state\":\"ENABLED\"", "\"edit\":{\"state\":\"BROKEN\""));
        invalid.Success.Should().BeFalse();
        invalid.Error.Should().Contain("\"valid\":false");
        invalid.Error.Should().Contain("\"path\":\"/flags");

        var changed = ev.UpdateState(TwoFlags.Replace("\"b\":\"y\"", "\"b\":\"z\""));
        changed.Success.Should().BeTrue(changed.Error);
        changed.ChangedFlags.Should().Equal("edit");
        ev.EvaluateFlag("edit", new() { ["tier"] = "gold" }).Value!.Value.GetString().Should().Be("z");

        var sizes = records.ToArray();
        sizes.Should().HaveCount(3);
        sizes[0].Should().Be(0, "nothing is held before the first load");
        // validate_flags_since got the records held for the loaded configuration (24 bytes each):
        // reuse tokens in compile-cache mode, load tokens in stateful mode. Both flags are held
        // after the first load, and the rejection left them alone.
        sizes[1].Should().Be(2 * 24);
        sizes[2].Should().Be(2 * 24);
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
}

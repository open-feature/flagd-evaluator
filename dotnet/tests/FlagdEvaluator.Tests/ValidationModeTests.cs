using System.Collections.Concurrent;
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

    [Fact]
    public void OnlyPermissiveRequiresValidateFlags()
    {
        WasmInstance.ModeExports(ValidationMode.Permissive).Should().Equal("validate_flags");
        WasmInstance.ModeExports(ValidationMode.Strict).Should().BeEmpty();
        WasmInstance.ModeExports(ValidationMode.Off).Should().BeEmpty();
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

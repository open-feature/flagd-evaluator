using System.Diagnostics;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Background validation (<see cref="ValidationMode.Permissive"/>): a configuration loads without
/// the schema and is validated afterwards, on a throwaway instance spawned from the validator
/// memory. One latest-wins slot holds the configuration of the last successful update; at most
/// one task drains it, and reports only for the configuration still serving.
/// </summary>
public sealed partial class FlagEvaluator
{
    private const string EmptyConfig = "{\"flags\":{}}";

    private readonly Action<ValidationWarnings> _warningHandler;

    // Guards the slot, the sequence and _validating. Taken after _updateLock, never before it.
    private readonly object _validationLock = new();
    // Held while a handler runs; Dispose takes it, so no handler call starts after Dispose.
    private readonly object _handlerLock = new();
    // The successful updates so far; a validation reports only while its sequence is the latest.
    private long _validationSeq;
    private PendingValidation? _pending;
    private bool _validating;

    private sealed record PendingValidation(long Seq, string Config, Snapshot Validator);

    /// <summary>
    /// Puts the configuration just applied into the slot, replacing any pending one, and starts
    /// the task unless it runs. Called under the update lock, from an entered call.
    /// </summary>
    private void QueueValidation(string configJson)
    {
        var validator = _validator;
        if (validator == null)
            return; // only after Dispose: nothing to report
        lock (_validationLock)
        {
            _pending = new PendingValidation(++_validationSeq, configJson, validator);
            if (_validating)
                return;
            _validating = true;
            // The task holds a reference, so the pool and runtime outlive it (see Exit).
            Interlocked.Increment(ref _active);
        }
        Task.Run(RunValidations);
    }

    private void RunValidations()
    {
        while (true)
        {
            PendingValidation next;
            lock (_validationLock)
            {
                if (_pending == null || Volatile.Read(ref _disposed) != 0)
                {
                    _pending = null;
                    _validating = false;
                    // Inside the lock: once a waiter sees the task idle, its reference is released.
                    Exit();
                    Monitor.PulseAll(_validationLock);
                    return;
                }
                next = _pending;
                _pending = null;
            }
            BeforeValidate?.Invoke();
            var warnings = Validate(next);
            if (warnings != null)
                Report(next.Seq, warnings);
        }
    }

    /// <summary>The schema errors of the configuration, or null when it is valid or the validation failed.</summary>
    private ValidationWarnings? Validate(PendingValidation job)
    {
        WasmInstance? inst = null;
        try
        {
            inst = Spawn(job.Validator);
            var result = ParseValidation(inst.CallValidateFlags(job.Config));
            if (result.Valid)
                return null;
            IReadOnlyList<ValidationError> errors = result.Errors is { Count: > 0 } e
                ? e
                : new[] { new ValidationError { Message = "invalid configuration" } };
            return new ValidationWarnings(errors);
        }
        catch (Exception e)
        {
            Trace.TraceWarning($"flagd-evaluator: background validation failed: {e.Message}");
            return null;
        }
        finally
        {
            inst?.Dispose();
        }
    }

    private void Report(long seq, ValidationWarnings warnings)
    {
        lock (_handlerLock)
        {
            if (Volatile.Read(ref _disposed) != 0)
                return;
            lock (_validationLock)
            {
                if (seq != _validationSeq)
                    return; // a newer configuration is serving
            }
            try
            {
                _warningHandler(warnings);
            }
            catch (Exception e)
            {
                Trace.TraceWarning($"flagd-evaluator: validation warning handler threw: {e}");
            }
        }
    }

    /// <summary>Dispose: drops the pending validation and waits for a running handler call.</summary>
    private void CancelValidation()
    {
        lock (_validationLock)
            _pending = null;
        lock (_handlerLock)
        {
        }
    }

    private static ValidateResult ParseValidation(string json) =>
        JsonSerializer.Deserialize<ValidateResult>(json)
        ?? throw new EvaluatorException("validate_flags returned null");

    private static void TraceWarnings(ValidationWarnings warnings) =>
        Trace.TraceWarning(
            $"flagd-evaluator: the configuration serving has {warnings.Errors.Count} schema error(s): {warnings}");

    /// <summary>
    /// Tests only: waits until no validation is pending or running (and the task released its
    /// reference). False on timeout.
    /// </summary>
    internal bool WaitForValidation(TimeSpan timeout)
    {
        var deadline = DateTime.UtcNow + timeout;
        lock (_validationLock)
        {
            while (_validating)
            {
                var left = deadline - DateTime.UtcNow;
                if (left <= TimeSpan.Zero || !Monitor.Wait(_validationLock, left))
                    return !_validating;
            }
            return true;
        }
    }

    /// <summary>Tests only: called on the task before each validation.</summary>
    internal Action? BeforeValidate { get; set; }

    /// <summary>Tests only: true once the pool and runtime are freed.</summary>
    internal bool Freed => Volatile.Read(ref _freed) != 0;
}

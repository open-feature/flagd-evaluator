using System.Runtime.InteropServices;
using System.Security.Cryptography;
using System.Text.Json;

namespace FlagdEvaluator;

/// <summary>
/// Schema validation, on the validator module (<c>flagd_validator.wasm</c>, #348), always on a
/// throwaway instance spawned from the validator image.
/// <para>
/// <see cref="ValidationMode.Strict"/>: what every update loaded is validated before it is
/// published (<see cref="StrictValidate"/>). <see cref="ValidationMode.Permissive"/>: a configuration loads
/// without the schema and is validated afterwards, in the background. One latest-wins slot holds
/// the configuration of the last successful update; at most one task drains it, and reports only
/// for the configuration still serving. <see cref="ValidationMode.Off"/>: the validator module is
/// never compiled or instantiated.
/// </para>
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
    // SHA-256 of the configuration last posted; an identical update is not validated again.
    // Under the update lock.
    private byte[]? _lastPostedHash;
    private PendingValidation? _pending;
    private bool _validating;

    private sealed record PendingValidation(long Seq, string Config);

    // The validator image: a validator-module instance's memory after one warm-up
    // validate_flags('{"flags":{}}'), so the schema is compiled in it. Made on first use.
    private readonly object _validatorImageLock = new();
    private Snapshot? _validatorImage;

    /// <summary>Tests only: the configuration bytes each Strict validation validated.</summary>
    internal Action<byte[]>? StrictValidated { get; set; }

    /// <summary>True once the validator module has been compiled (tests).</summary>
    internal bool ValidatorCreated => _runtime.ValidatorCompiled;

    /// <summary>
    /// The image validators are spawned from; the first call instantiates the validator module
    /// (compiling it, in Permissive) and warms it up.
    /// </summary>
    private Snapshot ValidatorImage()
    {
        lock (_validatorImageLock)
        {
            if (_validatorImage != null)
                return _validatorImage;
            using var inst = ValidatorInstance.Create(_runtime);
            var warmUp = ParseValidation(inst.CallValidateFlags(EmptyConfig));
            if (!warmUp.Valid)
                throw new EvaluatorException($"{WasmRuntime.ValidatorResource}: validating an empty configuration failed");
            return _validatorImage = inst.CaptureImage();
        }
    }

    /// <summary>
    /// Strict: validates what a load or prepare loaded, on a throwaway validator instance, before
    /// it is published (#362): <paramref name="reduced"/> (from <c>take_load_reduced</c>: the
    /// changed flags and every non-flag member) after an incremental one, whose other flags passed
    /// this validation when they were loaded; else the whole <paramref name="configJson"/>. Null
    /// when valid (or not Strict); else the failed update, whose error is the validator's JSON
    /// verbatim. Never throws for a validation failure.
    /// </summary>
    internal UpdateStateResult? StrictValidate(string configJson, byte[]? reduced)
    {
        if (_validationMode != ValidationMode.Strict)
            return null;
        string json;
        try
        {
            var config = reduced ?? System.Text.Encoding.UTF8.GetBytes(configJson);
            var image = ValidatorImage();
            using var inst = ValidatorInstance.Spawn(_runtime, image);
            StrictValidated?.Invoke(config);
            json = inst.CallValidateFlags(config);
        }
        catch (Wasmtime.WasmtimeException e)
        {
            return new UpdateStateResult { Success = false, Error = $"validator instance trapped: {e.Message}" };
        }
        catch (EvaluatorException e)
        {
            return new UpdateStateResult { Success = false, Error = $"validation failed: {e.Message}" };
        }
        ValidateResult result;
        try
        {
            result = ParseValidation(json);
        }
        catch (Exception e) when (e is JsonException or EvaluatorException)
        {
            return new UpdateStateResult { Success = false, Error = $"validation failed: {e.Message}" };
        }
        return result.Valid ? null : new UpdateStateResult { Success = false, Error = json };
    }

    /// <summary>
    /// Puts the configuration just applied into the slot, replacing any pending one, and starts
    /// the task unless it runs. Called under the update lock, from an entered call. A
    /// configuration identical to the last one posted is skipped, without bumping the sequence,
    /// so a pending or running validation of those same bytes still reports.
    /// </summary>
    private void QueueValidation(string configJson)
    {
        if (Volatile.Read(ref _disposed) != 0)
            return; // nothing to report after Dispose
        // The string's UTF-16 bytes, hashed in place (no copy of a large configuration).
        var hash = SHA256.HashData(MemoryMarshal.AsBytes(configJson.AsSpan()));
        if (_lastPostedHash != null && hash.AsSpan().SequenceEqual(_lastPostedHash))
            return;
        _lastPostedHash = hash;
        lock (_validationLock)
        {
            _pending = new PendingValidation(++_validationSeq, configJson);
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
        try
        {
            while (true)
            {
                PendingValidation next;
                lock (_validationLock)
                {
                    if (_pending == null || Volatile.Read(ref _disposed) != 0)
                        return;
                    next = _pending;
                    _pending = null;
                }
                BeforeValidate?.Invoke();
                var warnings = Validate(next);
                if (warnings != null)
                    Report(next.Seq, warnings);
            }
        }
        catch (Exception e)
        {
            LogError($"background validation stopped: {e}");
        }
        finally
        {
            // Whatever ended the loop: a newer job queued meanwhile is not dropped (its hash is
            // stored, so an identical re-send would never queue it again); a new task takes it
            // over, with this task's reference. Otherwise the task goes idle exactly once, and its
            // reference is released so Dispose can free the pool and runtime.
            bool restart;
            lock (_validationLock)
            {
                restart = _pending != null && Volatile.Read(ref _disposed) == 0;
                if (!restart)
                {
                    _pending = null;
                    _validating = false;
                    Monitor.PulseAll(_validationLock);
                    // Inside the lock: once a waiter sees the task idle, its reference is released.
                    Exit();
                }
            }
            if (restart)
                Task.Run(RunValidations);
        }
    }

    /// <summary>The schema errors of the configuration, or null when it is valid or the validation failed.</summary>
    private ValidationWarnings? Validate(PendingValidation job)
    {
        ValidatorInstance? inst = null;
        try
        {
            // The first job compiles the validator module and makes the image, off the update path.
            inst = ValidatorInstance.Spawn(_runtime, ValidatorImage());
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
            LogError($"background validation failed: {e.Message}");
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
                LogError($"validation warning handler threw: {e}");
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

    /// <summary>The default handler: writes the errors to standard error.</summary>
    private static void WriteWarnings(ValidationWarnings warnings) =>
        LogError($"the configuration serving has {warnings.Errors.Count} schema error(s): {warnings}");

    /// <summary>Writes to standard error; never throws (it runs on the validation task).</summary>
    private static void LogError(string message)
    {
        try
        {
            Console.Error.WriteLine($"flagd-evaluator: {message}");
        }
        catch
        {
            // Nothing left to report to.
        }
    }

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

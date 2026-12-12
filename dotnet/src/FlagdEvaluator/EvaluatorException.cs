namespace FlagdEvaluator;

/// <summary>
/// Exception thrown by the flag evaluator for WASM or evaluation errors.
/// </summary>
public class EvaluatorException : Exception
{
    public EvaluatorException(string message) : base(message) { }
    public EvaluatorException(string message, Exception innerException) : base(message, innerException) { }
}

/// <summary>The caller's context is oversized or cannot be serialized: an INVALID_CONTEXT result.</summary>
internal sealed class ContextException : EvaluatorException
{
    public ContextException(string message) : base(message) { }
}

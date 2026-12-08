namespace FlagdEvaluator;

/// <summary>
/// Configuration options for <see cref="FlagEvaluator"/>.
/// </summary>
public sealed class FlagEvaluatorOptions
{
    /// <summary>
    /// Number of WASM instances in the evaluation pool.
    /// Defaults to <see cref="Environment.ProcessorCount"/>.
    /// </summary>
    public int PoolSize { get; set; } = Environment.ProcessorCount;

    /// <summary>
    /// When true, accept invalid flag configurations with warnings instead of rejecting them.
    /// </summary>
    public bool PermissiveValidation { get; set; }

    /// <summary>
    /// Opt-in compile-cache mode. When true, <see cref="FlagEvaluator.UpdateState"/> validates and
    /// parses the configuration once, on a single WASM instance, and the host keeps every targeting
    /// flag as a self-contained payload. WASM instances hold no flag state: each compiles a flag on
    /// its first use and serves later evaluations of it from its own cache. This keeps memory and
    /// update time independent of the pool size. Defaults to false (every instance holds the full
    /// flag state).
    /// </summary>
    public bool UseCompileCache { get; set; }

    /// <summary>
    /// With <see cref="UseCompileCache"/>: the most flags one instance keeps compiled. When an
    /// instance would exceed it, its whole cache is dropped. 0 (the default) means unbounded.
    /// </summary>
    public int CompileCacheLimit { get; set; }

    /// <summary>
    /// Use the binary evaluation result exports when the module has them (default). False forces
    /// the JSON result path; for parity tests and benchmarks.
    /// </summary>
    internal bool UseBinaryResult { get; set; } = true;
}

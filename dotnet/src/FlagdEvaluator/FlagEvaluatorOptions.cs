namespace FlagdEvaluator;

/// <summary>
/// Configuration options for <see cref="FlagEvaluator"/>.
/// </summary>
public sealed class FlagEvaluatorOptions
{
    /// <summary>
    /// WASM instances the pool starts with and never shrinks below. Defaults to 2. They are
    /// spawned eagerly, so the first evaluations never wait for an instantiation.
    /// </summary>
    public int PoolMin { get; set; } = 2;

    /// <summary>
    /// Most WASM instances the pool grows to under sustained contention. Defaults to
    /// <see cref="Environment.ProcessorCount"/>, which honours container CPU limits and the
    /// <c>DOTNET_PROCESSOR_COUNT</c> override; raised to <see cref="PoolMin"/> if lower. The pool
    /// only grows past <see cref="PoolMin"/> under contention and shrinks back after
    /// <see cref="IdleTimeout"/>.
    /// </summary>
    public int PoolMax { get; set; } = Environment.ProcessorCount;

    /// <summary>
    /// How long instances above <see cref="PoolMin"/> may stay unused before they are retired.
    /// Defaults to 60 seconds.
    /// </summary>
    public TimeSpan IdleTimeout { get; set; } = TimeSpan.FromSeconds(60);

    /// <summary>
    /// How configurations are checked against the flag schema. Defaults to
    /// <see cref="FlagdEvaluator.ValidationMode.Strict"/>, or to
    /// <see cref="FlagdEvaluator.ValidationMode.Permissive"/> when only
    /// <see cref="PermissiveValidation"/> is set: a mode set here wins over it.
    /// </summary>
    public ValidationMode ValidationMode
    {
        get => _validationMode ?? (_permissiveValidation ? ValidationMode.Permissive : ValidationMode.Strict);
        set => _validationMode = value;
    }

    private ValidationMode? _validationMode;
    private bool _permissiveValidation;

    /// <summary>
    /// Alias of <see cref="ValidationMode"/> = <see cref="FlagdEvaluator.ValidationMode.Permissive"/>:
    /// true selects it unless <see cref="ValidationMode"/> is set; reads true when it is the mode.
    /// </summary>
    public bool PermissiveValidation
    {
        get => ValidationMode == ValidationMode.Permissive;
        set => _permissiveValidation = value;
    }

    /// <summary>
    /// With <see cref="FlagdEvaluator.ValidationMode.Permissive"/>: called on a background thread
    /// when the background validation of the configuration serving found schema errors. Not
    /// called for a configuration a newer update replaced, nor after <see cref="FlagEvaluator.Dispose"/>.
    /// Defaults to writing the errors to <see cref="Console.Error"/>; an exception it throws is
    /// written there too. A configuration identical to the last one updated is not reported again.
    /// </summary>
    public Action<ValidationWarnings>? ValidationWarningHandler { get; set; }

    /// <summary>
    /// Compile-cache mode. When true (the default), <see cref="FlagEvaluator.UpdateState"/> validates
    /// and parses the configuration once, on a single WASM instance, and the host keeps every
    /// targeting flag as a self-contained payload. WASM instances hold no flag state: each compiles a
    /// flag on its first use and serves later evaluations of it from its own cache. This keeps memory
    /// and update time independent of the pool size. False selects stateful mode: every instance
    /// holds the full flag state.
    /// </summary>
    public bool UseCompileCache { get; set; } = true;

    /// <summary>
    /// With <see cref="UseCompileCache"/>: the most flags one instance keeps compiled. When an
    /// instance would exceed it, its whole cache is dropped. 0 (the default) means unbounded.
    /// </summary>
    public int CompileCacheLimit { get; set; }

    /// <summary>
    /// With <see cref="UseCompileCache"/>: a byte budget for one instance's compile cache, by the
    /// module's estimate of the compiled size (each flag, plus each distinct rule once: flags with
    /// the same rule share it). Before a compile, an instance at the budget drops its whole cache,
    /// so a cache exceeds it by at most one flag's rule. 0 (the default) means unbounded. Applies
    /// alongside <see cref="CompileCacheLimit"/>: either one drops the cache.
    /// </summary>
    public long CompileCacheBytes { get; set; }

    /// <summary>Tests only: never pool the instance that ran setup or an update, only spawned copies.</summary>
    internal bool SpawnedInstancesOnly { get; set; }

    /// <summary>Tests only: the clock of the pool's idle windows, in milliseconds.</summary>
    internal Func<long>? Clock { get; set; }

    /// <summary>Tests only: the grow rule's wait (default <see cref="InstancePool.DefaultGrowAfter"/>).</summary>
    internal TimeSpan? GrowAfter { get; set; }
}

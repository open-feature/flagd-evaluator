namespace FlagdEvaluator;

/// <summary>
/// The bounds of one instance's compile cache: at most <see cref="Flags"/> compiled flags and
/// <see cref="Bytes"/> estimated compiled bytes (0: unbounded). Before a compile, an instance at
/// either bound drops its whole cache.
/// </summary>
internal readonly record struct CacheLimits(int Flags, long Bytes)
{
    /// <summary>Whether a cache of <paramref name="count"/> flags and <paramref name="bytes"/> bytes is at a bound.</summary>
    internal bool Reached(int count, long bytes) =>
        (Flags > 0 && count >= Flags) || (Bytes > 0 && bytes >= Bytes);
}

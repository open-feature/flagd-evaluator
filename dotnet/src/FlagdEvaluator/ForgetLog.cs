namespace FlagdEvaluator;

/// <summary>
/// The evaluator-wide log of compiled-flag hashes no flag uses any more (compile-cache mode,
/// #329, as Go's <c>forgetLog</c>). Entry i is epoch <c>base + i + 1</c>; <see cref="Epoch"/> is the
/// latest. Each instance remembers the epoch it has applied and applies the rest on its next use
/// (<see cref="WasmInstance.TidyCache"/>), so an update never waits for busy instances.
/// </summary>
internal sealed class ForgetLog
{
    /// <summary>An instance that has not looked at the log for this many hashes clears its whole cache.</summary>
    internal const int MaxLength = 1 << 16;

    private readonly object _lock = new();
    private ulong _base;
    private List<ulong> _hashes = new();
    private ulong _epoch;

    /// <summary>The latest epoch, read without the lock.</summary>
    internal ulong Epoch => Volatile.Read(ref _epoch);

    /// <summary>The first epoch the log still holds the hash after (tests).</summary>
    internal ulong Base
    {
        get
        {
            lock (_lock)
                return _base;
        }
    }

    internal void Add(IReadOnlyCollection<ulong> hashes)
    {
        if (hashes.Count == 0)
            return;
        lock (_lock)
        {
            _hashes.AddRange(hashes);
            int over = _hashes.Count - MaxLength;
            if (over > 0)
            {
                int drop = Math.Max(over, MaxLength / 2);
                _hashes = _hashes.GetRange(drop, _hashes.Count - drop);
                _base += (ulong)drop;
            }
            Volatile.Write(ref _epoch, _base + (ulong)_hashes.Count);
        }
    }

    /// <summary>Empties the log: every instance that has not applied all of it clears its whole cache.</summary>
    internal void Reset()
    {
        lock (_lock)
        {
            _base += (ulong)_hashes.Count + 1;
            _hashes = new List<ulong>();
            Volatile.Write(ref _epoch, _base);
        }
    }

    /// <summary>
    /// The hashes logged after epoch <paramref name="from"/> and the latest epoch; <c>All</c> when the
    /// log no longer holds every hash after <paramref name="from"/>.
    /// </summary>
    internal (ulong[] Hashes, ulong Epoch, bool All) Since(ulong from)
    {
        lock (_lock)
        {
            ulong epoch = _base + (ulong)_hashes.Count;
            if (from < _base)
                return (Array.Empty<ulong>(), epoch, true);
            int start = (int)(from - _base);
            return (System.Runtime.InteropServices.CollectionsMarshal.AsSpan(_hashes)[start..].ToArray(), epoch, false);
        }
    }
}

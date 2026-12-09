using System.Collections.Concurrent;
using System.Diagnostics;

namespace FlagdEvaluator;

/// <summary>
/// An elastic set of WASM instances of one generation, each checked out by one thread at a time.
/// Built from two operations: <b>spawn</b> (a copy of the current <see cref="Snapshot"/>) and
/// <b>retire</b> (dispose an instance).
/// <list type="bullet">
/// <item><b>initial</b>: <c>min</c> instances, spawned eagerly.</item>
/// <item><b>grow</b>: a caller that finds no free instance spins briefly, then blocks. If it still
/// has none <see cref="DefaultGrowAfter"/> (50 µs) after it started looking, checked each time it
/// wakes (at least every millisecond), it spawns one for itself while the pool is below
/// <c>max</c>. A single collision is served by the spin; only a caller that had to block and lost
/// again grows the pool.</item>
/// <item><b>shrink</b>: each idle window of <c>idleTimeout</c> records the fewest instances that
/// were free at any take (the low-water mark). That many were not needed during the whole
/// window, so the first return after the window ends retires them, down to <c>min</c>. Checked
/// lazily on return, without a timer thread.</item>
/// <item><b>recycle</b>: an instance whose memory grew past <see cref="RecycleAbovePages"/>
/// (twice the snapshot's pages) is retired when returned instead of pooled.</item>
/// <item><b>update</b>: <see cref="Publish"/> makes a new snapshot current. Free instances of an
/// older generation are retired and replaced right away; checked-out ones are retired when
/// returned. A take never hands out an older generation.</item>
/// <item><b>recovery</b>: the caller retires (<see cref="Retire"/>) an instance that trapped
/// instead of returning it.</item>
/// <item><b>refill</b>: the thread that retires an instance (recycle, update, recovery) spawns
/// replacements from the current snapshot while the pool is below <c>min</c>. Each spawn reserves
/// its slot first, so concurrent retires never take the pool past <c>min</c>. A replacement that
/// fails to spawn gives its slot back; then the next caller that finds the pool below <c>min</c>
/// spawns one.</item>
/// </list>
/// <para>
/// So <see cref="Count"/> stays between <c>min</c> and <c>max</c>, except while a replacement is
/// being spawned and after a replacement failed to spawn.
/// </para>
/// <para>
/// The free path stays one lock-free dequeue and one enqueue (plus the idle counter). Only a
/// thread that finds the pool empty takes the monitor and waits. No lost wake-up: a taker
/// increments <see cref="_waiters"/> under the monitor and re-checks the queue and the size before
/// waiting; a returner (or a retire, which frees a slot) changes them first and then reads
/// <see cref="_waiters"/>. Both are full fences, so either the taker sees the change or the
/// returner sees the waiter and pulses, which it can only do once the taker is inside
/// Monitor.Wait.
/// </para>
/// </summary>
internal sealed class InstancePool : IDisposable
{
    internal static readonly TimeSpan DefaultGrowAfter = TimeSpan.FromTicks(500); // 50 µs

    private readonly ConcurrentQueue<WasmInstance> _free = new();
    private readonly object _gate = new();
    private int _waiters;

    private readonly Func<Snapshot, WasmInstance> _spawn;
    private readonly int _min;
    private readonly int _max;
    private readonly long _idleTimeoutMs;
    private readonly long _growAfterTicks;
    private readonly Func<long>? _clock;

    private volatile Snapshot _current;
    private long _recycleAbovePages;

    private int _size;     // live instances: free + checked out (+ slots reserved for a spawn)
    private int _idle;     // instances in _free (never below the queue's count)
    private int _lowWater; // fewest free instances seen by a take in the current idle window
    private long _windowStart;
    private int _peak;
    private int _disposed;

    /// <param name="snapshot">The current generation.</param>
    /// <param name="spawn">Spawns an instance from a snapshot.</param>
    /// <param name="first">An instance of <paramref name="snapshot"/>'s generation to pool instead of one spawn (the one the snapshot was taken from).</param>
    /// <param name="growAfter">The grow rule's wait; tests only.</param>
    /// <param name="clock">Milliseconds for the idle window; tests only (default <see cref="Environment.TickCount64"/>).</param>
    internal InstancePool(Snapshot snapshot, Func<Snapshot, WasmInstance> spawn, int min, int max,
        TimeSpan idleTimeout, WasmInstance? first = null, TimeSpan? growAfter = null, Func<long>? clock = null)
    {
        _spawn = spawn;
        _min = Math.Max(1, min);
        _max = Math.Max(_min, max);
        _idleTimeoutMs = Math.Max(0, (long)idleTimeout.TotalMilliseconds);
        _growAfterTicks = (long)((growAfter ?? DefaultGrowAfter).TotalSeconds * Stopwatch.Frequency);
        _clock = clock;
        _current = snapshot;
        _recycleAbovePages = 2 * snapshot.Pages;
        _windowStart = Now();
        try
        {
            if (first != null)
            {
                _size = 1;
                Enqueue(first);
            }
            while (_size < _min)
            {
                _size++;
                Enqueue(_spawn(snapshot));
            }
        }
        catch
        {
            Dispose();
            throw;
        }
        _peak = _size;
        _lowWater = _idle;
    }

    /// <summary>The current generation's snapshot.</summary>
    internal Snapshot Current => _current;

    /// <summary>
    /// Live instances, free and checked out: between <c>min</c> and <c>max</c>, except while a
    /// replacement is being spawned and after a replacement failed to spawn.
    /// </summary>
    internal int Count => Volatile.Read(ref _size);

    /// <summary>The most live instances there ever were.</summary>
    internal int Peak => Volatile.Read(ref _peak);

    internal int Min => _min;
    internal int Max => _max;

    /// <summary>
    /// An instance whose memory has more pages than this is retired on return. Twice the
    /// snapshot's pages; compile-cache mode raises it (see <c>FlagEvaluator.CompileCache.cs</c>).
    /// </summary>
    internal long RecycleAbovePages
    {
        get => Volatile.Read(ref _recycleAbovePages);
        set => Volatile.Write(ref _recycleAbovePages, value);
    }

    private long Now() => _clock?.Invoke() ?? Environment.TickCount64;

    /// <summary>Takes an instance of the current generation, waiting or spawning as needed.</summary>
    internal WasmInstance Take()
    {
        // Below min (a replacement failed to spawn): the next caller spawns one.
        if (Volatile.Read(ref _size) < _min && TryReserve(_min))
            return SpawnReserved();
        if (TryDequeue(out var inst))
            return inst ?? SpawnReserved();
        return TakeSlow();
    }

    /// <summary>
    /// Dequeues a free instance. One of an older generation is retired and its slot kept for a
    /// spawn: then <paramref name="inst"/> is null and the caller spawns (outside the monitor).
    /// </summary>
    private bool TryDequeue(out WasmInstance? inst)
    {
        if (!_free.TryDequeue(out inst))
            return false;
        int idle = Interlocked.Decrement(ref _idle);
        int low = Volatile.Read(ref _lowWater);
        if (idle < low)
            Interlocked.CompareExchange(ref _lowWater, idle, low);
        if (inst.Generation != _current.Generation)
        {
            inst.Dispose();
            inst = null;
        }
        return true;
    }

    private WasmInstance TakeSlow()
    {
        ThrowIfDisposed();
        Volatile.Write(ref _lowWater, 0);
        long start = Stopwatch.GetTimestamp();
        var spinner = new SpinWait();
        // Instances are held only for one evaluation: a short spin usually finds one.
        while (!spinner.NextSpinWillYield)
        {
            spinner.SpinOnce();
            if (TryDequeue(out var spun))
                return spun ?? SpawnReserved();
        }

        lock (_gate)
        {
            Interlocked.Increment(ref _waiters);
            try
            {
                while (true)
                {
                    if (TryDequeue(out var inst))
                    {
                        if (inst != null)
                            return inst;
                        break;
                    }
                    ThrowIfDisposed();
                    if (TryReserve(_min))
                        break;
                    if (Stopwatch.GetTimestamp() - start >= _growAfterTicks)
                    {
                        if (TryReserve(_max))
                            break;
                        Monitor.Wait(_gate);
                    }
                    else
                    {
                        Monitor.Wait(_gate, 1);
                    }
                }
            }
            finally
            {
                Interlocked.Decrement(ref _waiters);
            }
        }
        return SpawnReserved();
    }

    /// <summary>
    /// Returns an instance. It is retired instead when it belongs to an older generation, its
    /// memory grew past <see cref="RecycleAbovePages"/>, or the pool is disposed.
    /// </summary>
    internal void Return(WasmInstance inst)
    {
        if (Volatile.Read(ref _disposed) != 0
            || inst.Generation != _current.Generation
            || inst.MemoryPages > RecycleAbovePages)
        {
            Retire(inst);
            return;
        }
        Enqueue(inst);
        MaybeShrink();
    }

    /// <summary>
    /// Retires a checked-out instance (it trapped, or is no longer wanted), frees its slot and
    /// refills the pool to <c>min</c> on this thread.
    /// </summary>
    internal void Retire(WasmInstance inst)
    {
        inst.Dispose();
        ReleaseSlot();
        Refill();
    }

    /// <summary>
    /// Spawns from the current snapshot while the pool is below <c>min</c>. A failed spawn gives
    /// its slot back and is left to the next <see cref="Take"/>.
    /// </summary>
    private void Refill()
    {
        while (Volatile.Read(ref _disposed) == 0 && TryReserve(_min))
        {
            var snapshot = _current;
            WasmInstance fresh;
            try
            {
                fresh = _spawn(snapshot);
            }
            catch
            {
                ReleaseSlot();
                return;
            }
            if (Volatile.Read(ref _disposed) != 0 || fresh.Generation != _current.Generation)
            {
                // Disposed meanwhile, or an update published while it spawned: drop it; the loop
                // spawns again from the new snapshot.
                fresh.Dispose();
                ReleaseSlot();
                continue;
            }
            Enqueue(fresh);
        }
    }

    /// <summary>
    /// Makes <paramref name="snapshot"/> the current generation. Free instances of older
    /// generations are retired and their slots refilled, with <paramref name="loader"/> (the
    /// instance the snapshot was taken from) first, then with spawns. A loader that finds no slot
    /// joins the pool if it is below max, and is retired otherwise.
    /// </summary>
    internal void Publish(Snapshot snapshot, WasmInstance? loader)
    {
        _current = snapshot;
        RecycleAbovePages = 2 * snapshot.Pages;

        int stale = 0;
        var keep = new List<WasmInstance>();
        for (int n = Volatile.Read(ref _idle); n > 0 && _free.TryDequeue(out var inst); n--)
        {
            Interlocked.Decrement(ref _idle);
            if (inst.Generation != snapshot.Generation)
            {
                inst.Dispose();
                stale++; // the slot stays counted until refilled
            }
            else
            {
                keep.Add(inst);
            }
        }
        foreach (var inst in keep)
            Enqueue(inst);

        for (int i = 0; i < stale; i++)
        {
            WasmInstance fresh;
            if (loader != null)
            {
                fresh = loader;
                loader = null;
            }
            else
            {
                try
                {
                    fresh = _spawn(snapshot);
                }
                catch
                {
                    for (; i < stale; i++)
                        ReleaseSlot();
                    throw;
                }
            }
            Enqueue(fresh);
        }

        if (loader != null)
        {
            if (TryReserve(_max))
                Enqueue(loader);
            else
                loader.Dispose();
        }
    }

    /// <summary>Diagnostics: takes every free instance (hand each back with <see cref="Return"/>).</summary>
    internal List<WasmInstance> TakeAllFree()
    {
        var all = new List<WasmInstance>();
        while (TryDequeue(out var inst))
            all.Add(inst ?? SpawnReserved());
        return all;
    }

    private void Enqueue(WasmInstance inst)
    {
        Interlocked.Increment(ref _idle);
        _free.Enqueue(inst);
        PulseIfWaiting();
    }

    private void ReleaseSlot()
    {
        Interlocked.Decrement(ref _size);
        PulseIfWaiting();
    }

    private void PulseIfWaiting()
    {
        if (Volatile.Read(ref _waiters) > 0)
        {
            lock (_gate)
            {
                Monitor.Pulse(_gate);
            }
        }
    }

    /// <summary>Reserves a slot for a spawn if the pool has fewer than <paramref name="limit"/> instances.</summary>
    private bool TryReserve(int limit)
    {
        while (true)
        {
            int size = Volatile.Read(ref _size);
            if (size >= limit)
                return false;
            if (Interlocked.CompareExchange(ref _size, size + 1, size) == size)
            {
                int peak;
                while ((peak = Volatile.Read(ref _peak)) < size + 1
                       && Interlocked.CompareExchange(ref _peak, size + 1, peak) != peak) { }
                return true;
            }
        }
    }

    private WasmInstance SpawnReserved()
    {
        try
        {
            return _spawn(_current);
        }
        catch
        {
            ReleaseSlot();
            throw;
        }
    }

    /// <summary>
    /// At the end of an idle window, retires the instances that stayed free through all of it
    /// (the low-water mark), down to min, and starts the next window.
    /// </summary>
    private void MaybeShrink()
    {
        long now = Now();
        long start = Volatile.Read(ref _windowStart);
        if (now - start < _idleTimeoutMs)
            return;
        if (Interlocked.CompareExchange(ref _windowStart, now, start) != start)
            return;
        int excess = Math.Min(Volatile.Read(ref _lowWater), Volatile.Read(ref _size) - _min);
        for (int i = 0; i < excess && _free.TryDequeue(out var inst); i++)
        {
            Interlocked.Decrement(ref _idle);
            Retire(inst); // never below min: no refill
        }
        Volatile.Write(ref _lowWater, Volatile.Read(ref _idle));
    }

    private void ThrowIfDisposed()
    {
        if (Volatile.Read(ref _disposed) != 0)
            throw new ObjectDisposedException(nameof(FlagEvaluator));
    }

    /// <summary>
    /// Retires every free instance, and checked-out ones as they are returned, waiting up to 5 s
    /// for them.
    /// </summary>
    public void Dispose()
    {
        if (Interlocked.Exchange(ref _disposed, 1) != 0)
            return;
        lock (_gate)
        {
            Monitor.PulseAll(_gate);
        }
        long deadline = Environment.TickCount64 + 5000;
        while (true)
        {
            while (_free.TryDequeue(out var inst))
            {
                Interlocked.Decrement(ref _idle);
                Retire(inst);
            }
            if (Volatile.Read(ref _size) <= 0 || Environment.TickCount64 > deadline)
                return;
            Thread.Sleep(1);
        }
    }
}

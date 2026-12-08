using System.Collections.Concurrent;

namespace FlagdEvaluator;

/// <summary>
/// A fixed set of WASM instances, each checked out by one thread at a time.
/// <para>
/// Replaces <c>BlockingCollection</c>, whose Take/Add go through a SemaphoreSlim (a lock) even when
/// an instance is free: here the free path is one lock-free dequeue and one enqueue. Only a thread
/// that finds the pool empty takes the monitor and waits.
/// </para>
/// <para>
/// No lost wake-up: a taker increments <see cref="_waiters"/> under the monitor and re-checks the
/// queue before waiting; a returner enqueues and then reads <see cref="_waiters"/>. Both are full
/// fences, so either the taker sees the instance or the returner sees the waiter. The returner then
/// takes the monitor to pulse, which it can only do once the taker is inside Monitor.Wait.
/// </para>
/// </summary>
internal sealed class InstancePool
{
    private readonly ConcurrentQueue<WasmInstance> _free = new();
    private readonly object _gate = new();
    private int _waiters;

    internal void Return(WasmInstance instance)
    {
        _free.Enqueue(instance);
        if (Volatile.Read(ref _waiters) > 0)
        {
            lock (_gate)
            {
                Monitor.Pulse(_gate);
            }
        }
    }

    internal WasmInstance Take()
    {
        if (_free.TryDequeue(out var instance))
            return instance;
        return TakeSlow();
    }

    private WasmInstance TakeSlow()
    {
        var spinner = new SpinWait();
        while (true)
        {
            // Instances are held only for one evaluation: a short spin usually finds one.
            if (!spinner.NextSpinWillYield)
            {
                spinner.SpinOnce();
                if (_free.TryDequeue(out var spun))
                    return spun;
                continue;
            }

            lock (_gate)
            {
                Interlocked.Increment(ref _waiters);
                try
                {
                    while (true)
                    {
                        if (_free.TryDequeue(out var instance))
                            return instance;
                        Monitor.Wait(_gate);
                    }
                }
                finally
                {
                    Interlocked.Decrement(ref _waiters);
                }
            }
        }
    }

    /// <summary>Takes an instance, waiting at most <paramref name="timeout"/>.</summary>
    internal bool TryTake(out WasmInstance instance, TimeSpan timeout)
    {
        if (_free.TryDequeue(out instance!))
            return true;
        var deadline = DateTime.UtcNow + timeout;
        lock (_gate)
        {
            Interlocked.Increment(ref _waiters);
            try
            {
                while (true)
                {
                    if (_free.TryDequeue(out instance!))
                        return true;
                    var left = deadline - DateTime.UtcNow;
                    if (left <= TimeSpan.Zero)
                        return false;
                    Monitor.Wait(_gate, left);
                }
            }
            finally
            {
                Interlocked.Decrement(ref _waiters);
            }
        }
    }
}

package dev.openfeature.flagd.evaluator;

import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.locks.Condition;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.LongSupplier;

/**
 * An elastic, blocking last-in-first-out pool of WASM instances, built from two operations:
 * {@link Lifecycle#spawn() spawn} (create an instance at the current generation) and
 * {@link Lifecycle#retire(Object) retire} (close and drop one).
 *
 * <ul>
 *   <li><b>Initial:</b> {@code min} instances, spawned eagerly by {@link #fill()}.
 *   <li><b>Grow:</b> a caller that finds no free instance waits; if it has waited
 *       {@code growAfter} (default 50 µs) and still none is free while fewer than {@code max}
 *       instances exist, it spawns one for itself. A single collision costs about one evaluation
 *       (under 1 µs), so only sustained contention grows the pool. Below {@code min} (a
 *       replacement spawn failed) a caller spawns at once.
 *   <li><b>Shrink:</b> on every take and return, free instances idle longer than
 *       {@code idleTimeout} are retired, oldest first, down to {@code min}. No background thread.
 *   <li><b>Recycle and update:</b> an instance that is no longer {@link Lifecycle#reusable
 *       reusable} (an older generation, or memory grown too far) is retired when it is returned,
 *       and when it is found free after an update.
 *   <li><b>Recovery:</b> an instance that trapped is {@link #retire(Object) retired} by its caller
 *       instead of being returned.
 *   <li><b>Refill:</b> whichever thread retires an instance and leaves fewer than {@code min}
 *       spawns the replacements before it returns, from the current generation; after an update
 *       the updater does. A replacement that fails to spawn gives its slot back, and the next
 *       caller that finds the pool below {@code min} spawns one.
 * </ul>
 *
 * <p>So {@link #size()} stays between {@code min} and {@code max}, except while a replacement
 * is being spawned and after a replacement failed to spawn.
 *
 * <p>Last-in-first-out: a thread that evaluates repeatedly keeps getting the same instance back,
 * with its native code and linear memory still hot in the CPU caches. With the Redline backend each
 * instance maps its own copy of the compiled native code, so rotating through instances costs far
 * more than the pool itself.
 *
 * <p>Spawning and retiring happen outside the lock. All methods are thread-safe.
 */
final class InstancePool<T> {

    /** Creates, checks and closes the pooled instances. */
    interface Lifecycle<T> {
        /** Creates an instance at the current generation. */
        T spawn();

        /** Whether a free instance may serve again (current generation, memory not oversized). */
        boolean reusable(T item);

        /** Closes an instance. */
        void retire(T item);
    }

    /** Default wait before a caller grows the pool: sustained contention, not one collision. */
    static final long DEFAULT_GROW_AFTER_NANOS = TimeUnit.MICROSECONDS.toNanos(50);

    private final Lifecycle<T> lifecycle;
    private final int min;
    private final int max;
    private final long idleTimeoutNanos;
    private final long growAfterNanos;
    private final LongSupplier clock;

    // Free instances, oldest at index 0, most recently returned at the top; and when each was
    // returned (clock nanos).
    private final Object[] free;
    private final long[] freeSince;
    private int freeCount;
    /** Live instances: free, checked out, or being spawned. */
    private int size;
    private boolean closed;

    private final ReentrantLock lock = new ReentrantLock();
    private final Condition available = lock.newCondition();

    InstancePool(Lifecycle<T> lifecycle, int min, int max, long idleTimeoutNanos) {
        this(lifecycle, min, max, idleTimeoutNanos, DEFAULT_GROW_AFTER_NANOS, System::nanoTime);
    }

    InstancePool(Lifecycle<T> lifecycle, int min, int max, long idleTimeoutNanos, long growAfterNanos,
                 LongSupplier clock) {
        if (min < 1) {
            throw new IllegalArgumentException("poolMin must be >= 1, got " + min);
        }
        if (max < min) {
            throw new IllegalArgumentException("poolMax must be >= poolMin (" + min + "), got " + max);
        }
        if (idleTimeoutNanos < 0) {
            throw new IllegalArgumentException("idleTimeout must not be negative");
        }
        this.lifecycle = lifecycle;
        this.min = min;
        this.max = max;
        this.idleTimeoutNanos = idleTimeoutNanos;
        this.growAfterNanos = growAfterNanos;
        this.clock = clock;
        this.free = new Object[max];
        this.freeSince = new long[max];
    }

    /**
     * Spawns instances until {@code min} exist; throws when a spawn fails. Each spawn reserves its
     * slot under the lock first, so concurrent fills never pass {@code min}.
     */
    void fill() {
        while (true) {
            lock.lock();
            try {
                if (closed || size >= min) {
                    return;
                }
                size++;
            } finally {
                lock.unlock();
            }
            T item = spawnReserved();
            // A spawn that raced with an update comes out stale: it is retired, and the loop
            // spawns again from the new generation.
            putInternal(item);
        }
    }

    /** {@link #fill()} after a retirement; a failed spawn is left to the next demand. */
    private void refill() {
        try {
            fill();
        } catch (RuntimeException e) {
            // The slot is given back; the next take() below min spawns, where a persistent
            // failure surfaces.
        }
    }

    /**
     * Takes the most recently returned instance; waits while none is free and the pool is at its
     * maximum, and spawns one when the pool is below its minimum or the wait lasted
     * {@code growAfter} while below its maximum.
     */
    @SuppressWarnings("unchecked")
    T take() throws InterruptedException {
        List<T> retired = null;
        boolean spawn = false;
        T item = null;
        lock.lockInterruptibly();
        try {
            long waitedSince = -1;
            while (true) {
                if (closed) {
                    throw new IllegalStateException("Instance pool is closed");
                }
                retired = evictIdle(retired);
                while (freeCount > 0) {
                    T candidate = (T) free[--freeCount];
                    free[freeCount] = null;
                    if (lifecycle.reusable(candidate)) {
                        item = candidate;
                        break;
                    }
                    size--;
                    retired = add(retired, candidate);
                }
                if (item != null) {
                    break;
                }
                if (size < min
                        || (size < max && waitedSince >= 0 && clock.getAsLong() - waitedSince >= growAfterNanos)) {
                    size++;
                    spawn = true;
                    break;
                }
                if (waitedSince < 0) {
                    waitedSince = clock.getAsLong();
                }
                if (size < max) {
                    available.awaitNanos(growAfterNanos);
                } else {
                    available.await();
                }
            }
        } finally {
            lock.unlock();
            retireAll(retired);
        }
        if (spawn) {
            return spawnReserved();
        }
        if (retired != null) {
            refill();
        }
        return item;
    }

    /**
     * Adds an instance created outside the pool (the instance that loaded a new generation); it is
     * retired instead when the pool is full or the instance is not reusable.
     */
    void adopt(T item) {
        boolean full;
        lock.lock();
        try {
            full = size >= max;
            if (!full) {
                size++;
            }
        } finally {
            lock.unlock();
        }
        if (full) {
            lifecycle.retire(item);
        } else {
            put(item);
        }
    }

    /**
     * Returns an instance; it is retired instead when it is no longer reusable, and the pool is
     * refilled to {@code min} on this thread.
     */
    void put(T item) {
        if (putInternal(item)) {
            refill();
        }
    }

    /** {@link #put(Object)} without the refill; whether an instance was retired. */
    private boolean putInternal(T item) {
        List<T> retired = null;
        lock.lock();
        try {
            if (closed || !lifecycle.reusable(item)) {
                size--;
                retired = add(retired, item);
                available.signal(); // a waiter may now spawn below min or max
            } else {
                free[freeCount] = item;
                freeSince[freeCount] = clock.getAsLong();
                freeCount++;
                available.signal();
            }
            retired = evictIdle(retired);
        } finally {
            lock.unlock();
            retireAll(retired);
        }
        return retired != null;
    }

    /**
     * Retires an instance that must not serve again (it trapped) and refills the pool to
     * {@code min} on this thread.
     */
    void retire(T item) {
        lock.lock();
        try {
            size--;
            available.signal();
        } finally {
            lock.unlock();
        }
        lifecycle.retire(item);
        refill();
    }

    /**
     * Retires every free instance that is no longer reusable (called after an update). It does
     * not refill: the updater adopts its loader instance and then calls {@link #fill()}.
     */
    @SuppressWarnings("unchecked")
    void retireStale() {
        List<T> retired = null;
        lock.lock();
        try {
            int kept = 0;
            for (int i = 0; i < freeCount; i++) {
                T candidate = (T) free[i];
                if (lifecycle.reusable(candidate)) {
                    free[kept] = candidate;
                    freeSince[kept] = freeSince[i];
                    kept++;
                } else {
                    size--;
                    retired = add(retired, candidate);
                }
            }
            for (int i = kept; i < freeCount; i++) {
                free[i] = null;
            }
            freeCount = kept;
            available.signalAll();
        } finally {
            lock.unlock();
            retireAll(retired);
        }
    }

    /**
     * Takes every live instance, waiting until all are free (diagnostics; blocks evaluations).
     * Give them back with {@link #putAll(List)}.
     */
    @SuppressWarnings("unchecked")
    List<T> drain() throws InterruptedException {
        List<T> retired = null;
        List<T> all = new ArrayList<>();
        lock.lockInterruptibly();
        try {
            while (freeCount < size) {
                available.await();
            }
            for (int i = freeCount - 1; i >= 0; i--) {
                T candidate = (T) free[i];
                free[i] = null;
                if (lifecycle.reusable(candidate)) {
                    all.add(candidate);
                } else {
                    size--;
                    retired = add(retired, candidate);
                }
            }
            freeCount = 0;
        } finally {
            lock.unlock();
            retireAll(retired);
        }
        if (retired != null) {
            refill();
        }
        return all;
    }

    /** Returns instances taken with {@link #drain()}. */
    void putAll(List<T> items) {
        for (T item : items) {
            put(item);
        }
    }

    /**
     * Number of live instances: free, checked out, or being spawned. Between {@code min} and
     * {@code max}, except while a replacement is being spawned and after one failed to spawn.
     */
    int size() {
        lock.lock();
        try {
            return size;
        } finally {
            lock.unlock();
        }
    }

    /** Number of free instances. */
    int freeCount() {
        lock.lock();
        try {
            return freeCount;
        } finally {
            lock.unlock();
        }
    }

    int min() {
        return min;
    }

    int max() {
        return max;
    }

    /** Retires the free instances; checked-out ones are retired when they are returned. */
    @SuppressWarnings("unchecked")
    void close() {
        List<T> retired = null;
        lock.lock();
        try {
            closed = true;
            for (int i = 0; i < freeCount; i++) {
                retired = add(retired, (T) free[i]);
                free[i] = null;
            }
            size -= freeCount;
            freeCount = 0;
            available.signalAll();
        } finally {
            lock.unlock();
            retireAll(retired);
        }
    }

    /** Spawns into a slot already counted in {@code size}; gives the slot back on failure. */
    private T spawnReserved() {
        try {
            return lifecycle.spawn();
        } catch (RuntimeException | Error e) {
            lock.lock();
            try {
                size--;
                available.signal();
            } finally {
                lock.unlock();
            }
            throw e;
        }
    }

    /** Removes free instances idle past the timeout, oldest first, down to {@code min}. Lock held. */
    @SuppressWarnings("unchecked")
    private List<T> evictIdle(List<T> retired) {
        if (freeCount == 0 || size <= min) {
            return retired;
        }
        long now = clock.getAsLong();
        int evict = 0;
        while (evict < freeCount && size - evict > min && now - freeSince[evict] > idleTimeoutNanos) {
            retired = add(retired, (T) free[evict]);
            evict++;
        }
        if (evict > 0) {
            System.arraycopy(free, evict, free, 0, freeCount - evict);
            System.arraycopy(freeSince, evict, freeSince, 0, freeCount - evict);
            for (int i = freeCount - evict; i < freeCount; i++) {
                free[i] = null;
            }
            freeCount -= evict;
            size -= evict;
        }
        return retired;
    }

    private static <T> List<T> add(List<T> list, T item) {
        if (list == null) {
            list = new ArrayList<>(2);
        }
        list.add(item);
        return list;
    }

    private void retireAll(List<T> retired) {
        if (retired != null) {
            for (T item : retired) {
                lifecycle.retire(item);
            }
        }
    }
}

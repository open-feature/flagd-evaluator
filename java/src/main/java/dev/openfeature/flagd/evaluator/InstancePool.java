package dev.openfeature.flagd.evaluator;

import java.util.ArrayDeque;
import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLongArray;
import java.util.concurrent.atomic.AtomicReferenceArray;
import java.util.concurrent.locks.Condition;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.LongSupplier;

/**
 * An elastic, blocking pool of WASM instances with per-thread affinity, built from two operations:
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
 *   <li><b>Shrink:</b> on a take or return once a free instance may have expired, free instances
 *       idle longer than {@code idleTimeout} are retired, oldest first, down to {@code min}. No
 *       background thread.
 *   <li><b>Recycle and update:</b> an instance that is no longer {@link Lifecycle#reusable
 *       reusable} (an older generation, trapped, or memory grown too far) is retired when it is
 *       returned, and one of an older generation also when it is found free after an update.
 *   <li><b>Recovery:</b> an instance that trapped is {@link #retire(Object) retired} by its caller
 *       instead of being returned.
 *   <li><b>Refill:</b> whichever thread retires an instance and leaves fewer than {@code min}
 *       spawns the replacements before it returns, from the current generation; after an update
 *       the updater does. A replacement that fails to spawn gives its slot back, and the next
 *       caller that finds the pool below {@code min} spawns one.
 * </ul>
 *
 * <p>So {@link #size()} stays between {@code min} and {@code max}, except while a replacement
 * is being spawned, after a replacement failed to spawn, and between an update's
 * {@link #retireStale()} and its {@link #fill()}.
 *
 * <p><b>Fast path without a lock.</b> Free instances sit in {@code max} slots, each on its own
 * cache line; a take claims one with a compare-and-set, a return publishes the instance in an
 * empty slot with one. Each thread remembers the slot it
 * last used and tries it first, so a thread that evaluates repeatedly usually gets back the
 * instance it returned (unless another thread used that slot meanwhile), with its native code and
 * linear memory still hot in the CPU caches, and threads with their own instances share no
 * written cache line. (With the Redline backend each instance maps its own copy of the compiled
 * native code, so rotating through instances costs far more than the pool itself.) A single lock
 * was the old design: under 16 threads its convoy cost more than the evaluations it guarded
 * (#321).
 *
 * <p><b>Idle stamps only above the minimum.</b> Only instances beyond {@code min} are ever
 * retired for idleness, so while the pool holds at most {@code min} instances, takes and returns
 * read no clock (#386): a return then publishes its instance without a stamp. Above the minimum a
 * return reserves the slot, stamps the time and then publishes. The time the pool last grew past
 * the minimum ({@code grownAt}) is the floor of every stamp: idle time counts from
 * {@code max(stamp, grownAt)}. An instance that was free before the pool grew counts as idle
 * only from the growth, so it is never evicted early; it can stay one idle timeout past the
 * growth, however long it was free before.
 *
 * <p><b>Slow path under the lock.</b> A take that finds no free slot announces itself in
 * {@code waiters}, scans again and waits; while anyone waits, returns go to a handoff queue under
 * the lock, and the waiters are signalled. The queue is not served in order: a newcomer that
 * misses the slots can take from it before a signalled waiter wakes, and a waiter that keeps
 * missing out grows the pool once it has waited {@code growAfter}. No lost wake-up: a taker
 * announces itself and then scans, a returner publishes the instance and then reads
 * {@code waiters}; one of them sees the other.
 *
 * <p><b>Who checks what.</b> {@link Lifecycle#reusable} reads state that a call on the instance
 * changes (its trap flag, its memory size), so only the instance's owner calls it: a returner
 * before it publishes the instance, a taker after it claimed one. After publishing, the returner
 * re-checks only what another thread changes, {@link Lifecycle#current} and {@code closed}; the
 * updater publishes the generation and then scans the slots with {@link Lifecycle#current}
 * ({@link #retireStale()}), and {@link #close()} sets {@code closed} and then scans. Whichever of
 * the two finds the instance stale takes it back and retires it.
 *
 * <p>Spawning and retiring happen outside the lock. All methods are thread-safe.
 */
final class InstancePool<T> {

    /** Creates, checks and closes the pooled instances. */
    interface Lifecycle<T> {
        /** Creates an instance at the current generation. */
        T spawn();

        /**
         * Whether an instance may serve again (current generation, not trapped, memory not
         * oversized). Called only by the instance's owner: no call runs on it meanwhile.
         */
        boolean reusable(T item);

        /**
         * Whether an instance is of the current generation. Called on instances that another
         * thread may be using: it must read only what is safe to read concurrently.
         */
        boolean current(T item);

        /** Closes an instance. */
        void retire(T item);
    }

    /** Default wait before a caller grows the pool: sustained contention, not one collision. */
    static final long DEFAULT_GROW_AFTER_NANOS = TimeUnit.MICROSECONDS.toNanos(50);

    // Slot i lives at index i * stride: 64 bytes apart, so threads on their own slots never write
    // the same cache line.
    private static final int REF_STRIDE = 16;
    private static final int LONG_STRIDE = 8;

    /** A slot held by a returner between reserving it and publishing its instance. */
    private static final Object RESERVED = new Object();

    /**
     * Scans of all slots before {@link #offer} gives up. One scan always finds an empty slot
     * unless others move instances at the same moment; giving up means the invariant broke.
     */
    private static final int OFFER_SCANS = 1024;

    private final Lifecycle<T> lifecycle;
    private final int min;
    private final int max;
    private final long idleTimeoutNanos;
    private final long growAfterNanos;
    private final LongSupplier clock;

    /** Free instances: one slot per possible instance; null when empty, or {@link #RESERVED}. */
    private final AtomicReferenceArray<Object> slots;
    /**
     * When the instance in each slot was returned (clock nanos); written by the slot's reserver,
     * and only above the minimum: read it through {@link #stampAt}.
     */
    private final AtomicLongArray since;
    /**
     * When {@code size} last went above {@code min} (clock nanos); written under the lock. The
     * floor of every stamp (see {@link #stampAt}).
     */
    private volatile long grownAt;
    /** The slot each thread last took from or returned to. */
    private final ThreadLocal<int[]> hint;
    /** Spreads the threads' first slots. */
    private final AtomicInteger nextHint = new AtomicInteger();

    /**
     * When to look for expired free instances: the earliest expiry among the free instances at
     * the last sweep. An instance returned while a sweep ran may expire before it; it is then
     * evicted at a later sweep, at most one idle timeout late.
     */
    private volatile long nextSweep;

    // Written under the lock; read without it on the fast path.
    /** Live instances: free, checked out, or being spawned. */
    private volatile int size;
    /** Takers in the slow path (and a drainer): while any, returns go to {@link #handoff}. */
    private volatile int waiters;
    private volatile boolean closed;

    // Under the lock.
    /** Returned instances for the blocked takers (or the drainer). */
    private final ArrayDeque<T> handoff = new ArrayDeque<>();
    private boolean draining;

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
        this.slots = new AtomicReferenceArray<>(max * REF_STRIDE);
        this.since = new AtomicLongArray(max * LONG_STRIDE);
        // Round-robin first slots (Thread.threadId() is not in the Java 11 target, and getId()
        // is deprecated); afterwards each thread follows its own instance.
        this.hint = ThreadLocal.withInitial(() -> new int[] {Math.floorMod(nextHint.getAndIncrement(), max)});
        long now = clock.getAsLong();
        // Stamps come from the clock, whose origin is arbitrary: start every slot at now, so an
        // unstamped slot never looks younger than the floor.
        for (int i = 0; i < max; i++) {
            since.setOpaque(i * LONG_STRIDE, now);
        }
        this.grownAt = now;
        this.nextSweep = now + idleTimeoutNanos;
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
        // Deliberately not Error (out of memory, stack overflow): spawnReserved gives the spawn's
        // slot back, but a caller that already holds an instance (takeSlow) then throws without
        // returning it, so that one stays counted in size and is never closed. Catching Error
        // here would keep the books straight but swallow a failure the process is unlikely to
        // survive; one stranded instance is the lesser cost.
    }

    /**
     * Takes a free instance, preferring the one this thread returned last; waits while none is
     * free and the pool is at its maximum, and spawns one when the pool is below its minimum or
     * the wait lasted {@code growAfter} while below its maximum.
     */
    T take() throws InterruptedException {
        if (Thread.interrupted()) {
            throw new InterruptedException();
        }
        if (closed) {
            throw new IllegalStateException("Instance pool is closed");
        }
        if (size > min) {
            sweepIfDue(clock.getAsLong());
        }
        while (true) {
            T item = poll();
            if (item == null) {
                return takeSlow();
            }
            if (lifecycle.reusable(item)) { // claimed: this thread owns it
                return item;
            }
            retire(item);
        }
    }

    /** {@link #take()} when no slot holds a free instance: under the lock, as a waiter. */
    private T takeSlow() throws InterruptedException {
        List<T> retired = null;
        try {
            boolean spawn = false;
            T item = null;
            lock.lockInterruptibly();
            // Announced before the scans below: a return after them sees the waiter.
            waiters++;
            try {
                long waitedSince = -1;
                while (true) {
                    if (closed) {
                        throw new IllegalStateException("Instance pool is closed");
                    }
                    retired = evictIdle(retired, clock.getAsLong());
                    if (!draining) {
                        while (item == null) {
                            T candidate = handoff.poll();
                            if (candidate == null) {
                                candidate = poll();
                            }
                            if (candidate == null) {
                                break;
                            }
                            if (lifecycle.reusable(candidate)) {
                                item = candidate;
                            } else {
                                size--;
                                retired = add(retired, candidate);
                            }
                        }
                        if (item != null) {
                            break;
                        }
                        if (size < min
                                || (size < max && waitedSince >= 0
                                        && clock.getAsLong() - waitedSince >= growAfterNanos)) {
                            grow();
                            spawn = true;
                            break;
                        }
                    }
                    if (waitedSince < 0) {
                        waitedSince = clock.getAsLong();
                    }
                    if (size < max && !draining) {
                        available.awaitNanos(growAfterNanos);
                    } else {
                        available.await();
                    }
                }
            } finally {
                retired = leaveWaiting(retired);
                lock.unlock();
                retireAll(retired);
            }
            return spawn ? spawnReserved() : item;
        } finally {
            // Also when the spawn or the wait failed: retirements are refilled before returning.
            if (retired != null) {
                refill();
            }
        }
    }

    /**
     * Ends a wait (lock held): the last waiter out moves what is left in the handoff queue back
     * to the slots, where takes without the lock find it; after close, it retires it instead.
     */
    private List<T> leaveWaiting(List<T> retired) {
        waiters--;
        if (waiters == 0 && !handoff.isEmpty()) {
            long now = clock.getAsLong();
            T item;
            while ((item = handoff.poll()) != null) {
                // closed: defensive. close() empties the handoff under the lock and nothing adds to
                // it afterwards (returns and drains retire after close), so it is not reached today.
                if (closed || offer(item, now, null) < 0) {
                    size--;
                    retired = add(retired, item);
                }
            }
        }
        return retired;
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
                grow();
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
        if (waiters > 0 || closed) {
            return putLocked(item);
        }
        // The full check while this thread still owns the instance.
        if (!lifecycle.reusable(item)) {
            return retireOwned(item);
        }
        // At or below the minimum nothing is retired for idleness: no clock, no stamp.
        boolean stamp = size > min;
        long now = stamp ? clock.getAsLong() : 0;
        int index = stamp ? offer(item, now, hint.get()) : offerUnstamped(item, hint.get());
        if (index < 0) {
            return retireOwned(item);
        }
        // Published first, checked after: an update or close that the check misses scans the
        // slots after publishing, and finds it there. Only the generation and closed: another
        // thread may already be running a call on it.
        if (closed || !lifecycle.current(item)) {
            if (slots.compareAndSet(index, item, null)) {
                return retireOwned(item);
            }
            return false; // a taker or the scan has it, and checks it
        }
        // A taker may have announced its wait after the check on entry and scanned before the
        // instance was published: hand it over if it is still free.
        if (waiters > 0 && slots.compareAndSet(index, item, null)) {
            return putLocked(item);
        }
        if (stamp) {
            sweepIfDue(now);
        }
        return false;
    }

    /** Returns an owned instance under the lock: to the waiters, a slot, or retirement. */
    private boolean putLocked(T item) {
        List<T> retired = null;
        lock.lock();
        try {
            if (closed || !lifecycle.reusable(item)) {
                size--;
                retired = add(retired, item);
                wake(); // a waiter may now spawn below min or max
            } else if (waiters > 0) {
                handoff.add(item);
                wake();
            } else if (offer(item, clock.getAsLong(), hint.get()) < 0) {
                size--;
                retired = add(retired, item);
            }
            retired = evictIdle(retired, clock.getAsLong());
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
        retireOwned(item);
        refill();
    }

    /** Retires an owned instance without the refill; always true (an instance was retired). */
    private boolean retireOwned(T item) {
        lock.lock();
        try {
            size--;
            wake();
        } finally {
            lock.unlock();
        }
        lifecycle.retire(item);
        return true;
    }

    /**
     * Retires every free instance of an older generation (called after an update). It does not
     * refill: the updater adopts its loader instance and then calls {@link #fill()}.
     */
    void retireStale() {
        List<T> retired = null;
        lock.lock();
        try {
            for (int i = 0; i < max; i++) {
                int index = i * REF_STRIDE;
                T candidate = itemAt(index);
                // current() only: until the CAS succeeds, a taker may be using it.
                if (candidate != null && !lifecycle.current(candidate)
                        && slots.compareAndSet(index, candidate, null)) {
                    size--;
                    retired = add(retired, candidate);
                }
            }
            for (var it = handoff.iterator(); it.hasNext(); ) {
                T candidate = it.next();
                if (!lifecycle.current(candidate)) {
                    it.remove();
                    size--;
                    retired = add(retired, candidate);
                }
            }
            available.signalAll();
        } finally {
            lock.unlock();
            retireAll(retired);
        }
    }

    /**
     * Takes every live instance, waiting until all are free (diagnostics). Takes wait while it
     * runs, but an instance in the middle of a return can still be claimed by a take; drain then
     * waits for it as well. Give them back with {@link #putAll(List)}.
     */
    List<T> drain() throws InterruptedException {
        List<T> retired = null;
        List<T> all = new ArrayList<>();
        boolean done = false;
        lock.lockInterruptibly();
        // As a waiter, returns come to the handoff queue; while draining, takers wait for it.
        draining = true;
        waiters++;
        try {
            while (true) {
                T candidate;
                while ((candidate = handoff.poll()) != null) {
                    retired = collect(candidate, all, retired);
                }
                for (int i = 0; i < max; i++) {
                    int index = i * REF_STRIDE;
                    candidate = itemAt(index);
                    if (candidate != null && slots.compareAndSet(index, candidate, null)) {
                        retired = collect(candidate, all, retired);
                    }
                }
                if (all.size() >= size) {
                    done = true;
                    return all;
                }
                available.await();
            }
        } finally {
            if (!done) {
                if (closed) {
                    // close() could not see them: retire them here.
                    for (T item : all) {
                        size--;
                        retired = add(retired, item);
                    }
                } else {
                    handoff.addAll(all); // interrupted: give them back
                }
            }
            draining = false;
            retired = leaveWaiting(retired);
            available.signalAll();
            lock.unlock();
            retireAll(retired);
            if (retired != null) {
                refill();
            }
        }
    }

    /** Adds a drained instance to {@code all}, or retires it when it is not reusable (lock held). */
    private List<T> collect(T candidate, List<T> all, List<T> retired) {
        if (lifecycle.reusable(candidate)) { // claimed: owned
            all.add(candidate);
            return retired;
        }
        size--;
        return add(retired, candidate);
    }

    /** Returns instances taken with {@link #drain()}. */
    void putAll(List<T> items) {
        for (T item : items) {
            put(item);
        }
    }

    /**
     * Number of live instances: free, checked out, or being spawned (see the class comment for
     * when it can be outside {@code min} to {@code max}).
     */
    int size() {
        return size;
    }

    /** Number of free instances (exact only while no take or return runs). */
    int freeCount() {
        lock.lock();
        try {
            int free = handoff.size();
            for (int i = 0; i < max; i++) {
                if (itemAt(i * REF_STRIDE) != null) {
                    free++;
                }
            }
            return free;
        } finally {
            lock.unlock();
        }
    }

    /** Takers in the slow path, plus a drainer (tests). */
    int waiters() {
        return waiters;
    }

    /** Whether a taker or drainer is parked waiting for an instance (tests). */
    boolean hasParkedWaiter() {
        lock.lock();
        try {
            return lock.hasWaiters(available);
        } finally {
            lock.unlock();
        }
    }

    int max() {
        return max;
    }

    /** Retires the free instances; checked-out ones are retired when they are returned. */
    void close() {
        List<T> retired = null;
        lock.lock();
        try {
            closed = true;
            T item;
            while ((item = handoff.poll()) != null) {
                size--;
                retired = add(retired, item);
            }
            for (int i = 0; i < max; i++) {
                int index = i * REF_STRIDE;
                item = itemAt(index);
                if (item != null && slots.compareAndSet(index, item, null)) {
                    size--;
                    retired = add(retired, item);
                }
            }
            available.signalAll();
        } finally {
            lock.unlock();
            retireAll(retired);
        }
    }

    /** The instance published at an array index, or null (empty or reserved). */
    @SuppressWarnings("unchecked")
    private T itemAt(int index) {
        Object o = slots.get(index);
        return o == RESERVED ? null : (T) o;
    }

    /**
     * Claims a free instance, trying this thread's last slot first; null when no slot holds one.
     */
    private T poll() {
        int[] last = hint.get();
        int start = last[0];
        for (int k = 0; k < max; k++) {
            int slot = start + k;
            if (slot >= max) {
                slot -= max;
            }
            int index = slot * REF_STRIDE;
            T item = itemAt(index);
            if (item != null && slots.compareAndSet(index, item, null)) {
                last[0] = slot;
                return item;
            }
        }
        return null;
    }

    /**
     * Publishes a free instance in an empty slot, stamped {@code stamp}, starting at
     * {@code last[0]} (and recording the slot there) or at slot 0 when {@code last} is null;
     * returns its array index, or -1 when no slot was found.
     *
     * <p>There is always an empty slot: at most {@code max} instances live, and this one is not
     * in a slot. A scan can miss one while others move, so it scans again, but only
     * {@link #OFFER_SCANS} times: a caller that gets -1 retires the instance rather than spin.
     *
     * <p>The slot is reserved first, so only its reserver writes its timestamp, and a reader
     * that sees the instance sees the timestamp written with it.
     */
    private int offer(T item, long stamp, int[] last) {
        for (int scan = 0; scan < OFFER_SCANS; scan++) {
            int start = last != null ? last[0] : 0;
            for (int k = 0; k < max; k++) {
                int slot = start + k;
                if (slot >= max) {
                    slot -= max;
                }
                int index = slot * REF_STRIDE;
                if (slots.get(index) == null && slots.compareAndSet(index, null, RESERVED)) {
                    since.setOpaque(slot * LONG_STRIDE, stamp);
                    slots.set(index, item);
                    if (last != null) {
                        last[0] = slot;
                    }
                    return index;
                }
            }
            Thread.onSpinWait();
        }
        return -1;
    }

    /**
     * {@link #offer} without a stamp, for returns at or below the minimum: one compare-and-set
     * publishes the instance (no reservation, since no stamp is written with it). The slot keeps
     * an earlier stamp, which {@link #stampAt} raises to {@code grownAt}.
     */
    private int offerUnstamped(T item, int[] last) {
        for (int scan = 0; scan < OFFER_SCANS; scan++) {
            int start = last[0];
            for (int k = 0; k < max; k++) {
                int slot = start + k;
                if (slot >= max) {
                    slot -= max;
                }
                int index = slot * REF_STRIDE;
                if (slots.get(index) == null && slots.compareAndSet(index, null, item)) {
                    last[0] = slot;
                    return index;
                }
            }
            Thread.onSpinWait();
        }
        return -1;
    }

    /**
     * The return time of the free instance in a slot: its stamp, but never before the pool last
     * grew past the minimum (instances returned at or below it carry no stamp of their own).
     */
    private long stampAt(int slot) {
        long s = since.getOpaque(slot * LONG_STRIDE);
        long floor = grownAt;
        return s - floor < 0 ? floor : s;
    }

    /**
     * Counts one more instance (lock held); records when the pool goes above the minimum. Every
     * free instance then counts as idle from that moment at the earliest, so the next sweep is
     * due one idle timeout later ({@code nextSweep} went stale while nothing could be trimmed).
     */
    private void grow() {
        if (size == min) {
            long now = clock.getAsLong();
            grownAt = now;
            nextSweep = now + idleTimeoutNanos;
        }
        size++;
    }

    /** Runs {@link #evictIdle} when a free instance may have expired and the lock is free. */
    private void sweepIfDue(long now) {
        if (now - nextSweep < 0 || size <= min || !lock.tryLock()) {
            return;
        }
        List<T> retired;
        try {
            retired = evictIdle(null, now);
        } finally {
            lock.unlock();
        }
        retireAll(retired);
    }

    /** Wakes the takers: one, or all while a drainer waits among them (lock held). */
    private void wake() {
        if (draining) {
            available.signalAll();
        } else {
            available.signal();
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
                wake();
            } finally {
                lock.unlock();
            }
            throw e;
        }
    }

    /**
     * Removes free instances idle past the timeout, oldest first, down to {@code min}, and moves
     * {@link #nextSweep} to the earliest expiry left. Lock held.
     *
     * <p>The scan's timestamps are only a guide: an instance can be taken and returned to the
     * same slot between the scan and the claim. So the instance is claimed first and its
     * timestamp read again; one that was returned meanwhile is published again (if it is still
     * current and the pool open), not retired.
     */
    private List<T> evictIdle(List<T> retired, long now) {
        if (now - nextSweep < 0) {
            return retired;
        }
        for (int attempt = 0; size > min && attempt < 4 * max; attempt++) {
            // The oldest free instance; if it has not expired, none has.
            int oldest = -1;
            long oldestSince = 0;
            T item = null;
            for (int i = 0; i < max; i++) {
                T candidate = itemAt(i * REF_STRIDE);
                if (candidate != null) {
                    long s = stampAt(i);
                    if (oldest < 0 || s - oldestSince < 0) {
                        oldest = i;
                        oldestSince = s;
                        item = candidate;
                    }
                }
            }
            if (oldest < 0) {
                break;
            }
            now = clock.getAsLong();
            if (now - oldestSince <= idleTimeoutNanos) {
                break;
            }
            // Between the scan and this claim it may have been taken and returned to the same slot.
            if (!slots.compareAndSet(oldest * REF_STRIDE, item, null)) {
                continue; // taken meanwhile: scan again
            }
            // Claimed: read its stamp again. A returner that reserved the now-empty slot since may
            // have stamped it, which only makes this look younger (kept): never older than its own
            // return.
            long stamped = stampAt(oldest);
            if (now - stamped > idleTimeoutNanos) {
                size--;
                retired = add(retired, item);
            } else if (closed || !lifecycle.current(item) || offer(item, stamped, null) < 0) {
                // Returned meanwhile; like every claimer, do not publish a stale instance or one
                // of a closed pool.
                size--;
                retired = add(retired, item);
            }
        }
        long next = now + idleTimeoutNanos;
        for (int i = 0; i < max; i++) {
            if (itemAt(i * REF_STRIDE) != null) {
                long expires = stampAt(i) + idleTimeoutNanos;
                if (expires - next < 0) {
                    next = expires;
                }
            }
        }
        nextSweep = next;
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

package dev.openfeature.flagd.evaluator;

import java.util.Collection;
import java.util.concurrent.locks.Condition;
import java.util.concurrent.locks.ReentrantLock;

/**
 * A bounded, blocking last-in-first-out pool of WASM instances.
 *
 * <p>The pool hands out the most recently returned instance first. A thread that evaluates
 * repeatedly therefore keeps getting the same instance back, and with it the same native code
 * and the same linear memory, which stay hot in the CPU caches. A first-in-first-out queue
 * (the previous {@code ArrayBlockingQueue}) rotates through every instance instead: with the
 * Redline backend each instance holds its own copy of the compiled native code (about 26 MB on
 * x86_64) and its own linear memory, so every call ran cold code at a different address with
 * cold data. That rotation cost about 2 µs per evaluation, far more than the queue itself.
 *
 * <p>The pool never allocates after construction. All methods are thread-safe.
 */
final class InstancePool<T> {

    private final Object[] stack;
    private int size;
    private final ReentrantLock lock = new ReentrantLock();
    private final Condition notEmpty = lock.newCondition();

    InstancePool(int capacity) {
        this.stack = new Object[capacity];
    }

    /** Takes the most recently returned instance, waiting while none is free. */
    @SuppressWarnings("unchecked")
    T take() throws InterruptedException {
        lock.lockInterruptibly();
        try {
            while (size == 0) {
                notEmpty.await();
            }
            T item = (T) stack[--size];
            stack[size] = null;
            return item;
        } finally {
            lock.unlock();
        }
    }

    /** Takes the most recently returned instance, or returns null when none is free. */
    @SuppressWarnings("unchecked")
    T poll() {
        lock.lock();
        try {
            if (size == 0) {
                return null;
            }
            T item = (T) stack[--size];
            stack[size] = null;
            return item;
        } finally {
            lock.unlock();
        }
    }

    /** Returns an instance to the pool. */
    void add(T item) {
        lock.lock();
        try {
            if (size == stack.length) {
                throw new IllegalStateException("Instance pool is full");
            }
            stack[size++] = item;
            notEmpty.signal();
        } finally {
            lock.unlock();
        }
    }

    /** Returns several instances to the pool. */
    void addAll(Collection<? extends T> items) {
        lock.lock();
        try {
            if (size + items.size() > stack.length) {
                throw new IllegalStateException("Instance pool is full");
            }
            for (T item : items) {
                stack[size++] = item;
                notEmpty.signal();
            }
        } finally {
            lock.unlock();
        }
    }
}

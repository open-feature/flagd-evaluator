package dev.openfeature.flagd.evaluator;

import java.util.Arrays;

/**
 * The evaluator-wide log of compiled-flag hashes the instances are to forget (compile-cache mode,
 * #329): the payload hashes of the flags an update changed or removed. Entry i of the log is
 * epoch {@code base + i + 1}; {@link #epoch()} is the latest. Each instance remembers the epoch it
 * has applied and applies the rest on its next use, so an update never waits for busy instances.
 *
 * <p>Thread-safe: writers and {@link #since} take the lock, {@link #epoch()} is a volatile read.
 */
final class ForgetLog {

    /** The most hashes kept: an instance further behind clears its whole cache instead. */
    static final int MAX = 1 << 16;

    private long base;
    private long[] hashes = new long[0];
    private int size;
    private volatile long epoch;

    /** The latest epoch: an instance that has applied it has nothing to forget. */
    long epoch() {
        return epoch;
    }

    /** Logs {@code n} hashes from {@code add}. */
    synchronized void add(long[] add, int n) {
        if (n == 0) {
            return;
        }
        if (size + n > hashes.length) {
            hashes = Arrays.copyOf(hashes, Math.max(size + n, 2 * hashes.length));
        }
        System.arraycopy(add, 0, hashes, size, n);
        size += n;
        int over = size - MAX;
        if (over > 0) {
            int drop = Math.max(over, MAX / 2);
            hashes = Arrays.copyOfRange(hashes, drop, size);
            size -= drop;
            base += drop;
        }
        epoch = base + size;
    }

    /**
     * Empties the log: every instance that has not applied all of it is now behind it and clears
     * its whole cache on its next use.
     */
    synchronized void reset() {
        base += size + 1;
        hashes = new long[0];
        size = 0;
        epoch = base;
    }

    /**
     * The hashes logged after epoch {@code from}, followed by the latest epoch in the last
     * element; null when the log no longer holds every hash after {@code from} (clear instead).
     */
    synchronized long[] since(long from) {
        if (from < base) {
            return null;
        }
        int start = (int) (from - base);
        long[] out = new long[size - start + 1];
        System.arraycopy(hashes, start, out, 0, size - start);
        out[out.length - 1] = base + size;
        return out;
    }
}

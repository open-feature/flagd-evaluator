package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import org.junit.jupiter.api.Test;

/** The forget log (#329): what an instance at a given epoch still has to forget, or that it must clear. */
class ForgetLogTest {

    private static long[] hashes(long from, int n) {
        long[] h = new long[n];
        for (int i = 0; i < n; i++) {
            h[i] = from + i;
        }
        return h;
    }

    @Test
    void sinceReturnsTheHashesLoggedAfterAnEpochAndTheLatestEpoch() {
        ForgetLog log = new ForgetLog();
        assertThat(log.epoch()).isZero();
        log.add(new long[] {11, 12, 13}, 3);
        assertThat(log.epoch()).isEqualTo(3);
        assertThat(log.since(0)).containsExactly(11, 12, 13, 3);
        assertThat(log.since(2)).containsExactly(13, 3);
        assertThat(log.since(3)).containsExactly(3);
        log.add(new long[] {14, 99}, 1); // only the first n are logged
        assertThat(log.since(3)).containsExactly(14, 4);
        log.add(new long[0], 0);
        assertThat(log.epoch()).isEqualTo(4);
    }

    @Test
    void aResetLeavesEveryInstanceBehindIt() {
        ForgetLog log = new ForgetLog();
        log.add(new long[] {1, 2}, 2);
        log.reset();
        assertThat(log.epoch()).isEqualTo(3);
        assertThat(log.since(0)).as("behind the reset: clear").isNull();
        assertThat(log.since(2)).as("even fully applied before the reset: clear").isNull();
        assertThat(log.since(3)).containsExactly(3);
        log.add(new long[] {7}, 1);
        assertThat(log.since(3)).containsExactly(7, 4);
    }

    @Test
    void anInstanceBehindTheTrimmedLogClears() {
        ForgetLog log = new ForgetLog();
        log.add(hashes(1, ForgetLog.MAX), ForgetLog.MAX);
        assertThat(log.since(0)).hasSize(ForgetLog.MAX + 1);

        // One past the cap: the oldest half is dropped.
        log.add(new long[] {-1}, 1);
        long epoch = ForgetLog.MAX + 1;
        assertThat(log.epoch()).isEqualTo(epoch);
        assertThat(log.since(0)).as("behind the trimmed log: clear").isNull();
        assertThat(log.since(ForgetLog.MAX / 2 - 1)).isNull();
        long[] rest = log.since(ForgetLog.MAX / 2);
        assertThat(rest).hasSize(ForgetLog.MAX / 2 + 2);
        assertThat(rest[0]).isEqualTo(ForgetLog.MAX / 2 + 1);
        assertThat(rest[rest.length - 2]).isEqualTo(-1);
        assertThat(rest[rest.length - 1]).isEqualTo(epoch);
        assertThat(log.since(epoch)).containsExactly(epoch);
    }
}

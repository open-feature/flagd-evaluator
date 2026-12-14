package dev.openfeature.flagd.evaluator;

import org.junit.jupiter.api.Test;

import java.util.ArrayList;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

/** The elastic pool on its own, with plain items and an injectable clock. */
class InstancePoolTest {

    private static final long IDLE = TimeUnit.SECONDS.toNanos(60);
    private static final long GROW_AFTER = TimeUnit.MICROSECONDS.toNanos(50);

    static final class Item {
        final int id;
        final int generation;
        boolean oversized;

        Item(int id, int generation) {
            this.id = id;
            this.generation = generation;
        }

        @Override
        public String toString() {
            return "item-" + id + "@" + generation;
        }
    }

    /** Counts spawns and retirements; items of an older generation or oversized are not reusable. */
    static final class Life implements InstancePool.Lifecycle<Item> {
        final AtomicInteger spawned = new AtomicInteger();
        final AtomicInteger retired = new AtomicInteger();
        final AtomicInteger live = new AtomicInteger();
        final AtomicInteger maxLive = new AtomicInteger();
        volatile int generation;
        volatile boolean failSpawn;

        @Override
        public Item spawn() {
            if (failSpawn) {
                throw new IllegalStateException("spawn failed");
            }
            maxLive.accumulateAndGet(live.incrementAndGet(), Math::max);
            return new Item(spawned.incrementAndGet(), generation);
        }

        @Override
        public boolean reusable(Item item) {
            return item.generation == generation && !item.oversized;
        }

        @Override
        public void retire(Item item) {
            live.decrementAndGet();
            retired.incrementAndGet();
        }
    }

    /** A clock that moves only when told to. */
    static final class FakeClock {
        final AtomicLong now = new AtomicLong(1_000_000_000L);

        long get() {
            return now.get();
        }

        void advance(long nanos) {
            now.addAndGet(nanos);
        }
    }

    private static InstancePool<Item> pool(Life life, int min, int max, FakeClock clock) {
        InstancePool<Item> pool = new InstancePool<>(life, min, max, IDLE, GROW_AFTER, clock::get);
        pool.fill();
        return pool;
    }

    @Test
    void fillSpawnsMinEagerly() {
        Life life = new Life();
        InstancePool<Item> pool = new InstancePool<>(life, 2, 4, IDLE);
        pool.fill();
        assertThat(pool.size()).isEqualTo(2);
        assertThat(pool.freeCount()).isEqualTo(2);
        assertThat(life.spawned).hasValue(2);
    }

    @Test
    void rejectsInvalidBounds() {
        Life life = new Life();
        assertThatThrownBy(() -> new InstancePool<>(life, 0, 4, IDLE)).isInstanceOf(IllegalArgumentException.class);
        assertThatThrownBy(() -> new InstancePool<>(life, 3, 2, IDLE)).isInstanceOf(IllegalArgumentException.class);
        assertThatThrownBy(() -> new InstancePool<>(life, 1, 2, -1)).isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void aThreadGetsBackTheInstanceItReturned() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 3, 3, new FakeClock());
        Item a = pool.take();
        Item b = pool.take();
        pool.put(b);
        assertThat(pool.take()).isSameAs(b);
        pool.put(a);
        pool.put(b);
        assertThat(pool.take()).isSameAs(b);
    }

    @Test
    void eachThreadKeepsItsOwnInstance() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 2, new FakeClock());
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            Item mine = pool.take();
            Item theirs = other.submit(pool::take).get(5, TimeUnit.SECONDS);
            other.submit(() -> pool.put(theirs)).get(5, TimeUnit.SECONDS);
            pool.put(mine);
            for (int i = 0; i < 10; i++) {
                Item again = pool.take();
                assertThat(again).isSameAs(mine);
                pool.put(again);
                Item theirsAgain = other.submit(pool::take).get(5, TimeUnit.SECONDS);
                assertThat(theirsAgain).isSameAs(theirs);
                other.submit(() -> pool.put(theirsAgain)).get(5, TimeUnit.SECONDS);
            }
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void aBlockedTakerGetsTheReturnedInstance() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item held = pool.take();
        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<Item> waiting = executor.submit(pool::take);
            Thread.sleep(50);
            assertThat(waiting.isDone()).isFalse();
            pool.put(held);
            assertThat(waiting.get(5, TimeUnit.SECONDS)).isSameAs(held);
            assertThat(pool.size()).isEqualTo(1);
            assertThat(life.spawned).hasValue(1);
        } finally {
            executor.shutdownNow();
        }
    }

    @Test
    void neverHandsOneInstanceToTwoThreadsUnderUpdatesAndRetirements() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = new InstancePool<>(life, 2, 4, IDLE);
        pool.fill();
        int threads = 12;
        ExecutorService executor = Executors.newFixedThreadPool(threads + 1);
        CountDownLatch start = new CountDownLatch(1);
        CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
        java.util.Set<Item> held = java.util.concurrent.ConcurrentHashMap.newKeySet();
        List<Future<?>> futures = new ArrayList<>();
        for (int t = 0; t < threads; t++) {
            int seed = t;
            futures.add(executor.submit(() -> {
                try {
                    start.await();
                    java.util.Random random = new java.util.Random(seed);
                    for (int i = 0; i < 20_000; i++) {
                        Item item = pool.take();
                        if (!held.add(item)) {
                            throw new AssertionError(item + " handed out twice");
                        }
                        if (pool.size() > 4) {
                            throw new AssertionError("pool size " + pool.size() + " above max");
                        }
                        held.remove(item);
                        if (random.nextInt(500) == 0) {
                            pool.retire(item); // a trap
                        } else {
                            pool.put(item);
                        }
                    }
                } catch (Throwable e) {
                    errors.add(e);
                }
            }));
        }
        Future<?> updater = executor.submit(() -> {
            try {
                start.await();
                for (int i = 0; i < 50; i++) {
                    Thread.sleep(2);
                    life.generation++;
                    pool.retireStale();
                    pool.fill();
                }
            } catch (Throwable e) {
                errors.add(e);
            }
        });
        start.countDown();
        for (Future<?> f : futures) {
            f.get(120, TimeUnit.SECONDS);
        }
        updater.get(120, TimeUnit.SECONDS);
        executor.shutdown();
        assertThat(errors).isEmpty();
        assertThat(pool.size()).isBetween(2, 4);
        assertThat(pool.freeCount()).isEqualTo(pool.size());
        assertThat(life.live.get()).isEqualTo(pool.size());
        List<Item> all = pool.drain();
        assertThat(all).allMatch(item -> item.generation == life.generation);
        pool.putAll(all);
    }

    @Test
    void growsToMaxUnderSustainedContentionAndNeverBeyond() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = new InstancePool<>(life, 1, 3, IDLE); // real clock, 50 µs
        pool.fill();
        List<Item> held = new ArrayList<>();
        // Each take finds nothing free and waits 50 µs, then spawns: 1 -> 2 -> 3.
        for (int i = 0; i < 3; i++) {
            held.add(pool.take());
        }
        assertThat(pool.size()).isEqualTo(3);
        assertThat(life.spawned).hasValue(3);

        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<Item> waiter = executor.submit(pool::take);
            Thread.sleep(100); // far longer than the grow wait: still no fourth instance
            assertThat(waiter.isDone()).isFalse();
            assertThat(pool.size()).isEqualTo(3);
            pool.put(held.get(0));
            assertThat(waiter.get(5, TimeUnit.SECONDS)).isSameAs(held.get(0));
        } finally {
            executor.shutdownNow();
        }
        assertThat(life.spawned).hasValue(3);
    }

    @Test
    void manyThreadsNeverExceedMax() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = new InstancePool<>(life, 2, 4, IDLE);
        pool.fill();
        int threads = 16;
        ExecutorService executor = Executors.newFixedThreadPool(threads);
        CountDownLatch start = new CountDownLatch(1);
        CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
        List<Future<?>> futures = new ArrayList<>();
        AtomicInteger inUse = new AtomicInteger();
        AtomicInteger maxInUse = new AtomicInteger();
        for (int t = 0; t < threads; t++) {
            futures.add(executor.submit(() -> {
                try {
                    start.await();
                    for (int i = 0; i < 200; i++) {
                        Item item = pool.take();
                        maxInUse.accumulateAndGet(inUse.incrementAndGet(), Math::max);
                        Thread.sleep(0, 200_000); // hold it: sustained contention
                        inUse.decrementAndGet();
                        pool.put(item);
                    }
                } catch (Throwable e) {
                    errors.add(e);
                }
            }));
        }
        start.countDown();
        for (Future<?> f : futures) {
            f.get(60, TimeUnit.SECONDS);
        }
        executor.shutdown();
        assertThat(errors).isEmpty();
        assertThat(pool.size()).isEqualTo(4);
        assertThat(life.maxLive.get()).isEqualTo(4);
        assertThat(maxInUse.get()).isLessThanOrEqualTo(4);
    }

    @Test
    void aShortWaitDoesNotGrow() throws Exception {
        Life life = new Life();
        FakeClock clock = new FakeClock(); // never reaches the grow wait
        InstancePool<Item> pool = pool(life, 1, 4, clock);
        Item held = pool.take();
        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<Item> waiter = executor.submit(pool::take);
            Thread.sleep(50);
            assertThat(waiter.isDone()).isFalse();
            pool.put(held);
            assertThat(waiter.get(5, TimeUnit.SECONDS)).isSameAs(held);
        } finally {
            executor.shutdownNow();
        }
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.spawned).hasValue(1);
    }

    @Test
    void shrinksToMinAfterIdle() throws Exception {
        Life life = new Life();
        FakeClock clock = new FakeClock();
        InstancePool<Item> pool = new InstancePool<>(life, 1, 3, IDLE, 0, clock::get); // grow on any wait
        pool.fill();
        Item a = pool.take();
        Item b = pool.take();
        Item c = pool.take();
        assertThat(pool.size()).isEqualTo(3);
        pool.put(a);
        clock.advance(IDLE / 2);
        pool.put(b);
        pool.put(c);

        // a has been idle past the timeout, b and c not yet
        clock.advance(IDLE / 2 + 1);
        Item first = pool.take();
        assertThat(first).isSameAs(c);
        assertThat(pool.size()).isEqualTo(2);
        assertThat(life.retired).hasValue(1);
        pool.put(first);

        // everything idle: back down to min, never below
        clock.advance(IDLE * 2);
        Item last = pool.take();
        assertThat(pool.size()).isEqualTo(1);
        pool.put(last);
        clock.advance(IDLE * 2);
        assertThat(pool.take()).isSameAs(last);
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.retired).hasValue(2);
    }

    @Test
    void recyclesAnOversizedInstanceOnReturn() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 2, new FakeClock());
        Item item = pool.take();
        item.oversized = true;
        pool.put(item);
        assertThat(life.retired).hasValue(1);
        assertThat(pool.size()).as("refilled on return").isEqualTo(1);
        assertThat(life.spawned).hasValue(2);
        Item next = pool.take();
        assertThat(next).isNotSameAs(item);
        assertThat(life.spawned).hasValue(2);
    }

    @Test
    void retiresOlderGenerationsWhenFreeAndWhenReturned() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 4, new FakeClock());
        Item busy = pool.take();
        life.generation = 1;
        pool.retireStale(); // the free one goes now
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.retired).hasValue(1);
        pool.put(busy); // the busy one when it comes back, replaced at once
        assertThat(life.retired).hasValue(2);
        assertThat(pool.size()).isEqualTo(2);
        assertThat(pool.freeCount()).isEqualTo(2);
        Item fresh = pool.take();
        assertThat(fresh.generation).isEqualTo(1);
        // a free instance that went stale without retireStale is retired on take
        pool.put(fresh);
        life.generation = 2;
        assertThat(pool.take().generation).isEqualTo(2);
    }

    @Test
    void aRetiredInstanceIsReplacedByTheRetiringThread() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item trapped = pool.take();
        pool.retire(trapped);
        assertThat(pool.size()).isEqualTo(1);
        assertThat(pool.freeCount()).isEqualTo(1);
        assertThat(life.spawned).hasValue(2);
        Item replacement = pool.take();
        assertThat(replacement).isNotSameAs(trapped);
        assertThat(life.spawned).hasValue(2);
    }

    @Test
    void afterAnUpdateTheReturnedInstancesAreReplacedUpToMin() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 4, new FakeClock());
        Item a = pool.take();
        Item b = pool.take();
        // An update: the new generation is published, the loader adopted, the pool filled.
        life.generation = 1;
        pool.retireStale();
        pool.adopt(new Item(99, 1));
        pool.fill();
        assertThat(pool.size()).isEqualTo(3); // the two old ones still count
        pool.put(a);
        assertThat(pool.size()).isEqualTo(2);
        pool.put(b);
        assertThat(pool.size()).as("replaced without a take").isEqualTo(2);
        assertThat(pool.freeCount()).isEqualTo(2);
        assertThat(life.spawned).hasValue(3);
        // From the current generation: both free ones serve without a further spawn.
        assertThat(pool.take().generation).isEqualTo(1);
        assertThat(pool.take().generation).isEqualTo(1);
        assertThat(life.spawned).hasValue(3);
    }

    @Test
    void aReplacementSpawnedDuringAnUpdateIsReplacedAgain() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = new InstancePool<>(new InstancePool.Lifecycle<Item>() {
            @Override
            public Item spawn() {
                Item item = life.spawn();
                if (life.spawned.get() == 2) {
                    life.generation = 1; // an update publishes while the replacement spawns
                }
                return item;
            }

            @Override
            public boolean reusable(Item item) {
                return life.reusable(item);
            }

            @Override
            public void retire(Item item) {
                life.retire(item);
            }
        }, 1, 1, IDLE, GROW_AFTER, new FakeClock()::get);
        pool.fill();
        pool.retire(pool.take());
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.spawned).hasValue(3);
        assertThat(pool.take().generation).isEqualTo(1);
    }

    @Test
    void concurrentRetirementsRefillToMinAndNeverPassMax() throws Exception {
        int threads = 8;
        ExecutorService executor = Executors.newFixedThreadPool(threads);
        try {
            for (int round = 0; round < 50; round++) {
                Life life = new Life();
                AtomicInteger maxSize = new AtomicInteger();
                AtomicReference<InstancePool<Item>> ref = new AtomicReference<>();
                InstancePool<Item> pool = new InstancePool<>(new InstancePool.Lifecycle<Item>() {
                    @Override
                    public Item spawn() {
                        InstancePool<Item> p = ref.get();
                        if (p != null) {
                            maxSize.accumulateAndGet(p.size(), Math::max); // includes this spawn
                        }
                        return life.spawn();
                    }

                    @Override
                    public boolean reusable(Item item) {
                        return life.reusable(item);
                    }

                    @Override
                    public void retire(Item item) {
                        life.retire(item);
                    }
                }, 2, 4, IDLE, GROW_AFTER, new FakeClock()::get);
                pool.fill();
                ref.set(pool);
                List<Item> held = new ArrayList<>();
                for (int i = 0; i < 2; i++) {
                    held.add(pool.take());
                }
                for (int i = 0; i < 2; i++) {
                    pool.adopt(new Item(100 + i, 0));
                }
                for (int i = 0; i < 2; i++) {
                    held.add(pool.take());
                }
                assertThat(pool.size()).isEqualTo(4);
                life.generation = 1;
                CountDownLatch go = new CountDownLatch(1);
                List<Future<?>> futures = new ArrayList<>();
                for (int i = 0; i < held.size(); i++) {
                    Item item = held.get(i);
                    boolean trapped = i % 2 == 0;
                    futures.add(executor.submit(() -> {
                        go.await();
                        if (trapped) {
                            pool.retire(item);
                        } else {
                            pool.put(item);
                        }
                        return null;
                    }));
                }
                go.countDown();
                for (Future<?> f : futures) {
                    f.get(5, TimeUnit.SECONDS);
                }
                assertThat(maxSize.get()).isBetween(1, 2); // a replacement spawns only below min
                assertThat(pool.size()).isEqualTo(2);
                assertThat(pool.freeCount()).isEqualTo(2);
                assertThat(life.spawned).hasValue(4);
                assertThat(life.retired).hasValue(4);
            }
        } finally {
            executor.shutdownNow();
        }
    }

    @Test
    void aFailedSpawnGivesItsSlotBack() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        life.failSpawn = true;
        pool.retire(pool.take()); // the replacement fails: left to the next demand
        assertThat(pool.size()).isZero();
        assertThatThrownBy(pool::take).isInstanceOf(IllegalStateException.class);
        assertThat(pool.size()).isZero();
        life.failSpawn = false;
        assertThat(pool.take()).isNotNull();
        assertThat(pool.size()).isEqualTo(1);
    }

    @Test
    void adoptRespectsMax() {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        pool.adopt(new Item(99, 0));
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.retired).hasValue(1);
    }

    @Test
    void drainWaitsForEveryInstance() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 2, new FakeClock());
        Item held = pool.take();
        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<List<Item>> drained = executor.submit(pool::drain);
            Thread.sleep(50);
            assertThat(drained.isDone()).isFalse();
            pool.put(held);
            assertThat(drained.get(5, TimeUnit.SECONDS)).hasSize(2);
        } finally {
            executor.shutdownNow();
        }
    }

    @Test
    void takeIsInterruptible() {
        InstancePool<Item> pool = pool(new Life(), 1, 1, new FakeClock());
        Thread.currentThread().interrupt();
        assertThatThrownBy(pool::take).isInstanceOf(InterruptedException.class);
        assertThat(Thread.interrupted()).isFalse();
    }

    @Test
    void closeRetiresFreeInstancesNowAndBusyOnesOnReturn() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 2, new FakeClock());
        Item busy = pool.take();
        pool.close();
        assertThat(life.retired).hasValue(1);
        pool.put(busy);
        assertThat(life.retired).hasValue(2);
        assertThat(life.live).hasValue(0);
        assertThatThrownBy(pool::take).isInstanceOf(IllegalStateException.class);
    }
}

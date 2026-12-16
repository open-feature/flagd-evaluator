package dev.openfeature.flagd.evaluator;

import org.junit.jupiter.api.Test;

import java.util.ArrayList;
import java.util.Random;
import java.util.Set;
import java.util.List;
import java.util.concurrent.Callable;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.Future;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.atomic.AtomicReference;
import java.util.function.BooleanSupplier;
import java.util.function.Consumer;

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
        /** The thread holding it between take and put (set by the owner-only test). */
        volatile Thread holder;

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

        /** One-shot hooks: run inside the next call, from the calling thread (race tests). */
        final AtomicReference<Consumer<Item>> onReusable = new AtomicReference<>();
        final AtomicReference<Consumer<Item>> onCurrent = new AtomicReference<>();
        /** reusable() calls on an item another thread was holding at the time. */
        final AtomicInteger foreignReusable = new AtomicInteger();
        /** Runs at the start of every reusable() and current() call (not one-shot). */
        volatile Consumer<Item> onCheck;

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
            Consumer<Item> hook = onReusable.getAndSet(null);
            if (hook != null) {
                hook.accept(item);
            }
            Consumer<Item> check = onCheck;
            if (check != null) {
                check.accept(item);
            }
            Thread holder = item.holder;
            if (holder != null && holder != Thread.currentThread()) {
                foreignReusable.incrementAndGet();
            }
            return item.generation == generation && !item.oversized;
        }

        @Override
        public boolean current(Item item) {
            Consumer<Item> hook = onCurrent.getAndSet(null);
            if (hook != null) {
                hook.accept(item);
            }
            Consumer<Item> check = onCheck;
            if (check != null) {
                check.accept(item);
            }
            return item.generation == generation;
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
        private final AtomicInteger countdown = new AtomicInteger();
        private final AtomicReference<Runnable> hook = new AtomicReference<>();

        long get() {
            if (hook.get() != null && countdown.decrementAndGet() == 0) {
                Runnable run = hook.getAndSet(null);
                if (run != null) {
                    run.run();
                }
            }
            return now.get();
        }

        /** Runs {@code action} inside the {@code n}-th read from now, once (race tests). */
        void onRead(int n, Runnable action) {
            countdown.set(n);
            hook.set(action);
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
        AtomicBoolean updating = new AtomicBoolean();
        AtomicBoolean updatesDone = new AtomicBoolean();
        AtomicLong takesDuringUpdates = new AtomicLong();
        CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
        Set<Item> held = ConcurrentHashMap.newKeySet();
        List<Future<?>> futures = new ArrayList<>();
        for (int t = 0; t < threads; t++) {
            int seed = t;
            futures.add(executor.submit(() -> {
                try {
                    start.await();
                    Random random = new Random(seed);
                    // Run until the updater is done, so updates overlap the takes and returns.
                    while (!updatesDone.get()) {
                        int generation = life.generation;
                        Item item = pool.take();
                        if (updating.get()) {
                            takesDuringUpdates.incrementAndGet();
                        }
                        if (item.generation < generation) {
                            throw new AssertionError(item + " is older than generation " + generation);
                        }
                        if (pool.size() > 4) {
                            throw new AssertionError("pool size " + pool.size() + " above max");
                        }
                        if (!held.add(item)) {
                            throw new AssertionError(item + " handed out twice");
                        }
                        for (int spin = random.nextInt(4); spin > 0; spin--) {
                            Thread.yield(); // hold it a moment: another holder would be caught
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
                Thread.sleep(20);
                updating.set(true);
                for (int i = 0; i < 50; i++) {
                    Thread.sleep(2);
                    life.generation++;
                    pool.retireStale();
                    pool.fill();
                }
                updating.set(false);
            } catch (Throwable e) {
                errors.add(e);
            } finally {
                updatesDone.set(true);
            }
        });
        start.countDown();
        updater.get(120, TimeUnit.SECONDS);
        for (Future<?> f : futures) {
            f.get(120, TimeUnit.SECONDS);
        }
        executor.shutdown();
        assertThat(errors).isEmpty();
        assertThat(takesDuringUpdates.get()).as("takes overlapping the updates").isGreaterThan(1000);
        assertThat(pool.size()).isBetween(2, 4);
        assertThat(pool.freeCount()).isEqualTo(pool.size());
        assertThat(life.live.get()).isEqualTo(pool.size());
        List<Item> all = pool.drain();
        assertThat(all).allMatch(item -> item.generation == life.generation);
        pool.putAll(all);
    }

    @Test
    void noLostWakeUpWithManyMoreThreadsThanInstances() throws Exception {
        for (int max : new int[] {1, 2}) {
            Life life = new Life();
            InstancePool<Item> pool = new InstancePool<>(life, 1, max, IDLE);
            pool.fill();
            int threads = 16;
            ExecutorService executor = Executors.newFixedThreadPool(threads);
            CountDownLatch start = new CountDownLatch(1);
            CopyOnWriteArrayList<Throwable> errors = new CopyOnWriteArrayList<>();
            List<Future<?>> futures = new ArrayList<>();
            for (int t = 0; t < threads; t++) {
                int seed = t;
                futures.add(executor.submit(() -> {
                    try {
                        start.await();
                        Random random = new Random(seed);
                        for (int i = 0; i < 5_000; i++) {
                            Item item = pool.take();
                            if (random.nextBoolean()) {
                                Thread.yield();
                            }
                            pool.put(item);
                            if (random.nextInt(4) == 0) {
                                Thread.yield();
                            }
                        }
                    } catch (Throwable e) {
                        errors.add(e);
                    }
                }));
            }
            start.countDown();
            try {
                for (Future<?> f : futures) {
                    // A lost wake-up leaves a taker parked at max forever: a hang, caught here.
                    f.get(60, TimeUnit.SECONDS);
                }
            } finally {
                executor.shutdownNow();
            }
            assertThat(errors).isEmpty();
            assertThat(pool.size()).isBetween(1, max);
            assertThat(pool.freeCount()).isEqualTo(pool.size());
            assertThat(pool.waiters()).isZero();
        }
    }

    @Test
    void aTakerThatClaimsAReturnedInstanceKeepsIt() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            Item item = pool.take();
            AtomicReference<Item> claimed = new AtomicReference<>();
            // Between the publish and the re-check, another thread takes it.
            life.onCurrent.set(i -> claimed.set(get(other.submit(pool::take))));
            pool.put(item);
            assertThat(claimed.get()).isSameAs(item);
            assertThat(pool.freeCount()).isZero();
            assertThat(life.retired).hasValue(0);
            other.submit(() -> pool.put(item)).get(5, TimeUnit.SECONDS);
            assertThat(pool.take()).isSameAs(item);
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void aStaleReturnThatATakerClaimedIsRetiredByTheTaker() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            Item item = pool.take();
            AtomicReference<Item> claimed = new AtomicReference<>();
            // Another thread takes it (still current), then an update publishes: the returner's
            // take-back fails, and the taker retires it when it returns it.
            life.onCurrent.set(i -> {
                claimed.set(get(other.submit(pool::take)));
                life.generation = 1;
            });
            pool.put(item);
            assertThat(claimed.get()).isSameAs(item);
            assertThat(life.retired).as("the returner leaves it to the taker").hasValue(0);
            other.submit(() -> pool.put(item)).get(5, TimeUnit.SECONDS);
            assertThat(life.retired).hasValue(1);
            assertThat(pool.size()).isEqualTo(1);
            assertThat(life.live).hasValue(1);
            assertThat(pool.take().generation).isEqualTo(1);
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void anUpdateDuringAReturnIsSeenByTheReturner() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item item = pool.take();
        life.onCurrent.set(i -> life.generation = 1); // published before the re-check
        pool.put(item);
        assertThat(life.retired).hasValue(1);
        assertThat(pool.size()).as("refilled").isEqualTo(1);
        assertThat(life.live).hasValue(1);
        assertThat(pool.take().generation).isEqualTo(1);
    }

    @Test
    void anUpdateDuringAReturnIsSeenByTheUpdaterAndRetiredOnce() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item item = pool.take();
        // The whole update runs between the publish and the re-check: retireStale finds it.
        life.onCurrent.set(i -> {
            life.generation = 1;
            pool.retireStale();
        });
        pool.put(item);
        assertThat(life.retired).hasValue(1);
        pool.fill();
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.live).hasValue(1);
        assertThat(pool.take().generation).isEqualTo(1);
    }

    @Test
    void aCloseDuringAReturnRetiresTheInstanceOnce() {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item item = get(() -> pool.take());
        life.onCurrent.set(i -> pool.close());
        pool.put(item);
        assertThat(life.retired).hasValue(1);
        assertThat(life.live).hasValue(0);
        assertThat(pool.size()).isZero();
    }

    @Test
    void aCloseBeforeThePublishIsSeenByTheReturner() {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        Item item = get(() -> pool.take());
        // After the returner's check on entry, before it publishes: close finds nothing free,
        // so only the returner's re-check after the publish can retire it.
        life.onReusable.set(i -> pool.close());
        pool.put(item);
        assertThat(life.retired).hasValue(1);
        assertThat(life.live).hasValue(0);
        assertThat(pool.size()).isZero();
        assertThat(pool.freeCount()).isZero();
    }

    @Test
    void anInstanceReturnedBetweenTheSweepScanAndItsClaimIsKept() throws Exception {
        Life life = new Life();
        FakeClock clock = new FakeClock();
        InstancePool<Item> pool = new InstancePool<>(life, 1, 2, IDLE, 0, clock::get); // grow on any wait
        pool.fill();
        Item held = pool.take();
        Item idle = pool.take(); // the pool grows to 2
        pool.put(idle);
        clock.advance(IDLE + 1); // idle has expired
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            // take(): the first read starts the sweep; the second is the expiry check between the
            // sweep's scan and its claim. There, another thread takes the instance and returns it
            // to the same slot, stamped now: the claim succeeds on the same reference (ABA), and the
            // re-read stamp shows it was just used.
            clock.onRead(2, () -> {
                Item again = get(other.submit(pool::take));
                assertThat(again).isSameAs(idle);
                get(other.submit(() -> {
                    pool.put(again);
                    return null;
                }));
            });
            Item taken = pool.take();
            assertThat(taken).isSameAs(idle);
            assertThat(life.retired).as("kept, not evicted").hasValue(0);
            assertThat(pool.size()).isEqualTo(2);
            assertThat(life.spawned).hasValue(2);
            pool.put(taken);
            pool.put(held);
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void closeRetiresAnInstanceWaitingInTheHandoff() throws Exception {
        Life life = new Life();
        FakeClock clock = new FakeClock();
        InstancePool<Item> pool = pool(life, 1, 1, clock);
        Item held = pool.take();
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            Future<Item> waiter = other.submit(pool::take);
            awaitTrue(pool::hasParkedWaiter);
            // With a waiter, the return goes to the handoff under the lock; the clock read after it
            // (the idle check) still holds the lock: close there, before the waiter can take it.
            clock.onRead(1, pool::close);
            pool.put(held);
            assertThatThrownBy(() -> waiter.get(5, TimeUnit.SECONDS))
                    .hasCauseInstanceOf(IllegalStateException.class);
            assertThat(life.retired).hasValue(1);
            assertThat(life.live).hasValue(0);
            assertThat(pool.size()).isZero();
            assertThat(pool.freeCount()).isZero();
            assertThat(pool.waiters()).isZero();
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void reusableIsNeverCalledOnAPublishedInstance() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            for (boolean stale : new boolean[] {false, true}) {
                Item item = pool.take();
                AtomicBoolean fired = new AtomicBoolean();
                AtomicReference<Item> claimed = new AtomicReference<>();
                // The first check the returner makes once the instance is visible in a slot:
                // another thread claims it and starts "a call" on it. From then on only that
                // thread may call reusable(); the returner may still call current().
                life.onCheck = i -> {
                    if (pool.freeCount() == 1 && fired.compareAndSet(false, true)) {
                        claimed.set(get(other.submit(() -> {
                            Item x = pool.take();
                            x.holder = Thread.currentThread();
                            return x;
                        })));
                        if (stale) {
                            life.generation++;
                        }
                    }
                };
                pool.put(item);
                life.onCheck = null;
                assertThat(fired).as("the returner checked after the publish").isTrue();
                assertThat(claimed.get()).isSameAs(item);
                assertThat(life.foreignReusable).as("reusable() on the other thread's instance").hasValue(0);
                Item taken = claimed.get();
                other.submit(() -> {
                    taken.holder = null;
                    pool.put(taken);
                    return null;
                }).get(5, TimeUnit.SECONDS);
                assertThat(pool.size()).isEqualTo(1);
            }
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void aWaiterThatArrivesDuringAReturnGetsTheInstance() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 1, 1, new FakeClock());
        ExecutorService other = Executors.newSingleThreadExecutor();
        try {
            Item item = pool.take();
            AtomicReference<Future<Item>> waiter = new AtomicReference<>();
            // After the returner found no waiter, before it publishes: a taker finds nothing
            // and parks. The returner sees it after publishing and hands the instance over.
            life.onReusable.set(i -> {
                waiter.set(other.submit(pool::take));
                awaitTrue(pool::hasParkedWaiter);
            });
            pool.put(item);
            assertThat(waiter.get().get(5, TimeUnit.SECONDS)).isSameAs(item);
            assertThat(pool.waiters()).isZero();
            assertThat(pool.freeCount()).isZero();
            assertThat(life.spawned).hasValue(1);
        } finally {
            other.shutdownNow();
        }
    }

    @Test
    void anInterruptedDrainAfterCloseRetiresWhatItCollected() throws Exception {
        Life life = new Life();
        InstancePool<Item> pool = pool(life, 2, 2, new FakeClock());
        Item held = pool.take();
        ExecutorService executor = Executors.newSingleThreadExecutor();
        try {
            Future<List<Item>> drained = executor.submit(pool::drain); // collects the free one
            awaitTrue(pool::hasParkedWaiter);
            pool.close(); // nothing free left for close to retire
            assertThat(life.retired).hasValue(0);
            executor.shutdownNow(); // interrupts the drain
            assertThatThrownBy(() -> drained.get(5, TimeUnit.SECONDS))
                    .hasCauseInstanceOf(InterruptedException.class);
            assertThat(life.retired).as("the drained instance").hasValue(1);
            pool.put(held);
            assertThat(life.retired).hasValue(2);
            assertThat(life.live).hasValue(0);
            assertThat(pool.size()).isZero();
            assertThat(pool.freeCount()).isZero();
        } finally {
            executor.shutdownNow();
        }
    }

    /** Waits up to 5 s for a condition. */
    private static void awaitTrue(BooleanSupplier condition) {
        long deadline = System.nanoTime() + TimeUnit.SECONDS.toNanos(5);
        while (!condition.getAsBoolean()) {
            if (System.nanoTime() - deadline > 0) {
                throw new AssertionError("condition not met in 5 s");
            }
            Thread.onSpinWait();
        }
    }

    private static <V> V get(Future<V> future) {
        try {
            return future.get(5, TimeUnit.SECONDS);
        } catch (Exception e) {
            throw new AssertionError(e);
        }
    }

    private static <V> V get(Callable<V> call) {
        try {
            return call.call();
        } catch (Exception e) {
            throw new AssertionError(e);
        }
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
    void anInstanceReturnedAtMinIsIdleOnlyFromWhenThePoolGrew() throws Exception {
        Life life = new Life();
        FakeClock clock = new FakeClock();
        InstancePool<Item> pool = pool(life, 1, 2, clock);
        Item first = pool.take();
        pool.put(first); // at min: published without a stamp (#386)
        clock.advance(IDLE * 2);
        Item adopted = life.spawn();
        pool.adopt(adopted); // above min from now on

        // first was free all along, but counts as idle only from the growth: kept
        clock.advance(IDLE / 2);
        Item taken = pool.take();
        assertThat(life.retired).as("not evicted early").hasValue(0);
        assertThat(pool.size()).isEqualTo(2);
        pool.put(taken);

        // past the timeout after the growth: the other one goes (it was idle since the growth),
        // the one just used stays
        clock.advance(IDLE / 2 + 1);
        assertThat(pool.take()).isSameAs(taken);
        assertThat(pool.size()).isEqualTo(1);
        assertThat(life.retired).hasValue(1);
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
            public boolean current(Item item) {
                return life.current(item);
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
                    public boolean current(Item item) {
                        return life.current(item);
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

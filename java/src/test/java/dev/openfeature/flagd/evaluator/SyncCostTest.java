package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.MutableContext;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.List;

import static org.assertj.core.api.Assertions.assertThat;

/**
 * What a sync costs in compile-cache mode (#274, #329), or in stateful mode with
 * {@code FLAGD_SYNC_MODE=stateful} (#330, #331), as Go's {@code TestSyncCost}:
 * {@code updateState}, then evaluating every flag once on every pool instance (what the instances
 * compile again after the sync; in stateful mode one {@code evaluateAll}), for n flags with one
 * targeting flag, 10% of the targeting flags, all but every tenth flag (90%) or every flag
 * changed. Opt-in:
 * {@code FLAGD_SYNC_COST=1}; {@code FLAGD_SYNC_CASE} picks one case ("1000/1", "20000/10pct",
 * ...), so a driver can run each in a JVM of its own.
 *
 * <p>Columns: update and recompile are medians over the syncs (alternating between two versions
 * of the configuration), in ms; heap is the Java heap in use and rss the resident memory after
 * the syncs (MiB), sync_peak the process peak RSS during the syncs (MiB; VmHWM, reset after the
 * first load), recycle the recycle reference (pages), inst the largest instance memory (MiB,
 * compile-cache mode), image the generation's pages, incr the updates that loaded incrementally.
 */
@EnabledIfEnvironmentVariable(named = "FLAGD_SYNC_COST", matches = ".+")
class SyncCostTest {

    private static final int POOL = 4;

    /** Whether flag i is of a targeting kind (1, 2, 3 of the five kinds of {@link #config}). */
    static boolean targeting(int i) {
        int kind = i % 5;
        return kind >= 1 && kind <= 3;
    }

    /**
     * Whether a sync changes flag i: every flag when {@code every} is 1, else the targeting flags
     * whose ordinal among the targeting flags is a multiple of {@code every}. (Picking among all
     * flags by {@code i % every} would hit only static flags for every = n or 10, which compile
     * nothing.)
     */
    static boolean changes(int i, int every) {
        if (every < 0) {
            return i % -every != 0; // -10: all but every tenth flag (90%)
        }
        return every == 1 || targeting(i) && ((i / 5) * 3 + (i % 5 - 1)) % every == 0;
    }

    /**
     * n flags of the #309 footprint kinds with no two rules alike; the flags {@link #changes}
     * picks are changed (their variant or rule) between version 0 and 1.
     */
    static String config(int n, int every, int version) {
        int[] ver = new int[n];
        for (int i = 0; i < n; i++) {
            ver[i] = changes(i, every) ? version : 0;
        }
        return config(ver);
    }

    /** The flags of {@link #config(int, int, int)}, flag i at version {@code ver[i]}. */
    static String config(int[] ver) {
        int n = ver.length;
        StringBuilder b = new StringBuilder("{\"flags\":{");
        for (int i = 0; i < n; i++) {
            if (i > 0) {
                b.append(',');
            }
            int v = ver[i];
            switch (i % 5) {
                case 0:
                    b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"on\",\"variants\":{\"on\":%d,\"off\":0}}", i, v + 1));
                    break;
                case 1:
                    b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":true,\"off\":false},\"targeting\":{\"if\":[{\"and\":[{\"==\":[{\"var\":\"tier\"},\"premium-%d-%d\"]},{\"in\":[{\"var\":\"email\"},[\"a%d@x.io\",\"b@x.io\"]]}]},\"on\",\"off\"]},\"metadata\":{\"team\":\"t%d\"}}", i, i, v, i, i % 7));
                    break;
                case 2:
                    b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"red\",\"variants\":{\"red\":\"#f00\",\"green\":\"#0f0\",\"blue\":\"#00f\"},\"targeting\":{\"fractional\":[{\"cat\":[{\"var\":\"$flagd.flagKey\"},{\"var\":\"targetingKey\"}]},[\"red\",50],[\"green\",%d],[\"blue\",%d]]}}", i, 30 + v, 20 + i));
                    break;
                case 3:
                    b.append(String.format("\"flag-%d\":{\"state\":\"ENABLED\",\"defaultVariant\":\"v1\",\"variants\":{\"v1\":{\"limit\":10,\"name\":\"basic\"},\"v2\":{\"limit\":100,\"name\":\"pro\"}},\"targeting\":{\"if\":[{\"sem_ver\":[{\"var\":\"version\"},\">=\",\"2.%d.%d\"]},\"v2\",{\"starts_with\":[{\"var\":\"email\"},\"admin%d\"]},\"v2\",\"v1\"]}}", i, i, v, i));
                    break;
                default:
                    b.append(String.format("\"flag-%d\":{\"state\":\"DISABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":%d,\"off\":0}}", i, v + 1));
                    break;
            }
        }
        b.append("},\"metadata\":{\"flagSetId\":\"sync-cost\"}}");
        return b.toString();
    }

    /**
     * After a sync: compile-cache mode evaluates every flag on every instance (what they compile
     * again); stateful mode, whose instances hold the generation, evaluates every flag once.
     */
    private static void evaluate(FlagEvaluator e, boolean stateful, List<String> keys, EvaluationContext ctx)
            throws Exception {
        if (stateful) {
            e.evaluateAll(ctx);
        } else {
            e.evaluateOnEveryInstance(keys, ctx);
        }
    }

    /** Resets the process peak RSS (VmHWM), so it covers the syncs only. */
    private static void resetPeakRss() {
        try {
            java.nio.file.Files.write(java.nio.file.Paths.get("/proc/self/clear_refs"), "5".getBytes());
        } catch (java.io.IOException | RuntimeException e) {
            System.err.println("VmHWM not reset: " + e);
        }
    }

    /** A {@code /proc/self/status} field in bytes (-1 when unavailable). */
    private static long procStatus(String field) {
        try {
            for (String line : java.nio.file.Files.readAllLines(java.nio.file.Paths.get("/proc/self/status"))) {
                if (line.startsWith(field + ":")) {
                    return 1024 * Long.parseLong(line.substring(field.length() + 1).trim().split("\\s+")[0]);
                }
            }
        } catch (java.io.IOException | RuntimeException e) {
            // not Linux
        }
        return -1;
    }

    private static double medianMillis(List<Long> nanos) {
        long[] s = nanos.stream().mapToLong(Long::longValue).toArray();
        Arrays.sort(s);
        return s[s.length / 2] / 1e6;
    }

    private static String mib(long bytes) {
        return String.format("%.1f", bytes / (1024.0 * 1024.0));
    }

    @Test
    void syncCost() throws Exception {
        String only = System.getenv("FLAGD_SYNC_CASE");
        boolean stateful = "stateful".equals(System.getenv("FLAGD_SYNC_MODE"));
        String[] changes = {"1", "1pct", "10pct", "90pct", "100pct"};
        System.out.println("| flags | changed | update_ms | update_net_ms | recompile_ms | heap_MiB | rss_MiB | sync_peak_MiB | recycle | inst_MiB | image | incr |");
        System.out.println("|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|");
        for (int n : new int[] {1000, 20000}) {
            for (String change : changes) {
                String name = n + "/" + change;
                if (only != null && !only.isEmpty() && !only.equals(name)) {
                    continue;
                }
                int every = change.equals("1") ? n : change.equals("1pct") ? 100 : change.equals("10pct") ? 10 : change.equals("90pct") ? -10 : 1;
                int changed = 0;
                for (int i = 0; i < n; i++) {
                    if (changes(i, every)) {
                        changed++;
                    }
                }
                String[] configs = {config(n, every, 0), config(n, every, 1)};
                List<String> keys = new ArrayList<>(n);
                for (int i = 0; i < n; i++) {
                    keys.add("flag-" + i);
                }
                EvaluationContext ctx = new MutableContext("u-1").add("tier", "premium")
                        .add("email", "a1@x.io").add("version", "2.1.0");
                try (FlagEvaluator e = FlagEvaluator.builder().poolMin(POOL).poolMax(POOL)
                        .compileCache(!stateful).build()) {
                    assertThat(e.updateState(configs[0]).isSuccess()).isTrue();
                    evaluate(e, stateful, keys, ctx);
                    System.gc();
                    resetPeakRss();
                    int syncs = n > 1000 ? 7 : 21;
                    List<Long> update = new ArrayList<>();
                    List<Long> updateNet = new ArrayList<>();
                    List<Long> recompile = new ArrayList<>();
                    for (int i = 1; i <= syncs; i++) {
                        long start = System.nanoTime();
                        UpdateStateResult r = e.updateState(configs[i % 2]);
                        long took = System.nanoTime() - start;
                        update.add(took);
                        updateNet.add(took - e.lastHousekeepingNanos());
                        assertThat(r.isSuccess()).as(r.getError()).isTrue();
                        assertThat(r.getChangedFlags()).hasSize(changed);
                        start = System.nanoTime();
                        evaluate(e, stateful, keys, ctx);
                        recompile.add(System.nanoTime() - start);
                    }
                    long peak = procStatus("VmHWM");
                    System.gc();
                    Runtime rt = Runtime.getRuntime();
                    System.out.printf("| %d | %s (%d) | %.1f | %.1f | %.1f | %s | %s | %s | %d | %s | %d | %d |%n", n,
                            change, changed, medianMillis(update), medianMillis(updateNet), medianMillis(recompile),
                            mib(rt.totalMemory() - rt.freeMemory()), mib(procStatus("VmRSS")), mib(peak),
                            e.recyclePages(), stateful ? "-" : mib(e.maxInstancePages() * 65536L),
                            e.generationPages(), e.incrementalLoads());
                }
            }
        }
    }

    /**
     * Memory over many syncs with churn (#334 review): {@code CHURN_SYNCS} (default 200) syncs of
     * 20,000 flags, each changing a random 1-5% of the targeting flags, with a pool of 2 to 4
     * instances under load (4 threads evaluating random flags throughout) and every flag
     * evaluated on every instance after each sync (the worst case: each instance recompiles every
     * changed flag). Prints, every 50 syncs, the pool size, the largest instance memory, the
     * recycle reference and the heap in use. Runs with FLAGD_SYNC_CASE unset or "churn".
     */
    @Test
    void churn() throws Exception {
        String only = System.getenv("FLAGD_SYNC_CASE");
        if (only != null && !only.isEmpty() && !only.equals("churn")) {
            return;
        }
        int n = 20000;
        int syncs = Integer.parseInt(System.getenv().getOrDefault("CHURN_SYNCS", "200"));
        int[] ver = new int[n];
        List<Integer> targetingFlags = new ArrayList<>();
        List<String> keys = new ArrayList<>(n);
        for (int i = 0; i < n; i++) {
            keys.add("flag-" + i);
            if (targeting(i)) {
                targetingFlags.add(i);
            }
        }
        EvaluationContext ctx = new MutableContext("u-1").add("tier", "premium")
                .add("email", "a1@x.io").add("version", "2.1.0");
        java.util.Random r = new java.util.Random(334);
        System.out.println("| sync | pool | inst_max_MiB | recycle_MiB | heap_MiB | update_ms (median so far) |");
        System.out.println("|---:|---:|---:|---:|---:|---:|");
        try (FlagEvaluator e = FlagEvaluator.builder().poolMin(2).poolMax(4).build()) {
            assertThat(e.updateState(config(ver)).isSuccess()).isTrue();
            e.evaluateOnEveryInstance(keys, ctx);
            java.util.concurrent.atomic.AtomicBoolean stop = new java.util.concurrent.atomic.AtomicBoolean();
            java.util.concurrent.ExecutorService load = java.util.concurrent.Executors.newFixedThreadPool(4);
            List<java.util.concurrent.Future<?>> running = new ArrayList<>();
            for (int t = 0; t < 4; t++) {
                long seed = t;
                running.add(load.submit(() -> {
                    java.util.Random lr = new java.util.Random(seed);
                    while (!stop.get()) {
                        e.evaluateFlag(Object.class, keys.get(lr.nextInt(n)), ctx);
                    }
                    return null;
                }));
            }
            List<Long> update = new ArrayList<>();
            try {
                for (int s = 0; s <= syncs; s++) {
                    if (s > 0) {
                        int change = targetingFlags.size() * (1 + r.nextInt(5)) / 100;
                        for (int c = 0; c < change; c++) {
                            ver[targetingFlags.get(r.nextInt(targetingFlags.size()))]++;
                        }
                        String cfg = config(ver);
                        long start = System.nanoTime();
                        UpdateStateResult res = e.updateState(cfg);
                        update.add(System.nanoTime() - start);
                        assertThat(res.isSuccess()).as(res.getError()).isTrue();
                        e.evaluateOnEveryInstance(keys, ctx);
                    }
                    if (s % 50 == 0) {
                        System.gc();
                        Runtime rt = Runtime.getRuntime();
                        System.out.printf("| %d | %d | %s | %s | %s | %s |%n", s, e.getPoolSize(),
                                mib(e.maxInstancePages() * 65536L), mib(e.recyclePages() * 65536L),
                                mib(rt.totalMemory() - rt.freeMemory()),
                                update.isEmpty() ? "-" : String.format("%.1f", medianMillis(update)));
                    }
                }
            } finally {
                stop.set(true);
                for (java.util.concurrent.Future<?> f : running) {
                    f.get(60, java.util.concurrent.TimeUnit.SECONDS);
                }
                load.shutdown();
            }
        }
    }
}

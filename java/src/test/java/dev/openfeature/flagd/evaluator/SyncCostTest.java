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
 * What a sync costs in compile-cache mode (#274, #329), as Go's {@code TestSyncCost}:
 * {@code updateState}, then evaluating every flag once on every pool instance (what the instances
 * compile again after the sync), for n flags with one targeting flag, 10% of the targeting flags
 * or every flag changed. Opt-in:
 * {@code FLAGD_SYNC_COST=1}; {@code FLAGD_SYNC_CASE} picks one case ("1000/1", "20000/10pct",
 * ...), so a driver can run each in a JVM of its own.
 *
 * <p>Columns: update and recompile are medians over the syncs (alternating between two versions
 * of the configuration), in ms; heap is the Java heap in use after the syncs (MiB), recycle the
 * recycle reference (pages), inst the largest instance memory (MiB).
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
        return every == 1 || targeting(i) && ((i / 5) * 3 + (i % 5 - 1)) % every == 0;
    }

    /**
     * n flags of the #309 footprint kinds with no two rules alike; the flags {@link #changes}
     * picks are changed (their variant or rule) between version 0 and 1.
     */
    static String config(int n, int every, int version) {
        StringBuilder b = new StringBuilder("{\"flags\":{");
        for (int i = 0; i < n; i++) {
            if (i > 0) {
                b.append(',');
            }
            int v = changes(i, every) ? version : 0;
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
        String[] changes = {"1", "10pct", "100pct"};
        System.out.println("| flags | changed | update_ms | recompile_ms | heap_MiB | recycle | inst_MiB |");
        System.out.println("|---:|---|---:|---:|---:|---:|---:|");
        for (int n : new int[] {1000, 20000}) {
            for (String change : changes) {
                String name = n + "/" + change;
                if (only != null && !only.isEmpty() && !only.equals(name)) {
                    continue;
                }
                int every = change.equals("1") ? n : change.equals("10pct") ? 10 : 1;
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
                try (FlagEvaluator e = FlagEvaluator.builder().poolMin(POOL).poolMax(POOL).build()) {
                    assertThat(e.updateState(configs[0]).isSuccess()).isTrue();
                    e.evaluateOnEveryInstance(keys, ctx);
                    int syncs = n > 1000 ? 7 : 21;
                    List<Long> update = new ArrayList<>();
                    List<Long> recompile = new ArrayList<>();
                    for (int i = 1; i <= syncs; i++) {
                        long start = System.nanoTime();
                        UpdateStateResult r = e.updateState(configs[i % 2]);
                        update.add(System.nanoTime() - start);
                        assertThat(r.isSuccess()).as(r.getError()).isTrue();
                        assertThat(r.getChangedFlags()).hasSize(changed);
                        start = System.nanoTime();
                        e.evaluateOnEveryInstance(keys, ctx);
                        recompile.add(System.nanoTime() - start);
                    }
                    System.gc();
                    Runtime rt = Runtime.getRuntime();
                    System.out.printf("| %d | %s (%d) | %.1f | %.1f | %s | %d | %s |%n", n, change,
                            changed, medianMillis(update), medianMillis(recompile),
                            mib(rt.totalMemory() - rt.freeMemory()), e.recyclePages(),
                            mib(e.maxInstancePages() * 65536L));
                }
            }
        }
    }
}

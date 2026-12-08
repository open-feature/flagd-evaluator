package dev.openfeature.flagd.evaluator.unified;

import dev.openfeature.contrib.tools.flagd.api.Evaluator;

import java.io.IOException;
import java.lang.management.ManagementFactory;
import java.lang.management.MemoryMXBean;
import java.lang.ref.Reference;
import java.nio.file.Files;
import java.nio.file.Paths;

/**
 * M1 — retained memory after loading 10,000 generated flags.
 *
 * <p>Run in a fresh JVM per implementation (the run script does this), so class loading,
 * static caches and JIT state of one implementation cannot leak into the other's numbers.
 *
 * <p>Method:
 * <ol>
 *   <li>Generate the 10k-flag config string first (so it is not part of the delta) and
 *       touch the classes needed to construct the implementation's fixtures.</li>
 *   <li>Baseline: {@link #settledHeapUsed()} — {@code System.gc()} repeated until used heap
 *       (MemoryMXBean) stops shrinking — plus VmRSS from {@code /proc/self/status}.</li>
 *   <li>Construct the implementation (for the WASM evaluator: the pool of N WASM instances,
 *       N = available processors), measure settled heap again ("construct").</li>
 *   <li>{@code setFlagsAndGetChangedKeys(config)}, measure settled heap and RSS again.</li>
 *   <li>Keep the implementation strongly reachable ({@link Reference#reachabilityFence}).</li>
 * </ol>
 * Reported {@code mb} = settled-heap delta baseline → after load (construction + flags), in MiB.
 * On the Endive bytecode backend, WASM linear memory is a Java heap array, so it is included.
 * On Redline native code it is off-heap and shows up only in the RSS delta, which is reported
 * alongside but is noisy (heap growth policy, metaspace, JIT code cache).
 *
 * <p>Output: a single JSON object on stdout.
 */
public final class RetainedMemory {

    private static final int FLAG_COUNT = 10_000;
    private static final double MIB = 1024.0 * 1024.0;

    private RetainedMemory() {
    }

    public static void main(String[] args) throws Exception {
        if (args.length != 1) {
            System.err.println("usage: RetainedMemory <evaluator|flagd-core>");
            System.exit(2);
        }
        String impl = args[0];
        String config = UnifiedFixtures.generatedFlagsJson(FLAG_COUNT);

        long heap0 = settledHeapUsed();
        long rss0 = rssBytes();

        Evaluator evaluator = UnifiedFixtures.create(impl);
        long heap1 = settledHeapUsed();

        evaluator.setFlagsAndGetChangedKeys(config);
        // sanity: generated flags are live
        if (!Boolean.TRUE.equals(evaluator.resolveBooleanValue("flag-" + (FLAG_COUNT - 1), false,
                UnifiedFixtures.smallContext()).getValue())) {
            throw new AssertionError("[" + impl + "] M1: generated flags did not evaluate as expected");
        }
        long heap2 = settledHeapUsed();
        long rss2 = rssBytes();

        Reference.reachabilityFence(evaluator);
        Reference.reachabilityFence(config);

        System.out.printf(java.util.Locale.ROOT,
                "{\"impl\":\"%s\",\"flags\":%d,\"heap_mb_total\":%.3f,\"heap_mb_construct\":%.3f,"
                        + "\"heap_mb_flags\":%.3f,\"rss_mb_total\":%s}%n",
                impl, FLAG_COUNT, (heap2 - heap0) / MIB, (heap1 - heap0) / MIB, (heap2 - heap1) / MIB,
                rss0 < 0 || rss2 < 0 ? "null" : String.format(java.util.Locale.ROOT, "%.3f", (rss2 - rss0) / MIB));
        UnifiedFixtures.close(evaluator);
    }

    /** Used heap after GC has settled (repeat until it stops shrinking, max 10 rounds). */
    static long settledHeapUsed() throws InterruptedException {
        MemoryMXBean mx = ManagementFactory.getMemoryMXBean();
        long prev = Long.MAX_VALUE;
        for (int i = 0; i < 10; i++) {
            System.gc();
            Thread.sleep(100);
            long used = mx.getHeapMemoryUsage().getUsed();
            if (used >= prev) {
                return Math.min(used, prev);
            }
            prev = used;
        }
        return prev;
    }

    /** Resident set size from /proc/self/status (Linux), or -1 if unavailable. */
    static long rssBytes() {
        try {
            for (String line : Files.readAllLines(Paths.get("/proc/self/status"))) {
                if (line.startsWith("VmRSS:")) {
                    String[] parts = line.trim().split("\\s+");
                    return Long.parseLong(parts[1]) * 1024L;
                }
            }
        } catch (IOException | RuntimeException e) {
            // not Linux
        }
        return -1;
    }
}

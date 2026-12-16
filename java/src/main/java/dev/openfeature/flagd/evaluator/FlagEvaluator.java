package dev.openfeature.flagd.evaluator;

import run.endive.runtime.ExportFunction;
import run.endive.runtime.Instance;
import run.endive.runtime.Memory;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.fasterxml.jackson.databind.module.SimpleModule;
import dev.openfeature.flagd.evaluator.jackson.EvaluationResultDeserializer;
import dev.openfeature.flagd.evaluator.jackson.ImmutableMetadataDeserializer;
import dev.openfeature.contrib.tools.flagd.api.Evaluator;
import dev.openfeature.contrib.tools.flagd.api.FlagStoreException;
import dev.openfeature.sdk.ErrorCode;
import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.ImmutableMetadata;
import dev.openfeature.sdk.ProviderEvaluation;
import dev.openfeature.sdk.Value;

import java.nio.ByteBuffer;
import java.nio.ByteOrder;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.time.Duration;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collection;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.IdentityHashMap;
import java.util.LinkedHashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.atomic.AtomicInteger;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.locks.ReentrantLock;
import java.util.function.Consumer;

/**
 * Thread-safe flag evaluator using a pool of flagd-evaluator WASM instances.
 *
 * <p>This class provides a type-safe API for evaluating feature flags using the
 * bundled WASM module. It keeps an elastic pool of WASM instances ({@code poolMin} to
 * {@code poolMax}, see {@link Builder}), so several threads can evaluate in parallel.
 *
 * <p>Pre-evaluated (static/disabled) flags are served lock-free from a volatile
 * snapshot. Targeting flags take a WASM instance from the pool, evaluate, and return it.
 *
 * <p>By default the evaluator runs in compile-cache mode (see {@link Builder#compileCache(boolean)}):
 * the host keeps every targeting flag's definition and each WASM instance compiles a flag on its
 * first use. In stateful mode ({@code compileCache(false)}) every instance holds the parsed flag
 * state instead.
 *
 * <p>Every successful {@link #updateState(String)} creates a new <em>generation</em>: the loaded
 * configuration plus the linear memory new instances are spawned from, without parsing or
 * validating again: in stateful mode a copy of the memory of the instance that loaded it, in
 * compile-cache mode the memory after setup. In stateful mode instances of an older generation
 * are retired when they are returned, so no instance ever serves a mix of two configurations.
 *
 * <p>In compile-cache mode instances hold no flag state and keep serving across updates: an
 * update prepares only the flags that changed, and the instances forget only the compiled flags
 * that changed or went away. An update therefore neither retires nor shrinks instances; an
 * instance is retired only when its memory has grown past its recycle limit or, beyond
 * {@code poolMin}, when it has been idle for the idle timeout.
 *
 * <p>In both modes an instance whose call traps is retired, never returned to the pool. The
 * thread that retires an instance spawns its replacement from the current generation when the
 * pool would otherwise drop below {@code poolMin}, so evaluations do not pay for it.
 *
 * <p>Returns {@link EvaluationResult} objects that contain the resolved value,
 * variant, reason, error information, and metadata.
 *
 * <p><b>Example usage:</b>
 * <pre>{@code
 * FlagEvaluator evaluator = new FlagEvaluator();
 *
 * // Load flag configuration
 * String config = "{\"flags\": {...}}";
 * evaluator.updateState(config);
 *
 * // Evaluate a boolean flag
 * EvaluationContext context = new MutableContext().add("targetingKey", "user-123");
 * EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "my-flag", context);
 * System.out.println("Value: " + result.getValue());
 * System.out.println("Variant: " + result.getVariant());
 * }</pre>
 *
 * <p><b>Thread Safety:</b> This class is thread-safe. Multiple threads can call
 * evaluation methods concurrently with near-linear throughput scaling.
 */
public class FlagEvaluator implements AutoCloseable, Evaluator {

    static final ObjectMapper OBJECT_MAPPER = new ObjectMapper();
    private static final EvaluationContext EMPTY_CONTEXT = new ImmutableContext();
    private static final byte[] EMPTY_BYTES = new byte[0];
    private static final byte[] EMPTY_CONFIG = "{\"flags\":{}}".getBytes(StandardCharsets.UTF_8);
    private static final System.Logger LOGGER = System.getLogger(FlagEvaluator.class.getName());

    // Pre-allocated buffer sizes for WASM memory
    private static final int MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
    private static final int MAX_CONFIG_SIZE = 100 * 1024 * 1024;   // 100MB
    /**
     * The context buffer an instance starts with. It grows on demand up to
     * {@link #MAX_CONTEXT_SIZE}, and only on the instance that needs it: a buffer of
     * {@code MAX_CONTEXT_SIZE} took 16 of an idle instance's ~44 memory pages (#277).
     */
    private static final int CONTEXT_BUFFER_SIZE = 16 * 1024;       // 16KB

    static {
        // Register custom serializers/deserializers with the ObjectMapper
        SimpleModule module = new SimpleModule();
        module.addDeserializer(ImmutableMetadata.class, new ImmutableMetadataDeserializer());
        module.addDeserializer(EvaluationResult.class, new EvaluationResultDeserializer<>());
        OBJECT_MAPPER.registerModule(module);
    }

    /**
     * The {@code cache_bytes} export, which a byte budget needs: a clear error without it,
     * whether the runtime throws for a missing export or returns null.
     */
    private static ExportFunction cacheBytesExport(Instance instance) {
        ExportFunction fn;
        try {
            fn = instance.export("cache_bytes");
        } catch (RuntimeException e) {
            throw noCacheBytes(e);
        }
        if (fn == null) {
            throw noCacheBytes(null);
        }
        return fn;
    }

    private static IllegalStateException noCacheBytes(Throwable cause) {
        return new IllegalStateException("compileCacheBytes needs a WASM module with the cache_bytes export"
                + " (#344); this module has none", cause);
    }

    /**
     * Encapsulates a single WASM instance with its exports and pre-allocated buffers.
     * Each instance has its own linear memory and can evaluate independently.
     */
    private static class WasmInstance {
        final Instance instance;
        /**
         * {@code load_flags_since} (#330): {@code (config_ptr, config_len, known_ptr, known_len)};
         * without records it is {@code load_flags}. Its reuse tokens come from
         * {@code take_load_tokens}; {@code load_flags_since_possible} tells whether it would load.
         * {@code take_load_reduced} (#362) hands over what an incremental load or prepare loaded.
         */
        final ExportFunction loadFlagsSinceFunction;
        final ExportFunction takeLoadTokensFunction;
        final ExportFunction takeLoadReducedFunction;
        final ExportFunction loadPossibleFunction;
        final ExportFunction allocFunction;
        final ExportFunction deallocFunction;
        final Memory memory;
        /**
         * The context buffer in WASM memory: its generation's ({@link Generation#contextBufferPtr}),
         * until {@link #copyContextIn} grows it on this instance.
         */
        long contextBufferPtr;
        int contextBufferSize;
        /**
         * Stateful mode: the generation this instance serves; changed only before the instance
         * joins the pool. Null in compile-cache mode, where an instance serves every generation
         * spawned from {@link #image}: holding the generation would keep its snapshot alive for
         * as long as the instance lives.
         */
        Generation generation;
        /** The memory this instance was spawned from ({@link Generation#memory}). */
        final byte[] image;
        /** Set when a WASM call trapped: the instance is retired instead of returned. */
        boolean trapped;
        /**
         * The argument array of the four-argument evaluation exports ({@code evaluate_by_index_bin},
         * {@code eval_cached_bin}), filled per call instead of a new varargs array (#386); only the
         * instance's owner uses it. No Endive 1.3.0 machine keeps it: the interpreter copies it
         * into the frame's locals, the generated bytecode reads its elements, and Redline passes
         * the elements to the native call (jffi) or spreads them (Panama). Its length must be the
         * export's arity: Redline jffi sizes the native call by {@code args.length}.
         */
        final long[] args4 = new long[4];

        // Binary-result exports (see BinaryResult)
        final ExportFunction evaluateByIndexBinFunction;
        final ExportFunction binaryMessageFunction;
        final ExportFunction evaluateByIndexBatchFunction;

        // Compile-cache exports (null when compile-cache mode is off)
        final ExportFunction prepareFlagsFunction;
        final ExportFunction evalCachedBinFunction;
        final ExportFunction evalCompileBinFunction;
        final ExportFunction clearCacheFunction;
        final ExportFunction cacheLenFunction;
        final ExportFunction cacheBytesFunction;
        final ExportFunction evalCachedBatchFunction;
        final ExportFunction forgetCachedFunction;
        // Compile-cache bookkeeping, touched only by the thread that has this instance checked
        // out. The cache is keyed by payload hash (a content address), so it survives updates:
        // cacheCount is how many flags it holds (an upper bound after a forget), forgotEpoch the
        // forget-log epoch it has applied (see ForgetLog), and staleCompiled the hashes it
        // compiled from a snapshot an update replaced meanwhile, forgotten on its next tidyCache
        // (see noteCompiled).
        int cacheCount;
        /** Estimated compiled bytes of the cache, read from the module only with a byte budget. */
        long cacheBytes;
        /** Whether the last {@code compileOn} added the flag to the cache. */
        boolean compiled;
        long forgotEpoch;
        long[] staleCompiled = new long[0];
        int staleCount;
        // The ids of a batch evaluation in WASM memory (allocated on first use, grown
        // geometrically, kept by the instance).
        long batchPtr;
        int batchCap;

        // Host-side buffers, used only by the thread that has this instance checked out: the
        // context document before its copy into WASM memory, and the error message of a result.
        final ContextWriter context = new ContextWriter(4096);
        byte[] result = new byte[256];

        /**
         * {@code cacheBytes}: whether a compile-cache byte budget is set. Only then is the
         * {@code cache_bytes} export (#344) bound, so a module built before it still works
         * without a budget.
         */
        WasmInstance(Instance instance, boolean compileCache, boolean cacheBytes, Generation generation,
                     long contextBufferPtr, int contextBufferSize) {
            this.instance = instance;
            this.generation = compileCache ? null : generation;
            this.image = generation.memory;
            this.loadFlagsSinceFunction = instance.export("load_flags_since");
            this.takeLoadTokensFunction = instance.export("take_load_tokens");
            this.takeLoadReducedFunction = instance.export("take_load_reduced");
            this.loadPossibleFunction = instance.export("load_flags_since_possible");
            this.allocFunction = instance.export("alloc");
            this.deallocFunction = instance.export("dealloc");
            this.memory = instance.memory();

            this.evaluateByIndexBinFunction = instance.export("evaluate_by_index_bin");
            this.binaryMessageFunction = instance.export("binary_result_message");
            this.evaluateByIndexBatchFunction = instance.export("evaluate_by_index_batch_bin");

            this.prepareFlagsFunction = compileCache ? instance.export("prepare_flags_since") : null;
            this.evalCachedBinFunction = compileCache ? instance.export("eval_cached_bin") : null;
            this.evalCompileBinFunction = compileCache ? instance.export("eval_compile_bin") : null;
            this.clearCacheFunction = compileCache ? instance.export("clear_cache") : null;
            this.cacheLenFunction = compileCache ? instance.export("cache_len") : null;
            this.cacheBytesFunction = compileCache && cacheBytes ? cacheBytesExport(instance) : null;
            this.evalCachedBatchFunction = compileCache ? instance.export("eval_cached_batch_bin") : null;
            this.forgetCachedFunction = compileCache ? instance.export("forget_cached") : null;

            this.contextBufferPtr = contextBufferPtr;
            this.contextBufferSize = contextBufferSize;
        }
    }

    /**
     * One loaded and validated configuration: its host-side snapshot and the linear memory every
     * instance of this generation starts from ({@code pages} WASM pages, copied byte for byte).
     *
     * <p>The memory is taken while the instance is idle: after setup (generation 0), after a
     * successful {@code load_flags} on a loader spawned from the loader base (stateful
     * mode), or reused from the previous generation in
     * compile-cache mode, where instances hold no flag state. The module's only mutable global,
     * {@code __stack_pointer}, is back at its initial value between calls, so the memory is the
     * whole state.
     */
    private static final class Generation {
        final long id;
        final byte[] memory;
        final int pages;
        /**
         * The page count an instance is recycled against: {@code pages}, or in compile-cache mode
         * the larger of {@code pages} and the pages {@code prepare_flags} needed for this
         * generation, so instances holding a large compile cache are not retired over and over.
         */
        final int recyclePages;
        /**
         * The context buffer in {@code memory}: the snapshot source's, so instances spawned from
         * this generation start with a buffer that is allocated in their memory (#277).
         */
        final long contextBufferPtr;
        final int contextBufferSize;
        final CacheSnapshot cache;
        /** The update that created this generation (null for generation 0); set before publishing. */
        UpdateStateResult result;
        /**
         * Compile-cache mode: the memory per flag of the last whole prepare, in pages; an
         * incremental update scales it to its merged set for the recycle reference. Set before
         * publishing.
         */
        double prepPagesPerFlag = DEFAULT_PREPARE_PAGES_PER_FLAG;
        /**
         * Compile-cache mode: the compiled hashes this update leaves unused, which the instances
         * forget once it is published ({@code forgetAll}: most of them, so they clear instead).
         * Read by the updater only.
         */
        long[] forget;
        boolean forgetAll;
        /**
         * Stateful mode (#330): the reuse token record of each flag, by index (24 bytes each; empty:
         * the next update loads whole), sent back to {@code load_flags_since} as {@code known}.
         * Read and changed under the update lock only. Set before publishing.
         */
        byte[] tokens = NO_TOKENS;
        /**
         * What the update that made this generation loaded, for Strict to validate before the
         * publish: the reduced configuration of an incremental load or prepare
         * ({@code take_load_reduced}, #362), or null after a whole one (the whole configuration is
         * validated then). Cleared before publishing.
         */
        byte[] reduced;
        /**
         * Stateful mode: the image size (pages) and flag count of the last whole load, which bound
         * an incremental load's memory (see {@link FlagEvaluator#pageLimit}). Set before publishing.
         */
        int wholePages;
        int wholeFlags;

        Generation(long id, byte[] memory, int pages, long contextBufferPtr, int contextBufferSize,
                   CacheSnapshot cache) {
            this(id, memory, pages, pages, contextBufferPtr, contextBufferSize, cache);
        }

        Generation(long id, byte[] memory, int pages, int recyclePages, long contextBufferPtr,
                   int contextBufferSize, CacheSnapshot cache) {
            this.id = id;
            this.memory = memory;
            this.pages = pages;
            this.recyclePages = recyclePages;
            this.contextBufferPtr = contextBufferPtr;
            this.contextBufferSize = contextBufferSize;
            this.cache = cache;
        }
    }

    /**
     * Immutable snapshot of host-side caches. Replaced atomically on updateState.
     */
    private static class CacheSnapshot {
        final long generation;
        final Map<String, EvaluationResult<Object>> preEvaluated;
        final Map<String, Set<String>> requiredContextKeys;
        final Map<String, Integer> flagIndices;
        /** Flag-set metadata without {@code $} keys, unmodifiable: what {@code getFlagSetMetadata()} returns. */
        final Map<String, Object> flagSetMetadata;
        /**
         * Per flag of the configuration (stateful mode: every indexed flag; compile-cache mode:
         * every flag with known required keys): everything the hot path needs, in one lookup.
         */
        final Map<String, FlagPlan> plans;
        /** Flag-set metadata without internal {@code $} keys, returned with FLAG_NOT_FOUND. */
        final ImmutableMetadata notFoundMetadata;

        // Compile-cache mode only (null otherwise): the host-held "cold storage".
        /** Targeting flags by key: content hash plus the payload an instance compiles on a miss. */
        final Map<String, CompiledFlagEntry> cacheFlags;
        /**
         * Definition hash of every flag (including pre-evaluated ones), both modes: the next
         * update's changedFlags are computed against it. Null before the first configuration.
         */
        final Map<String, String> hashes;
        /**
         * Compile-cache mode: the reuse token of each flag that has one, as the record
         * {@code prepare_flags_since} takes back (empty otherwise). Set before publishing.
         */
        Map<String, byte[]> reuse = Collections.emptyMap();
        /**
         * Compile-cache mode: flags without a reuse token, prepared again on every update. Set
         * before publishing.
         */
        List<String> untokened = Collections.emptyList();

        CacheSnapshot(long generation,
                      Map<String, EvaluationResult<Object>> preEvaluated,
                      Map<String, Set<String>> requiredContextKeys,
                      Map<String, Integer> flagIndices,
                      Map<String, Object> flagSetMetadata) {
            this(generation, preEvaluated, requiredContextKeys, flagIndices, flagSetMetadata, null, null, null, null);
        }

        CacheSnapshot(long generation,
                      Map<String, EvaluationResult<Object>> preEvaluated,
                      Map<String, Set<String>> requiredContextKeys,
                      Map<String, Integer> flagIndices,
                      Map<String, Object> flagSetMetadata,
                      Map<String, CompiledFlagEntry> cacheFlags,
                      Map<String, String> hashes,
                      ImmutableMetadata notFoundMetadata,
                      Map<String, BinaryResult.Flag> binaryFlags) {
            this.generation = generation;
            this.preEvaluated = preEvaluated;
            this.requiredContextKeys = requiredContextKeys;
            this.flagIndices = flagIndices;
            this.flagSetMetadata = flagSetMetadata;
            this.plans = buildPlans(requiredContextKeys, flagIndices, binaryFlags);
            this.cacheFlags = cacheFlags;
            this.hashes = hashes;
            this.notFoundMetadata = notFoundMetadata;
        }

        private static Map<String, FlagPlan> buildPlans(
                Map<String, Set<String>> requiredContextKeys, Map<String, Integer> flagIndices,
                Map<String, BinaryResult.Flag> binaryFlags) {
            Set<String> keys = new HashSet<>(flagIndices.keySet());
            keys.addAll(requiredContextKeys.keySet());
            if (keys.isEmpty()) {
                return Collections.emptyMap();
            }
            Map<String, FlagPlan> plans = new HashMap<>(keys.size() * 2);
            for (String key : keys) {
                Integer index = flagIndices.get(key);
                Set<String> required = requiredContextKeys.get(key);
                plans.put(key, new FlagPlan(index != null ? index : -1,
                        required != null ? new ContextWriter.Plan(required) : null,
                        binaryFlags != null ? binaryFlags.get(key) : null));
            }
            return plans;
        }

        /** The flags laid out for {@code evaluateAll}, built on first use (a benign race may build it twice). */
        private volatile BatchList batch;

        BatchList batchList() {
            BatchList b = batch;
            if (b == null) {
                b = BatchList.build(this);
                batch = b;
            }
            return b;
        }

        static final CacheSnapshot EMPTY = new CacheSnapshot(
            0, Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap());
    }

    /**
     * A snapshot's flags laid out for {@code evaluateAll}: the host-answered ones, and the ones
     * that need WASM in batch order with their ids (little-endian u64 hashes in compile-cache
     * mode, u32 indices in stateful mode), compile-cache entries and plans.
     */
    private static final class BatchList {
        final String[] staticKeys;
        final String[] keys;
        final byte[] ids;
        /** Compile-cache mode: each item's entry (null in stateful mode). */
        final CompiledFlagEntry[] entries;
        /** Each item's plan (context filter, index, variant table); may be null in compile-cache mode. */
        final FlagPlan[] plans;

        private BatchList(String[] staticKeys, String[] keys, byte[] ids, CompiledFlagEntry[] entries,
                          FlagPlan[] plans) {
            this.staticKeys = staticKeys;
            this.keys = keys;
            this.ids = ids;
            this.entries = entries;
            this.plans = plans;
        }

        static BatchList build(CacheSnapshot snap) {
            String[] staticKeys = snap.preEvaluated.keySet().toArray(new String[0]);
            Arrays.sort(staticKeys);
            List<String> keyList = new ArrayList<>();
            if (snap.cacheFlags != null) {
                keyList.addAll(snap.cacheFlags.keySet());
                Collections.sort(keyList);
            } else {
                for (String k : snap.flagIndices.keySet()) {
                    if (!snap.preEvaluated.containsKey(k)) {
                        keyList.add(k);
                    }
                }
                keyList.sort((a, b) -> Integer.compare(snap.flagIndices.get(a), snap.flagIndices.get(b)));
            }
            String[] keys = keyList.toArray(new String[0]);
            boolean cached = snap.cacheFlags != null;
            ByteBuffer ids = ByteBuffer.allocate(keys.length * (cached ? 8 : 4)).order(ByteOrder.LITTLE_ENDIAN);
            CompiledFlagEntry[] entries = cached ? new CompiledFlagEntry[keys.length] : null;
            FlagPlan[] plans = new FlagPlan[keys.length];
            for (int i = 0; i < keys.length; i++) {
                plans[i] = snap.plans.get(keys[i]);
                if (cached) {
                    entries[i] = snap.cacheFlags.get(keys[i]);
                    ids.putLong(entries[i].hash);
                } else {
                    ids.putInt(snap.flagIndices.get(keys[i]));
                }
            }
            return new BatchList(staticKeys, keys, ids.array(), entries, plans);
        }
    }

    /**
     * Host-side data for one flag: its {@code evaluate_by_index_bin} index (-1 in compile-cache
     * mode), the precomputed parts of its context document (null when its required context keys
     * are unknown: the whole context is sent), and its variant table entry (null in compile-cache
     * mode, which uses the entry of its {@link CompiledFlagEntry}).
     */
    private static final class FlagPlan {
        final int index;
        final ContextWriter.Plan context;
        final BinaryResult.Flag binary;

        FlagPlan(int index, ContextWriter.Plan context, BinaryResult.Flag binary) {
            this.index = index;
            this.context = context;
            this.binary = binary;
        }
    }

    /**
     * A targeting flag in compile-cache mode: its 64-bit content hash (the instance-side cache
     * key) and the UTF-8 payload (canonical rule with {@code $ref}s resolved, variants, default
     * variant and merged metadata) that {@code eval_compile_bin} compiles on a miss, plus the
     * variant table entry built from that payload.
     */
    private static final class CompiledFlagEntry {
        final long hash;
        final byte[] payload;
        final BinaryResult.Flag binary;

        CompiledFlagEntry(long hash, byte[] payload, BinaryResult.Flag binary) {
            this.hash = hash;
            this.payload = payload;
            this.binary = binary;
        }
    }

    /** Default {@link Builder#poolMin(int)}. */
    static final int DEFAULT_POOL_MIN = 2;
    /**
     * Default {@link Builder#poolMax(int)}, before it is raised to {@code poolMin}: the number of
     * processors available to the JVM, read when the evaluator is built. It honours container CPU
     * limits and {@code -XX:ActiveProcessorCount}.
     */
    static int defaultPoolMax() {
        return Runtime.getRuntime().availableProcessors();
    }
    /** Default {@link Builder#compileCache(boolean)}. */
    static final boolean DEFAULT_COMPILE_CACHE = true;
    /** Default {@link Builder#idleTimeout(Duration)}. */
    static final Duration DEFAULT_IDLE_TIMEOUT = Duration.ofSeconds(60);
    /** A returned instance whose memory exceeds this many times its generation's is retired. */
    private static final int RECYCLE_FACTOR = 2;
    /**
     * Pages an instance may grow by, on top of {@value #RECYCLE_FACTOR} times its recycle
     * reference (2 MiB). It was sized for the flag schema the evaluator module used to compile on
     * an instance's first load; since #348 the schema lives in the separate validator module, and
     * the allowance stays as headroom for an instance's working memory (evaluation buffers, a
     * grown context buffer). With the 16 KiB context buffer a fresh instance is small enough
     * that, without it, an instance would be retired over and over for ordinary growth (#277).
     */
    static final int VALIDATION_ALLOWANCE_PAGES = (2 * 1024 * 1024) / (64 * 1024);
    /**
     * The memory per flag a prepare is assumed to need, in pages, when no whole prepare of at
     * least {@value #MIN_FLAGS_TO_MEASURE} flags measured it: a compiled flag's allowance (4 KiB),
     * as in Go.
     */
    private static final double DEFAULT_PREPARE_PAGES_PER_FLAG = 4096.0 / (64 * 1024);
    /** Fewer flags than this do not tell a prepare's per-flag memory from its fixed part. */
    private static final int MIN_FLAGS_TO_MEASURE = 100;

    // Compile-cache mode: the hashes the instances forget after an update (see ForgetLog)
    private final ForgetLog forgets = new ForgetLog();

    // Elastic pool of WASM instances, lock-free with per-thread affinity (see InstancePool)
    private final InstancePool<WasmInstance> pool;

    // The generation new instances are spawned at; its CacheSnapshot is what evaluations read
    // first. Replaced atomically on updateState.
    private volatile Generation current;

    /** The memory update loaders are spawned from (see {@link #loaderBase()}); under the update lock. */
    private Generation loaderBase;

    /**
     * The validator module's memory after a warm-up validation (see {@link #validatorImage()}):
     * every validation runs on a throwaway validator instance spawned from it. Built at
     * construction in {@link ValidationMode#STRICT}, on the background worker's first job in
     * {@link ValidationMode#PERMISSIVE}, never in {@link ValidationMode#OFF}.
     */
    private volatile ValidatorImage validatorImage;
    private final Object validatorImageLock = new Object();
    // Validator instances created (warm-up included), for tests
    private final AtomicInteger validatorInstances = new AtomicInteger();
    // Strict: test hook that receives the bytes each validation validates
    private volatile Consumer<byte[]> strictValidated;

    /** Bytes of a reuse token record. */
    private static final int TOKEN_RECORD = 24;
    private static final byte[] NO_TOKENS = new byte[0];

    // Stateful mode (#330): updates that loaded only the changed flags, and attempts that failed
    // with an error (each then loaded the whole configuration), with the last error.
    private final AtomicLong incrementalLoads = new AtomicLong();
    private final AtomicLong incrementalErrors = new AtomicLong();
    private volatile String lastIncrementalError;

    // Set by close(); every evaluation and update then throws IllegalStateException
    private volatile boolean closed;

    // Serializes updateState calls
    private final ReentrantLock updateLock = new ReentrantLock();

    // Permissive mode: the background validation (see scheduleValidation)
    private final ValidationMode validationMode;
    private final Consumer<ValidationWarnings> warningHandler;
    // Guards pendingValidation and validationWorker
    private final Object validationLock = new Object();
    // The latest successful update not yet validated (latest wins)
    private PendingValidation pendingValidation;
    // The one worker thread, while it runs; it exits when nothing is pending
    private Thread validationWorker;
    // Counts successful updates (written under the update lock): a validation reports only
    // while its update is still the latest
    private volatile long updateSeq;
    // SHA-256 of the configuration of the latest update queued for validation (under the update
    // lock): an identical configuration is neither validated nor reported again
    private byte[] lastValidatedHash;
    // Test hook: runs on the worker after it took a validation, before it validates
    private volatile Runnable beforeValidate;

    // Compile-cache mode (see Builder#compileCache)
    private final boolean compileCache;
    private final int compileCacheLimit;
    private final long compileCacheBytes;
    // Instances run on the generated bytecode instead of Redline native code (tests)
    private final boolean bytecode;

    /**
     * Creates a new flag evaluator with strict validation mode, the default pool and the compile
     * cache.
     */
    public FlagEvaluator() {
        this(ValidationMode.STRICT);
    }

    /**
     * Creates a new flag evaluator with the specified validation mode, the default pool and the
     * compile cache.
     *
     * @param validationMode the validation mode to use
     */
    public FlagEvaluator(ValidationMode validationMode) {
        this(validationMode, null, DEFAULT_POOL_MIN, Math.max(defaultPoolMax(), DEFAULT_POOL_MIN),
                DEFAULT_IDLE_TIMEOUT, DEFAULT_COMPILE_CACHE, 0, 0L, false);
    }

    private FlagEvaluator(ValidationMode validationMode, Consumer<ValidationWarnings> warningHandler, int poolMin,
                          int poolMax, Duration idleTimeout, boolean compileCache, int compileCacheLimit,
                          long compileCacheBytes, boolean bytecode) {
        if (validationMode == null) {
            throw new IllegalArgumentException("validationMode must not be null");
        }
        if (compileCacheLimit < 0) {
            throw new IllegalArgumentException("Compile cache limit must be >= 0, got " + compileCacheLimit);
        }
        if (compileCacheBytes < 0) {
            throw new IllegalArgumentException("Compile cache bytes must be >= 0, got " + compileCacheBytes);
        }
        if (idleTimeout == null || idleTimeout.isNegative()) {
            throw new IllegalArgumentException("idleTimeout must be >= 0, got " + idleTimeout);
        }
        this.validationMode = validationMode;
        this.warningHandler = warningHandler != null ? warningHandler : FlagEvaluator::logWarnings;
        this.compileCache = compileCache;
        this.compileCacheLimit = compileCacheLimit;
        this.compileCacheBytes = compileCacheBytes;
        this.bytecode = bytecode;
        this.pool = new InstancePool<>(new InstancePool.Lifecycle<WasmInstance>() {
            @Override
            public WasmInstance spawn() {
                return FlagEvaluator.this.spawn();
            }

            @Override
            public boolean reusable(WasmInstance inst) {
                return FlagEvaluator.this.reusable(inst);
            }

            @Override
            public boolean current(WasmInstance inst) {
                return FlagEvaluator.this.isCurrent(inst, current);
            }

            @Override
            public void retire(WasmInstance inst) {
                inst.instance.close();
            }
        }, poolMin, poolMax, saturatedNanos(idleTimeout));

        // Strict validates every update on the validator module: load it (class, native code) and
        // warm it up on another thread while the evaluator module is set up (#348).
        Thread validatorSetup = null;
        Throwable[] validatorFailure = new Throwable[1];
        if (validationMode == ValidationMode.STRICT) {
            validatorSetup = new Thread(() -> {
                try {
                    validatorImage();
                } catch (Throwable e) {
                    validatorFailure[0] = e;
                }
            }, "flagd-evaluator-validator-setup");
            validatorSetup.setDaemon(true);
            validatorSetup.start();
        }

        try {
            // Setup: one instance with the context buffer, whose memory is generation 0. It
            // becomes the pool's first instance.
            Instance instance = newInstance(bytecode);
            long contextBufferPtr = instance.export("alloc").apply(CONTEXT_BUFFER_SIZE)[0];
            this.current = snapshot(instance.memory(), contextBufferPtr, CONTEXT_BUFFER_SIZE, 0,
                    CacheSnapshot.EMPTY);
            WasmInstance first;
            try {
                first = new WasmInstance(instance, compileCache, compileCacheBytes > 0, current, contextBufferPtr,
                        CONTEXT_BUFFER_SIZE);
            } catch (RuntimeException | Error e) {
                instance.close();
                throw e;
            }
            pool.adopt(first);
            pool.fill();
        } catch (RuntimeException | Error e) {
            joinQuietly(validatorSetup);
            pool.close();
            throw e;
        }
        if (validatorSetup != null) {
            joinQuietly(validatorSetup);
            Throwable failure = validatorFailure[0];
            if (failure != null) {
                pool.close();
                if (failure instanceof IllegalStateException) {
                    throw (IllegalStateException) failure;
                }
                throw new IllegalStateException("Failed to set up the schema validator (flagd_validator.wasm): "
                        + failure, failure);
            }
        }
    }

    private static void joinQuietly(Thread thread) {
        if (thread == null) {
            return;
        }
        boolean interrupted = false;
        while (thread.isAlive()) {
            try {
                thread.join();
            } catch (InterruptedException e) {
                interrupted = true;
            }
        }
        if (interrupted) {
            Thread.currentThread().interrupt();
        }
    }

    /** The exports the validator module ({@code flagd_validator.wasm}) must have (#348). */
    static final List<String> VALIDATOR_EXPORTS =
            List.of("memory", "alloc", "dealloc", "validate_flags");

    /** The validator module's memory after a warm-up validation, and its page count. */
    private static final class ValidatorImage {
        final byte[] memory;
        final int pages;

        ValidatorImage(byte[] memory, int pages) {
            this.memory = memory;
            this.pages = pages;
        }
    }

    /**
     * The validator image, made on first use: a validator instance checked for its exports and
     * imports, warmed up with one {@code validate_flags} of an empty configuration (which compiles
     * the flag schema into its memory), and copied.
     *
     * @throws IllegalStateException if the module imports something or lacks an export
     */
    private ValidatorImage validatorImage() {
        ValidatorImage image = validatorImage;
        if (image != null) {
            return image;
        }
        synchronized (validatorImageLock) {
            if (closed) {
                // close() dropped the image; a closed evaluator builds none (the worker can still
                // be on its first job).
                throw new IllegalStateException("evaluator is closed");
            }
            if (validatorImage == null) {
                Instance instance = newValidatorInstance();
                try {
                    checkValidatorModule(instance);
                    if (!validateOn(instance, EMPTY_CONFIG).path("valid").asBoolean(false)) {
                        throw new IllegalStateException(
                                "flagd_validator.wasm reported the empty configuration invalid");
                    }
                    Memory memory = instance.memory();
                    int pages = memory.pages();
                    validatorImage = new ValidatorImage(memory.readBytes(0, Memory.bytes(pages)), pages);
                } catch (EvaluatorException e) {
                    throw new IllegalStateException("Failed to set up the schema validator (flagd_validator.wasm): "
                            + e.getMessage(), e);
                } finally {
                    instance.close();
                }
            }
            return validatorImage;
        }
    }

    /** Fails with an error naming flagd_validator.wasm when the module imports something or lacks an export. */
    private static void checkValidatorModule(Instance instance) {
        if (instance.module().importSection().importCount() != 0) {
            throw new IllegalStateException("flagd_validator.wasm must not import anything");
        }
        Set<String> exports = new HashSet<>();
        var section = instance.module().exportSection();
        for (int i = 0; i < section.exportCount(); i++) {
            exports.add(section.getExport(i).name());
        }
        for (String name : VALIDATOR_EXPORTS) {
            if (!exports.contains(name)) {
                throw new IllegalStateException("flagd_validator.wasm does not export " + name);
            }
        }
    }

    private Instance newValidatorInstance() {
        validatorInstances.incrementAndGet();
        return bytecode ? WasmRuntime.createValidatorBytecodeInstance() : WasmRuntime.createValidatorInstance();
    }

    /** A throwaway validator instance spawned from the validator image. */
    private Instance spawnValidator(ValidatorImage image) {
        Instance instance = newValidatorInstance();
        try {
            Memory memory = instance.memory();
            int grow = image.pages - memory.pages();
            if (grow > 0 && memory.grow(grow) < 0) {
                throw new IllegalStateException("Cannot grow WASM memory to " + image.pages + " pages");
            }
            memory.write(0, image.memory);
        } catch (RuntimeException | Error e) {
            instance.close();
            throw e;
        }
        return instance;
    }

    /** Validator instances this evaluator created, the warm-up one included (tests). */
    int validatorInstances() {
        return validatorInstances.get();
    }

    /** Sets a hook that receives the bytes each Strict validation validates (tests). */
    void onStrictValidate(Consumer<byte[]> hook) {
        this.strictValidated = hook;
    }

    private static long saturatedNanos(Duration d) {
        try {
            return d.toNanos();
        } catch (ArithmeticException e) {
            return Long.MAX_VALUE;
        }
    }

    /**
     * Returns a builder for a {@link FlagEvaluator} with non-default options, such as the
     * pool bounds or stateful mode.
     *
     * <pre>{@code
     * FlagEvaluator evaluator = FlagEvaluator.builder()
     *     .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
     *     .poolMin(2)
     *     .poolMax(8)
     *     .compileCache(false)
     *     .build();
     * }</pre>
     *
     * @return a new builder with the defaults of {@link #FlagEvaluator()}
     */
    public static Builder builder() {
        return new Builder();
    }

    /**
     * Builder for {@link FlagEvaluator}. Defaults: strict validation, 2 instances growing to
     * the processor count (at least {@code poolMin}), idle timeout 60 s, compile cache on.
     */
    public static final class Builder {
        private ValidationMode validationMode = ValidationMode.STRICT;
        private Consumer<ValidationWarnings> validationWarningHandler;
        private int poolMin = DEFAULT_POOL_MIN;
        private Integer poolMax;
        private Duration idleTimeout = DEFAULT_IDLE_TIMEOUT;
        private boolean compileCache = DEFAULT_COMPILE_CACHE;
        private int compileCacheLimit;
        private long compileCacheBytes;
        private boolean bytecode;

        private Builder() {
        }

        /**
         * Sets the validation mode (default {@link ValidationMode#STRICT}).
         *
         * @param validationMode the validation mode
         * @return this builder
         */
        public Builder validationMode(ValidationMode validationMode) {
            if (validationMode == null) {
                throw new IllegalArgumentException("validationMode must not be null");
            }
            this.validationMode = validationMode;
            return this;
        }

        /**
         * Sets the handler of the schema errors that the background validation of
         * {@link ValidationMode#PERMISSIVE} finds (default: logged at {@code WARNING} to the
         * {@link System.Logger} named after {@link FlagEvaluator}). It is called on the evaluator's
         * validation thread, only when a configuration that was loaded is invalid and no later
         * update has succeeded since, and never after {@link FlagEvaluator#close()} returned. An
         * exception it throws is logged. Unused in the other modes.
         *
         * @param handler the handler
         * @return this builder
         */
        public Builder validationWarningHandler(Consumer<ValidationWarnings> handler) {
            if (handler == null) {
                throw new IllegalArgumentException("validationWarningHandler must not be null");
            }
            this.validationWarningHandler = handler;
            return this;
        }

        /**
         * Sets the number of WASM instances created up front and kept when idle (default 2).
         *
         * @param poolMin at least 1
         * @return this builder
         */
        public Builder poolMin(int poolMin) {
            this.poolMin = poolMin;
            return this;
        }

        /**
         * Sets the most WASM instances the pool grows to under sustained contention. The
         * default is {@code Runtime.availableProcessors()}, which honours container CPU limits,
         * and at least {@code poolMin}: 2 on a single-CPU host with the default minimum. The pool grows by one instance when a caller
         * has waited 50 µs for a free instance.
         *
         * @param poolMax at least {@code poolMin}
         * @return this builder
         */
        public Builder poolMax(int poolMax) {
            this.poolMax = poolMax;
            return this;
        }

        /**
         * Sets how long an instance beyond {@code poolMin} may stay unused before it is retired
         * (default 60 s). The check runs whenever an instance is taken or returned.
         *
         * @param idleTimeout not negative
         * @return this builder
         */
        public Builder idleTimeout(Duration idleTimeout) {
            this.idleTimeout = idleTimeout;
            return this;
        }

        /**
         * Selects compile-cache mode (default on) or, with {@code false}, stateful mode.
         *
         * <p>With the cache, {@link FlagEvaluator#updateState(String)} validates and parses the
         * configuration once, on a single WASM instance, and the host keeps every targeting
         * flag's definition ("cold storage"). WASM instances hold no flag state: each compiles a
         * flag the first time it evaluates it and serves later calls from its own cache. Static,
         * disabled and constant-folded flags and unknown flags are answered on the host. This
         * makes updates cheaper and keeps memory proportional to the flags actually evaluated,
         * at the cost of one compilation per flag and instance on first use.
         *
         * <p>In stateful mode every WASM instance holds the parsed flag state: the instance that
         * loads a configuration becomes the snapshot new instances are spawned from.
         *
         * @param compileCache whether to use the compile cache
         * @return this builder
         */
        public Builder compileCache(boolean compileCache) {
            this.compileCache = compileCache;
            return this;
        }

        /**
         * With {@link #compileCache(boolean)}: the most flags one instance keeps compiled
         * (default 0 = unbounded). When an instance reaches the limit it clears its cache
         * before compiling the next flag.
         *
         * @param compileCacheLimit the per-instance limit, 0 for none
         * @return this builder
         */
        public Builder compileCacheLimit(int compileCacheLimit) {
            this.compileCacheLimit = compileCacheLimit;
            return this;
        }

        /**
         * With {@link #compileCache(boolean)}: a byte budget for one instance's compile cache, by
         * the module's estimate of the compiled size (each flag, plus each distinct rule once:
         * flags with the same rule share it). Default 0 = unbounded. When an instance reaches it,
         * it clears its cache before compiling the next flag, so a cache exceeds it by at most one
         * flag's rule. Applies alongside {@link #compileCacheLimit(int)}: either one clears it.
         *
         * @param compileCacheBytes the per-instance budget in bytes, 0 for none
         * @return this builder
         */
        public Builder compileCacheBytes(long compileCacheBytes) {
            this.compileCacheBytes = compileCacheBytes;
            return this;
        }

        /**
         * Run on the generated JVM bytecode, never on Redline native code. For tests. In the
         * bytecode artifact every instance runs on the bytecode, so {@code true} and {@code false}
         * are the same, and tests parameterized over it run the same configuration twice there.
         */
        Builder bytecode(boolean bytecode) {
            this.bytecode = bytecode;
            return this;
        }

        /**
         * Creates the evaluator.
         *
         * @return a new {@link FlagEvaluator}
         */
        public FlagEvaluator build() {
            int max = poolMax != null ? poolMax : Math.max(defaultPoolMax(), poolMin);
            return new FlagEvaluator(validationMode, validationWarningHandler, poolMin, max, idleTimeout,
                    compileCache, compileCacheLimit, compileCacheBytes, bytecode);
        }
    }

    /**
     * Instantiates the module: Redline native code where available, reusing the native code that
     * {@link CompiledEvaluator} loads once per JVM (each instance still maps its own copy), else
     * the generated bytecode.
     */
    private static Instance newInstance(boolean bytecode) {
        return bytecode ? WasmRuntime.createBytecodeInstance() : WasmRuntime.createInstance();
    }

    /**
     * Copies an idle instance's linear memory into a new generation, with the instance's context
     * buffer (pointer and size).
     */
    private static Generation snapshot(Memory memory, long contextBufferPtr, int contextBufferSize, long id,
                                       CacheSnapshot cache) {
        int pages = memory.pages();
        return new Generation(id, memory.readBytes(0, Memory.bytes(pages)), pages, contextBufferPtr,
                contextBufferSize, cache);
    }

    /**
     * Spawns an instance at the current generation: instantiates the module, grows its memory to
     * the generation's size and writes the generation's memory into it. No parsing, no
     * validation.
     */
    private WasmInstance spawn() {
        return spawn(current);
    }

    /** Spawns an instance at {@code gen}, as {@link #spawn()} does at the current generation. */
    private WasmInstance spawn(Generation gen) {
        Instance instance = newInstance(bytecode);
        try {
            Memory memory = instance.memory();
            int grow = gen.pages - memory.pages();
            if (grow > 0 && memory.grow(grow) < 0) {
                throw new IllegalStateException("Cannot grow WASM memory to " + gen.pages + " pages");
            }
            memory.write(0, gen.memory);
        } catch (RuntimeException | Error e) {
            instance.close();
            throw e;
        }
        WasmInstance inst;
        try {
            inst = new WasmInstance(instance, compileCache, compileCacheBytes > 0, gen,
                    gen.contextBufferPtr, gen.contextBufferSize);
        } catch (RuntimeException | Error e) {
            instance.close();
            throw e;
        }
        inst.forgotEpoch = forgets.epoch(); // an empty cache: nothing to forget
        return inst;
    }

    /**
     * Whether an instance belongs to generation {@code gen}: in stateful mode it is of that very
     * generation; in compile-cache mode, where instances hold no flag state and their compile
     * caches survive updates, it was spawned from the same memory. Reads only fields fixed before
     * the instance joined the pool, so another thread may call it while the instance is in use.
     */
    private boolean isCurrent(WasmInstance inst, Generation gen) {
        return compileCache ? inst.image == gen.memory : inst.generation == gen;
    }

    /**
     * Whether a free instance may serve again: it is at the current generation and its memory has
     * not grown past {@value #RECYCLE_FACTOR} times its generation's recycle reference plus
     * {@link #VALIDATION_ALLOWANCE_PAGES} (WASM memory never shrinks; retiring is the only way to
     * give it back). The reference is the current generation's page count; in compile-cache mode,
     * the larger of that and the pages a whole prepare needs for the generation's flags. Only the
     * instance's owner calls it: it reads the trap flag and the memory size, which a call on
     * another thread could change.
     */
    private boolean reusable(WasmInstance inst) {
        Generation gen = current;
        return !inst.trapped
                && isCurrent(inst, gen)
                && inst.memory.pages() <= RECYCLE_FACTOR * gen.recyclePages + VALIDATION_ALLOWANCE_PAGES;
    }

    /** Returns an instance to the pool, or retires it when a call on it trapped. */
    private void release(WasmInstance inst) {
        if (inst.trapped) {
            pool.retire(inst);
        } else {
            pool.put(inst);
        }
    }

    /**
     * Updates the flag state.
     *
     * <p>The config string is passed directly to the WASM module, which handles
     * format detection and any necessary conversion internally. Both JSON and YAML
     * flag configurations are accepted.
     *
     * <p>The configuration is loaded on one new instance, spawned from the loader base (set up,
     * with an empty configuration loaded once), so the new generation's memory
     * holds this load and nothing of earlier ones (#309). The changed flags are computed on the
     * host: added, removed, or a different definition hash than in the current generation. On
     * failure the instance is retired and the current generation keeps serving. On success the
     * new generation is published with one volatile write. Stateful mode: the loader's memory
     * becomes the new generation and instances of the previous one are retired when they are
     * returned. Once a configuration is loaded, stateful mode loads only the flags that changed,
     * in an instance spawned from the current generation, which holds the others (#330); when
     * that is not possible (most flags or a top-level member changed, a rejection, the instance's
     * memory would exceed the last whole load's), it loads the whole configuration as above, with
     * the same result. Compile-cache mode: only the flags that changed are prepared, the
     * instances keep the compiled flags that did not change, and an update that changes nothing
     * keeps the current generation.
     *
     * <p>Validation runs on the separate validator module ({@code flagd_validator.wasm}, #348).
     * {@link ValidationMode#STRICT} validates what the update loaded against the flag schema
     * before publishing it (an incremental update only the changed flags and every non-flag
     * member, {@code take_load_reduced}; a whole load the whole configuration) and
     * rejects it on a schema error, with the validator's JSON result as the error.
     * {@link ValidationMode#PERMISSIVE} loads it without the schema and validates it afterwards
     * on the evaluator's validation thread; schema errors go to the {@link Builder#validationWarningHandler(Consumer) warning
     * handler}. {@link ValidationMode#OFF} does not validate against the schema. Every other check
     * applies in every mode.
     *
     * @param config the flag configuration as either a JSON or YAML string
     * @return the update result: {@code success} with the changed flag keys, or {@code success:false}
     *         with the error for a rejected configuration (invalid JSON or YAML, schema error, depth
     *         or {@code $ref} limit, over 100 MB, a trap); the previous state keeps serving
     * @throws IllegalArgumentException if {@code config} is null
     * @throws IllegalStateException    if the evaluator is closed
     */
    public UpdateStateResult updateState(String config) {
        if (config == null) {
            throw new IllegalArgumentException("config must not be null");
        }
        ensureOpen();
        updateLock.lock();
        try {
            byte[] configBytes = config.getBytes(StandardCharsets.UTF_8);
            UpdateStateResult result = applyUpdate(configBytes);
            // Only a configuration that applied is validated, as in Go and .NET (#378): a rejected
            // one never served, and must not supersede the validation of the one still serving.
            // applyUpdate throws on every failure today (the catch below answers it); the check
            // keeps that true should it ever return a failed result.
            if (validationMode == ValidationMode.PERMISSIVE && result.isSuccess()) {
                // The same configuration as the latest queued one: nothing to validate or report
                // again, and the sequence stays, so its pending or running validation still reports.
                byte[] hash = sha256(configBytes);
                if (!Arrays.equals(hash, lastValidatedHash)) {
                    lastValidatedHash = hash;
                    updateSeq++;
                    scheduleValidation(updateSeq, configBytes);
                }
            }
            return result;
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            if (e instanceof IllegalStateException && closed) {
                throw (IllegalStateException) e;
            }
            String message = e.getMessage() != null ? e.getMessage() : e.toString();
            return new UpdateStateResult(false, message, null);
        } finally {
            updateLock.unlock();
        }
    }

    private void ensureOpen() {
        if (closed) {
            throw new IllegalStateException("FlagEvaluator is closed");
        }
    }

    private UpdateStateResult applyUpdate(byte[] configBytes) throws EvaluatorException {
        {
            if (configBytes.length > MAX_CONFIG_SIZE) {
                throw new EvaluatorException("Config exceeds maximum size of " + MAX_CONFIG_SIZE + " bytes");
            }
            // Compile-cache mode: the reuse-token records of the flags held now, so the module
            // prepares only the flags whose token is unknown.
            String[] knownKeys = compileCache ? current.cache.reuse.keySet().toArray(new String[0]) : new String[0];
            byte[] known = compileCache ? knownRecords(current.cache, knownKeys) : NO_TOKENS;
            WasmInstance loader = null;
            Generation base = loaderBase();
            Generation next = null;
            boolean incremental = false;
            if (!compileCache) {
                Incremental inc = updateIncremental(configBytes, base);
                if (inc != null) {
                    loader = inc.loader;
                    next = inc.next;
                    incremental = true;
                }
            }
            if (loader == null) {
                try {
                    loader = spawn(base);
                } catch (RuntimeException e) {
                    throw new EvaluatorException("Failed to create a WASM instance", e);
                }
            }
            boolean published = false;
            try {
                if (next == null) {
                    next = compileCache
                            ? loadCached(loader, configBytes, knownKeys, known)
                            : load(loader, configBytes);
                }
                if (next == null) {
                    // Compile-cache mode, nothing changed: the current generation stays (the
                    // finally block retires the loader).
                    lastHousekeepingNanos = 0;
                    return new UpdateStateResult(true, null, new ArrayList<>());
                }
                // Strict (#362): load, then validate what was loaded, then publish. An incremental
                // update validates only what it loaded (the changed flags and every non-flag
                // member); every flag it kept passed this validation when it was loaded. A
                // rejection throws here: the finally block discards the loader, the current
                // generation and its tokens stay, and no whole load is tried.
                byte[] reduced = next.reduced;
                next.reduced = null;
                if (validationMode == ValidationMode.STRICT) {
                    strictValidate(reduced != null ? reduced : configBytes);
                }
                if (!compileCache) {
                    loader.generation = next; // it joins the pool below
                }
                this.current = next;
                published = true;
                if (incremental) {
                    incrementalLoads.incrementAndGet();
                }
                if (next.forgetAll) {
                    forgets.reset();
                } else if (next.forget != null) {
                    // After the publish: an evaluation that compiles one of these hashes from the
                    // previous snapshot after its instance applied the log sees the newer
                    // snapshot (see noteCompiled).
                    forgets.add(next.forget, next.forget.length);
                }
                next.forget = null;
                // The update is published: a failure of the pool housekeeping below must not
                // report it as rejected. A missing instance is spawned on the next demand,
                // where a persistent failure surfaces.
                long housekeeping = System.nanoTime();
                try {
                    pool.retireStale();
                } catch (RuntimeException e) {
                    // stale instances are retired when they are returned
                }
                try {
                    if (compileCache) {
                        // The loader holds what prepare_flags needed, none of which evaluating
                        // uses: pool.fill() below spawns from the setup memory.
                        loader.instance.close();
                    } else {
                        pool.adopt(loader);
                    }
                } catch (RuntimeException e) {
                    try {
                        loader.instance.close();
                    } catch (RuntimeException ignored) {
                        // already failing; the next demand spawns an instance
                    }
                }
                try {
                    pool.fill();
                } catch (RuntimeException e) {
                    // see above
                }
                lastHousekeepingNanos = System.nanoTime() - housekeeping;
                return next.result;
            } finally {
                if (!published) {
                    loader.instance.close();
                }
            }
        }
    }

    /**
     * Strict: validates {@code configBytes} ({@code validate_flags}: the whole configuration, or
     * the reduced one an incremental update loaded) on a throwaway validator instance. Rejects
     * an invalid configuration with the validator's JSON verbatim as the error.
     */
    private void strictValidate(byte[] configBytes) throws EvaluatorException {
        Consumer<byte[]> hook = strictValidated;
        if (hook != null) {
            hook.accept(configBytes);
        }
        Instance instance;
        try {
            instance = spawnValidator(validatorImage());
        } catch (RuntimeException e) {
            throw new EvaluatorException("Failed to create a validator WASM instance", e);
        }
        try {
            byte[] raw = validateRaw(instance, configBytes);
            JsonNode result;
            try {
                result = OBJECT_MAPPER.readTree(raw);
            } catch (Exception e) {
                throw new EvaluatorException("Failed to read the validation result", e);
            }
            if (!result.path("valid").asBoolean(false)) {
                throw new EvaluatorException(new String(raw, StandardCharsets.UTF_8));
            }
        } finally {
            instance.close();
        }
    }

    /** The 24-byte reuse-token records of {@code keys} in {@code cache}, in that order. */
    private static byte[] knownRecords(CacheSnapshot cache, String[] keys) {
        byte[] known = new byte[PrepareResult.TOKEN_BYTES * keys.length];
        for (int i = 0; i < keys.length; i++) {
            System.arraycopy(cache.reuse.get(keys[i]), 0, known, i * PrepareResult.TOKEN_BYTES,
                    PrepareResult.TOKEN_BYTES);
        }
        return known;
    }

    /**
     * The memory every update's loader is spawned from: a set-up instance that has loaded an
     * empty configuration, so no loader pays for the module's first-load setup again. The
     * evaluator module does not validate (#348). Made on the first update (under the update lock)
     * from the current generation, which is then the setup memory.
     */
    private Generation loaderBase() throws EvaluatorException {
        if (loaderBase == null) {
            WasmInstance inst;
            try {
                inst = spawn(current);
            } catch (RuntimeException e) {
                throw new EvaluatorException("Failed to create a WASM instance", e);
            }
            try {
                loadInstance(inst, EMPTY_CONFIG);
                loaderBase = snapshot(inst.memory, inst.contextBufferPtr, inst.contextBufferSize, -1,
                        CacheSnapshot.EMPTY);
            } finally {
                inst.instance.close();
            }
        }
        return loaderBase;
    }

    /** A successful update awaiting its background validation. */
    private static final class PendingValidation {
        final long seq;
        final byte[] config;

        PendingValidation(long seq, byte[] config) {
            this.seq = seq;
            this.config = config;
        }
    }

    /**
     * Permissive mode: queues the background validation of the update {@code seq}, replacing one
     * that has not started, and starts the worker unless it runs. Under the update lock.
     */
    private void scheduleValidation(long seq, byte[] configBytes) {
        synchronized (validationLock) {
            if (closed) {
                return;
            }
            pendingValidation = new PendingValidation(seq, configBytes);
            if (validationWorker == null) {
                Thread worker = new Thread(this::runValidations, "flagd-evaluator-validation");
                worker.setDaemon(true);
                validationWorker = worker;
                worker.start();
            }
        }
    }

    /**
     * The worker: validates the pending update until none is left, then exits. Each validation
     * runs on a throwaway validator instance spawned from the validator image (made on the first
     * job, off the update path); its errors are reported
     * only while its update is still the latest successful one and the evaluator is open.
     */
    private void runValidations() {
        try {
            while (validateNext()) {
                // until nothing is pending
            }
        } finally {
            synchronized (validationLock) {
                if (validationWorker == Thread.currentThread()) {
                    validationWorker = null; // an Error ended the thread
                    validationLock.notifyAll();
                }
            }
        }
    }

    /** Takes the pending validation and runs it; false when none is pending or the evaluator closed. */
    private boolean validateNext() {
        PendingValidation next;
        synchronized (validationLock) {
            next = pendingValidation;
            pendingValidation = null;
            if (next == null || closed) {
                // In the same critical section as the empty check: a validation scheduled after
                // it starts a new worker.
                validationWorker = null;
                validationLock.notifyAll();
                return false;
            }
        }
        Runnable hook = beforeValidate;
        if (hook != null) {
            hook.run();
        }
        List<ValidationError> errors;
        try {
            errors = validate(next);
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            if (!closed) { // after close() the validator is gone: nothing to report
                LOGGER.log(System.Logger.Level.WARNING, "Background validation of the flag configuration failed", e);
            }
            return true;
        }
        if (errors.isEmpty() || next.seq != updateSeq || closed) {
            return true;
        }
        try {
            warningHandler.accept(new ValidationWarnings(errors));
        } catch (StackOverflowError e) {
            // The handler's own stack overflowed; this frame is fine again.
            LOGGER.log(System.Logger.Level.WARNING, "The validation warning handler failed", e);
        } catch (VirtualMachineError e) {
            // Fatal (OutOfMemoryError, InternalError): ends the worker. The finally of
            // runValidations frees the slot; the next update starts a new worker.
            throw e;
        } catch (Throwable e) {
            LOGGER.log(System.Logger.Level.WARNING, "The validation warning handler failed", e);
        }
        return true;
    }

    /**
     * Validates one update (the whole configuration, {@code validate_flags}) on a throwaway
     * validator instance; the schema errors.
     */
    private List<ValidationError> validate(PendingValidation pending) throws EvaluatorException {
        Instance instance = spawnValidator(validatorImage());
        try {
            JsonNode result = validateOn(instance, pending.config);
            if (result.path("valid").asBoolean(false)) {
                return Collections.emptyList();
            }
            List<ValidationError> errors = new ArrayList<>();
            for (JsonNode error : result.path("errors")) {
                errors.add(new ValidationError(error.path("path").asText(""), error.path("message").asText("")));
            }
            if (errors.isEmpty()) {
                errors.add(new ValidationError("", "validate_flags reported the configuration invalid"));
            }
            return errors;
        } finally {
            instance.close();
        }
    }

    /** {@link #validateRaw} parsed. */
    private static JsonNode validateOn(Instance instance, byte[] configBytes) throws EvaluatorException {
        byte[] raw = validateRaw(instance, configBytes);
        try {
            return OBJECT_MAPPER.readTree(raw);
        } catch (Exception e) {
            throw new EvaluatorException("Failed to read the validation result", e);
        }
    }

    /**
     * Calls the validator module's {@code validate_flags} on an instance. Returns the result JSON
     * ({@code {"valid":bool,"errors":[...]}}).
     */
    private static byte[] validateRaw(Instance instance, byte[] configBytes) throws EvaluatorException {
        ExportFunction alloc = instance.export("alloc");
        ExportFunction dealloc = instance.export("dealloc");
        Memory memory = instance.memory();
        try {
            long configPtr = alloc.apply(configBytes.length)[0];
            memory.write((int) configPtr, configBytes);
            long packed = instance.export("validate_flags").apply(configPtr, configBytes.length)[0];
            byte[] resultBytes = memory.readBytes(ptr(packed), len(packed));
            dealloc.apply(ptr(packed), len(packed));
            // Freed on success only: after a failure (a trap) the instance is discarded, and a
            // dealloc on it would fail too and mask the original error.
            dealloc.apply(configPtr, configBytes.length);
            return resultBytes;
        } catch (RuntimeException e) {
            throw new EvaluatorException("Failed to validate the flag configuration", e);
        }
    }

    /** The default warning handler: one {@code WARNING} record with every error. */
    private static void logWarnings(ValidationWarnings warnings) {
        LOGGER.log(System.Logger.Level.WARNING, "The flag configuration does not match the flagd schema (loaded in"
                + " permissive mode): " + warnings.errors());
    }

    /**
     * Runs {@code action} while the worker cannot take the pending validation, so updates made in
     * it replace one another in the slot (tests).
     */
    void withValidationHeld(Runnable action) {
        synchronized (validationLock) {
            action.run();
        }
    }

    /** Sets a hook the worker runs after it took a validation, before it validates (tests). */
    void beforeValidate(Runnable hook) {
        this.beforeValidate = hook;
    }

    /** SHA-256 of the configuration bytes. */
    private static byte[] sha256(byte[] bytes) {
        try {
            return MessageDigest.getInstance("SHA-256").digest(bytes);
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 is not available", e); // required of every JVM
        }
    }

    /**
     * Waits until no background validation is pending or running (tests).
     *
     * @return false if it did not get idle within {@code timeout}
     */
    boolean awaitValidation(Duration timeout) throws InterruptedException {
        long deadline = System.nanoTime() + timeout.toNanos();
        synchronized (validationLock) {
            while (validationWorker != null || pendingValidation != null) {
                long left = deadline - System.nanoTime();
                if (left <= 0) {
                    return false;
                }
                validationLock.wait(Math.max(1, left / 1_000_000));
            }
            return true;
        }
    }

    /** Stateful update on the loader instance; returns the new generation. */
    private Generation load(WasmInstance loader, byte[] configBytes) throws EvaluatorException {
        Loaded loaded = loadInstance(loader, configBytes);
        Decoded decoded = decode(loaded.response);
        long id = current.id + 1;
        CacheSnapshot cache = buildCacheSnapshot(id, decoded.update, decoded.binaryFlags,
                Collections.unmodifiableMap(decoded.hashes));
        Generation gen = snapshot(loader.memory, loader.contextBufferPtr, loader.contextBufferSize, id, cache);
        int count = decoded.keys.size();
        gen.tokens = count > 0 && loaded.records.length == TOKEN_RECORD * count ? loaded.records : NO_TOKENS;
        gen.wholePages = gen.pages;
        gen.wholeFlags = count;
        gen.result = new UpdateStateResult(true, null, changedFlags(current.cache.hashes, decoded.hashes));
        return gen;
    }

    /** The flag entries of a {@code load_flags_since} response, in the shape the caches are built from. */
    private static final class Decoded {
        /** The entries' keys, in response order. */
        final List<String> keys = new ArrayList<>();
        final Map<String, BinaryResult.Flag> binaryFlags = new HashMap<>();
        final Map<String, String> hashes = new HashMap<>();
        UpdateResponse update;
    }

    /**
     * Decodes the flag entries of a successful {@code load_flags_since} response. A whole load lists
     * every flag in index order, so the {@code flagIndices} of {@link Decoded#update} are the flags'
     * indices; an incremental one lists only the loaded flags (their indices are {@code at}).
     */
    private static Decoded decode(JsonNode response) throws EvaluatorException {
        // The entries are put back in the shape the caches are built from (and decoded as before).
        ObjectNode update = OBJECT_MAPPER.createObjectNode();
        update.put("success", true);
        ObjectNode preEvaluated = update.putObject("preEvaluated");
        ObjectNode requiredContextKeys = update.putObject("requiredContextKeys");
        ObjectNode flagIndices = update.putObject("flagIndices");
        Decoded decoded = new Decoded();
        try {
            int index = 0;
            // Flags whose keys an earlier entry lists ({@code requiredContextKeysOf}, #365): decoded
            // once, then shared.
            Map<String, String> keysOf = new HashMap<>();
            for (JsonNode flag : response.path("flags")) {
                String key = flag.path("key").asText();
                if (decoded.hashes.put(key, flag.path("hash").asText()) != null) {
                    throw new EvaluatorException("load_flags returned flag " + key + " twice");
                }
                decoded.keys.add(key);
                flagIndices.put(key, index++);
                if (flag.has("preEvaluated")) {
                    preEvaluated.set(key, flag.get("preEvaluated"));
                }
                if (flag.has("requiredContextKeys")) {
                    requiredContextKeys.set(key, flag.get("requiredContextKeys"));
                } else if (flag.has("requiredContextKeysOf")) {
                    int at = flag.get("requiredContextKeysOf").asInt(-1);
                    String of = at >= 0 && at < decoded.keys.size() - 1 ? decoded.keys.get(at) : null;
                    if (of == null || !requiredContextKeys.has(of)) {
                        throw new EvaluatorException(
                                "load_flags: flag " + key + " refers to the keys of entry " + at);
                    }
                    keysOf.put(key, of);
                }
                decoded.binaryFlags.put(key, BinaryResult.Flag.fromTableEntry(OBJECT_MAPPER, flag));
            }
            if (response.has("flagSetMetadata")) {
                update.set("flagSetMetadata", response.get("flagSetMetadata"));
            }
            decoded.update = OBJECT_MAPPER.treeToValue(update, UpdateResponse.class);
            // Non-null and mutable: the node above always has the object, and Jackson decodes it
            // as a LinkedHashMap. The referring flags get the same List instance (shared sets).
            Map<String, List<String>> lists = decoded.update.getRequiredContextKeys();
            for (Map.Entry<String, String> e : keysOf.entrySet()) {
                lists.put(e.getKey(), lists.get(e.getValue()));
            }
        } catch (EvaluatorException e) {
            throw e;
        } catch (Exception e) {
            throw new EvaluatorException("Failed to read the load_flags response", e);
        }
        return decoded;
    }

    /** An incremental update's loader and the generation it holds, not yet published. */
    private static final class Incremental {
        final WasmInstance loader;
        final Generation next;

        Incremental(WasmInstance loader, Generation next) {
            this.loader = loader;
            this.next = next;
        }
    }

    /**
     * Loads only the flags that changed since the current generation (#330), in an instance spawned
     * from it, which holds its flags, and returns that loader with the next generation (the caller
     * publishes both); or null, with nothing changed, when it does not: no configuration or no
     * tokens, the module would refuse (asked first, in a throwaway instance spawned from
     * {@code base}, the loader base, so an update that loads whole copies no generation for nothing; not in the
     * whole load's instance, whose memory would keep the question's garbage), the module refuses
     * (a rejection: the whole load reports it), the loader's memory is over {@link #pageLimit}, or
     * anything failed (counted in {@link #incrementalErrors()}). The caller then loads the whole
     * configuration. Called under the update lock.
     */
    private Incremental updateIncremental(byte[] configBytes, Generation base) {
        Generation cur = current;
        byte[] known = cur.tokens;
        if (cur.cache.hashes == null || known.length == 0
                || known.length != TOKEN_RECORD * cur.cache.flagIndices.size()) {
            return null;
        }
        WasmInstance loader = null;
        try {
            WasmInstance probe = spawn(base);
            try {
                if (!loadPossible(probe, configBytes, known)) {
                    return null;
                }
            } finally {
                probe.instance.close();
            }
            loader = spawn(cur);
            Loaded loaded = loadInstanceSince(loader, configBytes, known);
            Runnable fault = incrementalFault;
            if (fault != null) {
                fault.run();
            }
            JsonNode response = loaded.response;
            if (!response.path("success").asBoolean(false) || !response.path("incremental").asBoolean(false)) {
                return null;
            }
            int count = response.path("count").asInt(-1);
            // Checked before the memory is copied.
            if (loader.memory.pages() > pageLimit(cur, count)) {
                return null;
            }
            long id = cur.id + 1;
            Generation next = mergeLoad(cur, loader, decode(response), response, loaded.records, id);
            next.reduced = loaded.reduced;
            Incremental inc = new Incremental(loader, next);
            loader = null;
            return inc;
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            // Not a refusal: a failure the whole load recovers from, but which would otherwise
            // only show as slower updates.
            incrementalErrors.incrementAndGet();
            lastIncrementalError = e.getMessage() != null ? e.getMessage() : e.toString();
            return null;
        } finally {
            if (loader != null) {
                loader.instance.close();
            }
        }
    }

    /**
     * The most pages an incremental load from {@code cur} to {@code count} flags may leave (0: load
     * whole), as Go's {@code pageLimit}. WASM memory never shrinks, so a load that removes flags
     * keeps the copied generation's size: below 3/4 of the last whole load's flag count the update
     * loads whole, and otherwise the limit is that load's image, scaled up above the loader
     * base (which every load starts from) for flags added since. A generation so holds at most
     * the image of a whole load of 4/3 of its flags.
     */
    private int pageLimit(Generation cur, int count) {
        if (4L * count < 3L * cur.wholeFlags) {
            return 0;
        }
        int base = loaderBase != null ? loaderBase.pages : 0;
        if (count <= cur.wholeFlags || cur.wholeFlags <= 0 || cur.wholePages <= base) {
            return cur.wholePages;
        }
        double per = (double) (cur.wholePages - base) / cur.wholeFlags;
        return base + (int) Math.ceil(per * count);
    }

    /**
     * The next generation after an incremental load (#330), as Go's {@code mergeLoad}: the flags of
     * {@code cur} not at the response's {@code stale} indices, in their order, and the loaded flags
     * at their {@code at} indices, with the reuse token records merged the same way; the memory is
     * the loader's. The flag-set metadata is {@code cur}'s (a changed one reuses nothing, so it
     * never loads incrementally). Throws on an inconsistent response.
     */
    private Generation mergeLoad(Generation cur, WasmInstance loader, Decoded loaded, JsonNode response,
                                 byte[] records, long id) throws EvaluatorException {
        CacheSnapshot old = cur.cache;
        int n = old.flagIndices.size();
        int count = response.path("count").asInt(-1);
        int[] stale = indices(response.path("stale"));
        int[] at = indices(response.path("at"));
        int m = loaded.keys.size();
        if (at.length != m || records.length != TOKEN_RECORD * m || cur.tokens.length != TOKEN_RECORD * n
                || count != n - stale.length + m) {
            throw new EvaluatorException("load_flags_since: inconsistent incremental response");
        }
        String[] keys = new String[n];
        for (Map.Entry<String, Integer> e : old.flagIndices.entrySet()) {
            int i = e.getValue();
            if (i < 0 || i >= n || keys[i] != null) {
                throw new EvaluatorException("load_flags_since: inconsistent incremental response");
            }
            keys[i] = e.getKey();
        }
        Map<String, EvaluationResult<Object>> preEvaluated = new HashMap<>(old.preEvaluated);
        Map<String, Set<String>> required = new HashMap<>(old.requiredContextKeys);
        Map<String, String> hashes = new HashMap<>(old.hashes);
        Map<String, BinaryResult.Flag> binaryFlags = new HashMap<>(count * 2);
        Map<String, Integer> flagIndices = new HashMap<>(count * 2);
        boolean[] taken = new boolean[Math.max(count, 0)];
        byte[] tokens = new byte[TOKEN_RECORD * Math.max(count, 0)];

        boolean[] isStale = new boolean[n];
        for (int i : stale) {
            if (i < 0 || i >= n || isStale[i]) {
                throw new EvaluatorException("load_flags_since: stale index " + i + " of " + n);
            }
            isStale[i] = true;
            preEvaluated.remove(keys[i]);
            required.remove(keys[i]);
            hashes.remove(keys[i]);
        }
        Map<String, EvaluationResult<Object>> loadedPre = loaded.update.getPreEvaluated();
        Map<String, List<String>> loadedRequired = loaded.update.getRequiredContextKeys();
        Map<List<String>, Set<String>> sets = new IdentityHashMap<>();
        for (int j = 0; j < m; j++) {
            String key = loaded.keys.get(j);
            int i = at[j];
            if (i < 0 || i >= count || taken[i]) {
                throw new EvaluatorException("load_flags_since: index " + i + " of " + count);
            }
            taken[i] = true;
            System.arraycopy(records, j * TOKEN_RECORD, tokens, i * TOKEN_RECORD, TOKEN_RECORD);
            flagIndices.put(key, i);
            hashes.put(key, loaded.hashes.get(key));
            binaryFlags.put(key, loaded.binaryFlags.get(key));
            EvaluationResult<Object> pre = loadedPre != null ? loadedPre.get(key) : null;
            if (pre != null) {
                preEvaluated.put(key, pre);
            }
            List<String> keysRead = loadedRequired != null ? loadedRequired.get(key) : null;
            if (keysRead != null) {
                required.put(key, sets.computeIfAbsent(keysRead, HashSet::new));
            }
        }
        int slot = 0;
        for (int i = 0; i < n; i++) {
            if (isStale[i]) {
                continue;
            }
            while (slot < count && taken[slot]) {
                slot++;
            }
            if (slot >= count) {
                throw new EvaluatorException("load_flags_since: more kept flags than indices");
            }
            taken[slot] = true;
            System.arraycopy(cur.tokens, i * TOKEN_RECORD, tokens, slot * TOKEN_RECORD, TOKEN_RECORD);
            String key = keys[i];
            flagIndices.put(key, slot);
            FlagPlan plan = old.plans.get(key);
            binaryFlags.put(key, plan != null ? plan.binary : null);
            slot++;
        }
        if (flagIndices.size() != count || hashes.size() != count) {
            throw new EvaluatorException("load_flags_since: inconsistent incremental response");
        }
        CacheSnapshot cache = new CacheSnapshot(id, preEvaluated, required, flagIndices, old.flagSetMetadata, null,
                Collections.unmodifiableMap(hashes), old.notFoundMetadata, binaryFlags);
        Generation gen = snapshot(loader.memory, loader.contextBufferPtr, loader.contextBufferSize, id, cache);
        gen.tokens = tokens;
        gen.wholePages = cur.wholePages;
        gen.wholeFlags = cur.wholeFlags;
        gen.result = new UpdateStateResult(true, null, changedFlags(old.hashes, hashes));
        return gen;
    }

    /** The integers of a JSON array (empty when it is absent). */
    private static int[] indices(JsonNode array) {
        int[] out = new int[array.size()];
        for (int i = 0; i < out.length; i++) {
            out[i] = array.get(i).asInt(-1);
        }
        return out;
    }

    /**
     * The flags added, removed, or with a different definition hash from {@code old} to
     * {@code hashes}, sorted by Unicode code point (the byte order of their UTF-8 keys, as every
     * wrapper sorts them); every flag when {@code old} is null (no configuration yet).
     */
    private static List<String> changedFlags(Map<String, String> old, Map<String, String> hashes) {
        Map<String, String> before = old != null ? old : Collections.emptyMap();
        List<String> changed = new ArrayList<>();
        for (Map.Entry<String, String> e : hashes.entrySet()) {
            if (!e.getValue().equals(before.get(e.getKey()))) {
                changed.add(e.getKey());
            }
        }
        for (String key : before.keySet()) {
            if (!hashes.containsKey(key)) {
                changed.add(key);
            }
        }
        changed.sort(FlagEvaluator::compareCodePoints);
        return changed;
    }

    /**
     * Orders strings by Unicode code point, which is the byte order of their UTF-8 encoding.
     * {@link String#compareTo} orders by UTF-16 code unit, which differs for keys that mix
     * characters U+E000 to U+FFFF with characters above U+FFFF.
     */
    static int compareCodePoints(String a, String b) {
        int i = 0;
        int j = 0;
        while (i < a.length() && j < b.length()) {
            int ca = a.codePointAt(i);
            int cb = b.codePointAt(j);
            if (ca != cb) {
                return Integer.compare(ca, cb);
            }
            i += Character.charCount(ca);
            j += Character.charCount(cb);
        }
        return Integer.compare(a.length() - i, b.length() - j);
    }

    /**
     * A {@code load_flags_since} response, the reuse token records of its flags (24 bytes each)
     * and, after an incremental load, the reduced configuration it loaded (else null).
     */
    private static final class Loaded {
        final JsonNode response;
        final byte[] records;
        final byte[] reduced;

        Loaded(JsonNode response, byte[] records, byte[] reduced) {
            this.response = response;
            this.records = records;
            this.reduced = reduced;
        }
    }

    /**
     * Takes what the last successful incremental load or prepare loaded ({@code take_load_reduced},
     * #362) and frees it in the instance: null after a whole one. Called after every successful load
     * or prepare, in every mode, so no instance image holds it.
     */
    private static byte[] takeReduced(WasmInstance inst) {
        long packed = inst.takeLoadReducedFunction.apply()[0];
        if (packed == 0) {
            return null;
        }
        int ptr = ptr(packed);
        int len = len(packed);
        byte[] reduced = inst.memory.readBytes(ptr, len);
        inst.deallocFunction.apply(ptr, len);
        return reduced;
    }

    /**
     * Loads a whole configuration on an instance ({@code load_flags_since} without records, which is
     * {@code load_flags}): the response with the flags' reuse tokens, or an exception with the error
     * of a rejected configuration.
     */
    private static Loaded loadInstance(WasmInstance inst, byte[] configBytes) throws EvaluatorException {
        Loaded loaded = loadInstanceSince(inst, configBytes, NO_TOKENS);
        JsonNode result = loaded.response;
        if (!result.path("success").asBoolean(false)) {
            JsonNode error = result.get("error");
            throw new EvaluatorException(error != null ? error.asText() : "load_flags returned success=false");
        }
        return loaded;
    }

    /**
     * Calls {@code load_flags_since} on an instance with {@code known}, the reuse token records of
     * the flags it holds, in index order (none: a whole load). With records, in an instance that
     * holds those flags, it loads only the flags that changed, or refuses with {@code reload}
     * (loading nothing). After a successful load the reuse tokens of the response's flags are
     * taken ({@code take_load_tokens}) and freed in the instance, before anyone snapshots it.
     * Returns the response as it is, a rejection included.
     */
    private static Loaded loadInstanceSince(WasmInstance inst, byte[] configBytes, byte[] known)
            throws EvaluatorException {
        long configPtr = inst.allocFunction.apply(configBytes.length)[0];
        long knownPtr = 0;
        try {
            inst.memory.write((int) configPtr, configBytes);
            if (known.length > 0) {
                knownPtr = inst.allocFunction.apply(known.length)[0];
                inst.memory.write((int) knownPtr, known);
            }
            long packedResult = inst.loadFlagsSinceFunction.apply(configPtr, configBytes.length, knownPtr,
                    known.length)[0];
            int resultPtr = ptr(packedResult);
            int resultLen = len(packedResult);
            byte[] resultBytes = inst.memory.readBytes(resultPtr, resultLen);
            inst.deallocFunction.apply(resultPtr, resultLen);
            JsonNode result = OBJECT_MAPPER.readTree(resultBytes);
            byte[] records = NO_TOKENS;
            byte[] reduced = null;
            if (result.path("success").asBoolean(false)) {
                long packed = inst.takeLoadTokensFunction.apply()[0];
                int ptr = ptr(packed);
                int len = len(packed);
                if (len > 0) {
                    records = inst.memory.readBytes(ptr, len);
                    inst.deallocFunction.apply(ptr, len);
                }
                reduced = takeReduced(inst);
            }
            return new Loaded(result, records, reduced);
        } catch (Exception e) {
            throw new EvaluatorException("Failed to update state", e);
        } finally {
            if (knownPtr != 0) {
                inst.deallocFunction.apply(knownPtr, known.length);
            }
            inst.deallocFunction.apply(configPtr, configBytes.length);
        }
    }

    /**
     * Whether {@code load_flags_since} with {@code known}, in an instance holding those flags, would
     * load rather than refuse at once ({@code load_flags_since_possible}, #330): false when nothing
     * is reused or most of the configuration changed. Any instance can answer it.
     */
    private static boolean loadPossible(WasmInstance inst, byte[] configBytes, byte[] known) {
        long configPtr = inst.allocFunction.apply(configBytes.length)[0];
        long knownPtr = inst.allocFunction.apply(known.length)[0];
        try {
            if (configPtr == 0 || knownPtr == 0) {
                return false;
            }
            inst.memory.write((int) configPtr, configBytes);
            inst.memory.write((int) knownPtr, known);
            return inst.loadPossibleFunction.apply(configPtr, configBytes.length, knownPtr, known.length)[0] == 1;
        } finally {
            if (knownPtr != 0) {
                inst.deallocFunction.apply(knownPtr, known.length);
            }
            if (configPtr != 0) {
                inst.deallocFunction.apply(configPtr, configBytes.length);
            }
        }
    }

    /**
     * Builds an immutable CacheSnapshot from the module's update output.
     */
    private static CacheSnapshot buildCacheSnapshot(
            long generation, UpdateResponse result, Map<String, BinaryResult.Flag> binaryFlags,
            Map<String, String> hashes) {
        Map<String, EvaluationResult<Object>> preEval = result.getPreEvaluated();
        if (preEval == null) preEval = Collections.emptyMap();

        Map<String, Set<String>> keySets;
        Map<String, List<String>> reqKeys = result.getRequiredContextKeys();
        if (reqKeys != null) {
            keySets = new HashMap<>(reqKeys.size());
            // One set per list the response shares (flags reading the same keys, #365).
            Map<List<String>, Set<String>> sets = new IdentityHashMap<>();
            for (Map.Entry<String, List<String>> entry : reqKeys.entrySet()) {
                keySets.put(entry.getKey(), sets.computeIfAbsent(entry.getValue(), HashSet::new));
            }
        } else {
            keySets = Collections.emptyMap();
        }

        Map<String, Integer> indices = result.getFlagIndices();
        if (indices == null) indices = Collections.emptyMap();

        Map<String, Object> flagSetMeta = visibleMetadata(result.getFlagSetMetadata());

        return new CacheSnapshot(generation, preEval, keySets, indices, flagSetMeta, null, hashes,
                notFoundMetadata(flagSetMeta), binaryFlags);
    }

    /**
     * The flag-set metadata without {@code $} keys, unmodifiable all the way down: nested objects
     * and arrays (which permissive validation lets through) are frozen copies too. Empty when there
     * is none.
     */
    private static Map<String, Object> visibleMetadata(Map<String, Object> flagSetMetadata) {
        if (flagSetMetadata == null || flagSetMetadata.isEmpty()) {
            return Collections.emptyMap();
        }
        Map<String, Object> visible = new HashMap<>();
        for (Map.Entry<String, Object> e : flagSetMetadata.entrySet()) {
            if (!e.getKey().startsWith("$")) {
                visible.put(e.getKey(), frozen(e.getValue()));
            }
        }
        return visible.isEmpty() ? Collections.emptyMap() : Collections.unmodifiableMap(visible);
    }

    /** An unmodifiable deep copy of a JSON value (maps and lists; scalars are immutable). */
    private static Object frozen(Object value) {
        if (value instanceof Map) {
            Map<String, Object> copy = new HashMap<>();
            for (Map.Entry<?, ?> e : ((Map<?, ?>) value).entrySet()) {
                copy.put(String.valueOf(e.getKey()), frozen(e.getValue()));
            }
            return Collections.unmodifiableMap(copy);
        }
        if (value instanceof List) {
            List<Object> copy = new ArrayList<>();
            for (Object item : (List<?>) value) {
                copy.add(frozen(item));
            }
            return Collections.unmodifiableList(copy);
        }
        return value;
    }

    /** The metadata of a FLAG_NOT_FOUND result: the flag-set metadata without {@code $} keys. */
    private static ImmutableMetadata notFoundMetadata(Map<String, Object> visible) {
        return visible.isEmpty() ? null : OBJECT_MAPPER.convertValue(visible, ImmutableMetadata.class);
    }

    /**
     * Evaluates a flag with the given context JSON string.
     *
     * <p>The value is converted to {@code type}: {@code Boolean} and {@code String} must match,
     * {@code Integer} accepts a number without a fractional part that fits an {@code int}
     * ({@code 2.0}, not {@code 2.5}), {@code Double} accepts any number (an integer beyond 2^53
     * loses precision), and {@code Value} wraps any value, objects included. Any other class
     * accepts a value that is an instance of it, so {@code Object} returns the value as decoded.
     * A value that does not fit gives a result with reason {@code ERROR} and error code
     * {@code TYPE_MISMATCH} instead of a value.
     *
     * @param <T>         the type of the flag value
     * @param type        the type the flag value is converted to
     * @param flagKey     the key of the flag to evaluate
     * @param contextJson the evaluation context as JSON (use null or "" for empty context)
     * @return the evaluation result containing value, variant, reason, and metadata
     * @return a result; engine and context failures are {@code ERROR} results, never exceptions
     * @throws IllegalArgumentException if {@code flagKey} is null
     * @throws IllegalStateException    if the evaluator is closed
     */
    public <T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, String contextJson) {
        checkKey(flagKey);
        ensureOpen();
        try {
            return coerceResult(type, evaluateRaw(flagKey, contextJson));
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            return failure(e);
        }
    }

    /**
     * Evaluates every flag of the current configuration against one context and returns the
     * results by flag key: disabled flags included (reason {@code DISABLED}). Each result equals
     * the one {@code evaluateFlag(Object.class, key, context)} gives. All results come from one
     * configuration, even while an update runs, and the map is empty before the first one.
     *
     * <p>Flags answered on the host (static, disabled) need no WASM. The others are evaluated
     * with one pool checkout and, in the steady state, one call into the module: the context is
     * serialized, written and parsed once, in full rather than filtered per flag. When the full
     * context cannot be serialized, is over the size limit or is rejected by the module (for
     * example a value nested too deep under a key no rule reads), each flag is evaluated on its
     * own with its filtered context instead, so the results stay the same. The results are the
     * caller's to modify.
     *
     * @param context the evaluation context (may be null)
     * @return the results by flag key
     * @throws IllegalStateException if the evaluator is closed
     */
    public Map<String, EvaluationResult<Object>> evaluateAll(EvaluationContext context) {
        return evaluateAllImpl(context, null);
    }

    /**
     * {@link #evaluateAll(EvaluationContext)} with the context as JSON ({@code null} or empty for
     * an empty context), sent to the module as given, like {@code evaluateFlag(Class, String, String)}.
     *
     * @param contextJson the evaluation context as JSON
     * @return the results by flag key
     * @throws IllegalStateException if the evaluator is closed
     */
    public Map<String, EvaluationResult<Object>> evaluateAll(String contextJson) {
        return evaluateAllImpl(null, rawContext(contextJson));
    }

    private Map<String, EvaluationResult<Object>> evaluateAllImpl(EvaluationContext context, byte[] raw) {
        ensureOpen();
        CacheSnapshot snap = current.cache;
        if (snap.generation == 0) {
            return new HashMap<>();
        }
        BatchList batch = snap.batchList();
        EvaluationResult<Object>[] out = newResults(batch.keys.length);
        if (batch.keys.length > 0) {
            WasmInstance inst = null;
            try {
                inst = takeInstance();
            } catch (EvaluatorException | RuntimeException e) {
                failRest(out, failure(e));
            }
            if (inst != null) {
                try {
                    // Stateful mode: the instance and the snapshot must be of the same generation
                    // (the indices are its): answer from the instance's own. In compile-cache
                    // mode any instance serves any snapshot.
                    if (!compileCache && snap != inst.generation.cache) {
                        snap = inst.generation.cache;
                        batch = snap.batchList();
                        out = newResults(batch.keys.length);
                    }
                    evaluateBatchOn(inst, snap, batch, context, raw, out);
                } finally {
                    release(inst);
                }
            }
        }
        Map<String, EvaluationResult<Object>> results = new HashMap<>((batch.staticKeys.length + out.length) * 2);
        for (String k : batch.staticKeys) {
            results.put(k, coerceResult(Object.class, snap.preEvaluated.get(k)));
        }
        for (int i = 0; i < out.length; i++) {
            results.put(batch.keys[i], coerceResult(Object.class, out[i]));
        }
        return results;
    }

    @SuppressWarnings("unchecked")
    private static EvaluationResult<Object>[] newResults(int n) {
        return (EvaluationResult<Object>[]) new EvaluationResult[n];
    }

    /** Gives every item without a result yet the error result {@code error} describes. */
    private static void failRest(EvaluationResult<Object>[] out, EvaluationResult<Object> error) {
        for (int i = 0; i < out.length; i++) {
            if (out[i] == null) {
                EvaluationResult<Object> r = new EvaluationResult<>();
                r.setReason(error.getReason());
                r.setErrorCode(error.getErrorCode());
                r.setErrorMessage(error.getErrorMessage());
                out[i] = r;
            }
        }
    }

    /**
     * Evaluates the batch's items on a checked-out instance and writes item i's result to
     * {@code out[i]}. A trap fails the items not evaluated yet. Exactly one of {@code context}
     * and {@code raw} is the caller's context.
     */
    private void evaluateBatchOn(WasmInstance inst, CacheSnapshot snap, BatchList batch,
                                 EvaluationContext context, byte[] raw,
                                 EvaluationResult<Object>[] out) {
        try {
            doEvaluateBatch(inst, snap, batch, context, raw, out);
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            if (!(e instanceof EvaluatorException)) {
                inst.trapped = true;
            }
            failRest(out, engineError(e));
        }
    }

    private void doEvaluateBatch(WasmInstance inst, CacheSnapshot snap, BatchList batch,
                                 EvaluationContext context, byte[] raw, EvaluationResult<Object>[] out)
            throws EvaluatorException {
        final int n = batch.keys.length;
        final boolean cached = snap.cacheFlags != null;
        EvaluationContext ctx = context != null ? context : EMPTY_CONTEXT;
        if (cached) {
            tidyCache(inst); // before the context: it goes through the context buffer
        }

        // The context, once, in full. A raw context is sent as given (never filtered).
        int contextLen;
        try {
            if (raw != null) {
                if (raw.length > MAX_CONTEXT_SIZE) {
                    throw new InvalidContextException(
                            "Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
                }
                contextLen = copyContextIn(inst, inst.context.copyOf(raw));
            } else {
                contextLen = writeContext(inst, null, ctx);
            }
        } catch (InvalidContextException e) {
            if (raw != null) {
                failRest(out, engineError(e));
            } else {
                // The filtered contexts of the flags may still be fine.
                evaluateEachOn(inst, snap, batch, ctx, out);
            }
            return;
        }
        long contextPtr = contextLen > 0 ? inst.contextBufferPtr : 0;

        if (cached && cacheFull(inst)) {
            clearCache(inst);
        }
        long idsPtr = writeBatchIds(inst, batch.ids);
        long now = nowSeconds();
        if (trapNextBatch) {
            // Test hook: a context pointer past the end of memory, so the guest traps reading it.
            trapNextBatch = false;
            contextPtr = 0x7FFF_0000L;
            contextLen = 64;
        }
        ExportFunction fn = cached ? inst.evalCachedBatchFunction : inst.evaluateByIndexBatchFunction;
        long packed = fn.apply(idsPtr, batch.ids.length, contextPtr, contextLen, now)[0];
        int outLen = len(packed);
        if (outLen < 4 + 4 * n) {
            throw new EvaluatorException("Batch output of " + outLen + " bytes is unreadable");
        }
        // A copy of the module's buffer: decode it before the next call (a compile may grow the
        // memory and reads of single messages reuse the host buffer).
        byte[] view = readInto(inst, ptr(packed), outLen);
        ByteBuffer buf = ByteBuffer.wrap(view, 0, outLen).order(ByteOrder.LITTLE_ENDIAN);
        if (buf.getInt(0) != 0 && raw == null) {
            // The module could not parse the full context; the flags' filtered contexts may be fine.
            evaluateEachOn(inst, snap, batch, ctx, out);
            return;
        }
        int[] codes = new int[n];
        String[] messages = new String[n];
        int pos = 4 + 4 * n;
        for (int i = 0; i < n; i++) {
            codes[i] = buf.getInt(4 + 4 * i);
            if (BinaryResult.hasMessage(codes[i])) {
                if (outLen - pos < 4) {
                    throw new EvaluatorException("Batch output is truncated");
                }
                int m = buf.getInt(pos);
                if (m < 0 || m > outLen - pos - 4) {
                    throw new EvaluatorException("Batch output is truncated");
                }
                messages[i] = new String(view, pos + 4, m, StandardCharsets.UTF_8);
                pos += 4 + m;
            }
        }
        List<Integer> misses = null;
        for (int i = 0; i < n; i++) {
            if (cached && codes[i] == BinaryResult.CACHE_MISS) {
                if (misses == null) {
                    misses = new ArrayList<>();
                }
                misses.add(i);
                continue;
            }
            BinaryResult.Flag flag = cached ? batch.entries[i].binary : batch.plans[i].binary;
            out[i] = binaryResult(inst, codes[i], flag, messages[i]);
        }
        if (misses != null) {
            for (int i : misses) {
                // As before a single evaluation: the limit is checked per compile.
                if (cacheFull(inst)) {
                    clearCache(inst);
                }
                CompiledFlagEntry entry = batch.entries[i];
                int code = compileOn(inst, entry, contextPtr, contextLen, now);
                if (inst.compiled) {
                    noteCompiled(inst, snap, batch.keys[i], entry.hash);
                }
                out[i] = binaryResult(inst, code, entry.binary);
            }
        }
    }

    /**
     * Evaluates the items one by one on a checked-out instance, each with its filtered context, as
     * single evaluations do (the batch's context cannot be sent in full).
     */
    private void evaluateEachOn(WasmInstance inst, CacheSnapshot snap, BatchList batch, EvaluationContext ctx,
                                EvaluationResult<Object>[] out) {
        for (int i = 0; i < out.length; i++) {
            try {
                FlagPlan plan = batch.plans[i];
                int len = writeContext(inst, plan, ctx);
                long ptr = len > 0 ? inst.contextBufferPtr : 0;
                out[i] = snap.cacheFlags != null
                        ? evaluateCachedOn(inst, snap, batch.keys[i], batch.entries[i], ptr, len)
                        : evaluateByIndex(plan, ptr, len, inst);
            } catch (InvalidContextException e) {
                out[i] = engineError(e);
            } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
                // A trap: the instance is retired, the rest cannot run on it.
                inst.trapped = true;
                failRest(out, engineError(e));
                return;
            }
        }
    }

    /** Writes a batch's ids into the instance's batch buffer, growing it first when too small. */
    private static long writeBatchIds(WasmInstance inst, byte[] ids) throws EvaluatorException {
        if (ids.length > inst.batchCap) {
            // Geometric growth: a host whose batches grow reallocates rarely.
            int size = (int) Math.min(Integer.MAX_VALUE, Math.max(Math.max(ids.length, 2L * inst.batchCap), 1024));
            long ptr;
            try {
                if (inst.batchCap > 0) {
                    inst.deallocFunction.apply(inst.batchPtr, inst.batchCap);
                    inst.batchPtr = 0;
                    inst.batchCap = 0;
                }
                ptr = inst.allocFunction.apply(size)[0];
            } catch (RuntimeException | StackOverflowError e) {
                inst.trapped = true;
                throw new EvaluatorException("Failed to grow the batch buffer (the WASM instance is retired)", e);
            }
            if (ptr == 0) {
                inst.trapped = true;
                throw new EvaluatorException("Failed to allocate " + size + " bytes for a batch");
            }
            inst.batchPtr = ptr;
            inst.batchCap = size;
        }
        inst.memory.write((int) inst.batchPtr, ids);
        return inst.batchPtr;
    }

    private static void checkKey(String flagKey) {
        if (flagKey == null) {
            throw new IllegalArgumentException("flagKey must not be null");
        }
    }

    /** A context that cannot be sent: too large or not serializable. */
    private static final class InvalidContextException extends EvaluatorException {
        InvalidContextException(String message) {
            super(message);
        }

        InvalidContextException(String message, Throwable cause) {
            super(message, cause);
        }
    }

    /**
     * The result for a failure during an evaluation: engine failures (a spawn failure, a trap) are
     * results; only a closed evaluator throws.
     */
    private <T> EvaluationResult<T> failure(Throwable e) {
        if (closed && e instanceof IllegalStateException) {
            throw (IllegalStateException) e;
        }
        return engineError(e);
    }

    /** The ERROR result for a failure of the engine or the context: INVALID_CONTEXT or GENERAL. */
    private static <T> EvaluationResult<T> engineError(Throwable e) {
        EvaluationResult<T> r = new EvaluationResult<>();
        r.setReason("ERROR");
        r.setErrorCode(e instanceof InvalidContextException ? "INVALID_CONTEXT" : "GENERAL");
        r.setErrorMessage(e.getMessage() != null ? e.getMessage() : e.toString());
        return r;
    }

    /** {@link #evaluateFlag(Class, String, String)} with the value as decoded, not converted. */
    @SuppressWarnings("unchecked")
    private EvaluationResult<Object> evaluateRaw(String flagKey, String contextJson) throws EvaluatorException {
        // Load cache snapshot (lock-free volatile read)
        CacheSnapshot snap = current.cache;

        // Fast path: return cached result for static/disabled flags
        EvaluationResult<Object> cached = snap.preEvaluated.get(flagKey);
        if (cached != null) {
            return cached;
        }

        // Sent as given: the WASM module adds $flagd (replacing a caller's).
        byte[] contextBytes = rawContext(contextJson);

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.cacheFlags != null) {
            CompiledFlagEntry entry = snap.cacheFlags.get(flagKey);
            if (entry == null) {
                return flagNotFound(snap, flagKey);
            }
            return (EvaluationResult<Object>) evaluateCached(snap, flagKey, entry, null, contextBytes, null);
        }
        if (contextBytes.length > MAX_CONTEXT_SIZE) {
            throw new InvalidContextException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }

        // Unknown flags have no index: answered on the host
        if (snap.plans.get(flagKey) == null) {
            return flagNotFound(snap, flagKey);
        }

        // Acquire instance from pool
        WasmInstance inst = takeInstance();
        try {
            // Generation guard: if updateState completed between the snapshot read and the take,
            // answer from the instance's own generation
            if (snap != inst.generation.cache) {
                snap = inst.generation.cache;
                cached = snap.preEvaluated.get(flagKey);
                if (cached != null) {
                    return cached;
                }
            }
            FlagPlan plan = snap.plans.get(flagKey);
            if (plan == null) {
                return flagNotFound(snap, flagKey);
            }
            int contextLen = copyContextIn(inst, inst.context.copyOf(contextBytes));
            return evaluateByIndex(plan, contextLen > 0 ? inst.contextBufferPtr : 0, contextLen, inst);
        } finally {
            release(inst);
        }
    }

    /** The UTF-8 bytes of a raw JSON context (the module replaces a caller's {@code $flagd}). */
    private static byte[] rawContext(String contextJson) {
        if (contextJson == null || contextJson.isEmpty()) {
            return EMPTY_BYTES;
        }
        return contextJson.getBytes(StandardCharsets.UTF_8);
    }

    /**
     * Evaluates a flag with the {@code evaluate_by_index_bin} WASM export; the context is already
     * in WASM memory ({@code contextLen} bytes at {@code contextPtr}, normally the instance's
     * context buffer). A trap marks the instance for retirement.
     */
    @SuppressWarnings("unchecked")
    private static <T> EvaluationResult<T> evaluateByIndex(FlagPlan plan, long contextPtr, int contextLen,
                                                           WasmInstance inst) throws EvaluatorException {
        return (EvaluationResult<T>) evaluateByIndex(plan, contextPtr, contextLen, inst, null);
    }

    /**
     * {@link #evaluateByIndex(FlagPlan, long, int, WasmInstance)}, decoded with
     * {@link #decoded}: a {@link ProviderEvaluation} of {@code direct} where it can take the
     * result as is, else the {@link EvaluationResult}.
     */
    private static Object evaluateByIndex(FlagPlan plan, long contextPtr, int contextLen,
                                          WasmInstance inst, Class<?> direct) throws EvaluatorException {
        try {
            long[] args = inst.args4;
            args[0] = plan.index;
            args[1] = contextPtr;
            args[2] = contextLen;
            args[3] = nowSeconds();
            int code = (int) inst.evaluateByIndexBinFunction.apply(args)[0];
            return decoded(inst, code, plan.binary, direct);
        } catch (RuntimeException | StackOverflowError e) {
            inst.trapped = true;
            throw new EvaluatorException("Failed to evaluate flag by index: " + plan.index
                    + " (the WASM instance is retired)", e);
        }
    }

    /**
     * The result of a binary evaluation code for a typed resolution: with {@code direct} set, the
     * {@link ProviderEvaluation} built straight from the code and the variant table when the code
     * needs nothing else (no message, no error, a value of exactly that type; see
     * {@link BinaryResult#toProviderEvaluation}), skipping the {@link EvaluationResult} (#386);
     * otherwise the decoded {@link EvaluationResult}. Called while the instance is held: the
     * general path may read the code's message from it.
     */
    private static Object decoded(WasmInstance inst, int code, BinaryResult.Flag flag, Class<?> direct) {
        if (direct != null && flag != null) {
            ProviderEvaluation<?> evaluation = BinaryResult.toProviderEvaluation(code, flag, direct);
            if (evaluation != null) {
                return evaluation;
            }
        }
        return binaryResult(inst, code, flag);
    }

    /**
     * The general decode of a binary code ({@link #binaryResult(WasmInstance, int, BinaryResult.Flag,
     * String)}) with the code's message given, so no instance is needed (tests).
     */
    static <T> EvaluationResult<T> binaryResultWithMessage(int code, BinaryResult.Flag flag, String message) {
        return binaryResult(null, code, flag, message);
    }

    /**
     * Rebuilds the result of a binary evaluation code, reading the error message from the module
     * when the code has one. A code that does not fit the layout or the table (fetched with the
     * same state, so not expected) is a GENERAL error.
     */
    private static <T> EvaluationResult<T> binaryResult(WasmInstance inst, int code, BinaryResult.Flag flag) {
        return binaryResult(inst, code, flag, null);
    }

    /**
     * {@link #binaryResult(WasmInstance, int, BinaryResult.Flag)} with the code's message given
     * (batch output); null reads it from the module.
     */
    private static <T> EvaluationResult<T> binaryResult(WasmInstance inst, int code, BinaryResult.Flag flag,
                                                        String message) {
        EvaluationResult<T> result = flag != null ? BinaryResult.decode(code, flag) : null;
        if (result == null) {
            result = new EvaluationResult<>();
            result.setReason("ERROR");
            result.setErrorCode("GENERAL");
            result.setErrorMessage("Binary result 0x" + Integer.toHexString(code) + " does not fit the variant table");
            return result;
        }
        // The core's own FALLBACK is reported as DEFAULT; a rule's reason (extras) is not mapped.
        result.setReason(normalizeReason(result.getReason()));
        if (BinaryResult.hasExtras(code)) {
            String extras = message != null ? message : readBinaryMessage(inst);
            if (!BinaryResult.applyExtras(result, extras, flag, OBJECT_MAPPER)) {
                EvaluationResult<T> error = new EvaluationResult<>();
                error.setReason("ERROR");
                error.setErrorCode("GENERAL");
                error.setErrorMessage("Binary result extras are not valid: " + extras);
                return error;
            }
        } else if (BinaryResult.hasMessage(code)) {
            result.setErrorMessage(message != null ? message : readBinaryMessage(inst));
        }
        return result;
    }

    /** The pointer in the upper 32 bits of a packed {@code (ptr << 32) | len} export result. */
    private static int ptr(long packed) {
        return (int) (packed >>> 32);
    }

    /** The length in the lower 32 bits of a packed export result. */
    private static int len(long packed) {
        return (int) (packed & 0xFFFFFFFFL);
    }

    /** The message of the last binary result: a module-owned buffer, not freed. */
    private static String readBinaryMessage(WasmInstance inst) {
        long packed = inst.binaryMessageFunction.apply()[0];
        int ptr = ptr(packed);
        int len = len(packed);
        return new String(readInto(inst, ptr, len), 0, len, StandardCharsets.UTF_8);
    }

    /**
     * Writes the flag's context into the instance's host buffer, filtered to the flag's required
     * keys when they are known, else in full (the module adds {@code $flagd} and a default
     * {@code targetingKey}), and copies it into the instance's pre-allocated WASM context buffer with one bulk
     * write.
     *
     * @return the context length in bytes
     */
    private static int writeContext(WasmInstance inst, FlagPlan plan, EvaluationContext ctx)
            throws EvaluatorException {
        final int len;
        try {
            len = plan != null && plan.context != null
                    ? inst.context.write(plan.context, ctx)
                    : inst.context.writeFull(ctx);
        } catch (RuntimeException e) {
            throw new InvalidContextException("Failed to serialize context", e);
        }
        return copyContextIn(inst, len);
    }

    /** The current Unix time in seconds: {@code $flagd.timestamp}, set by the module. */
    private static long nowSeconds() {
        return System.currentTimeMillis() / 1000;
    }

    /**
     * Copies the first {@code len} bytes of the instance's context buffer into WASM memory,
     * growing the WASM context buffer first when it is too small.
     */
    private static int copyContextIn(WasmInstance inst, int len) throws EvaluatorException {
        if (len > MAX_CONTEXT_SIZE) {
            throw new InvalidContextException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }
        if (len > inst.contextBufferSize) {
            growContextBuffer(inst, len);
        }
        inst.memory.write((int) inst.contextBufferPtr, inst.context.buffer(), 0, len);
        return len;
    }

    /**
     * Replaces the instance's WASM context buffer with one of at least {@code len} bytes
     * (doubling, at most {@link #MAX_CONTEXT_SIZE}). The instance keeps it: its memory would not
     * shrink after a temporary buffer either (#277). A trap marks the instance for retirement.
     */
    private static void growContextBuffer(WasmInstance inst, int len) throws EvaluatorException {
        int size = (int) Math.min(Math.max(len, 2L * inst.contextBufferSize), MAX_CONTEXT_SIZE);
        long ptr;
        try {
            ptr = inst.allocFunction.apply(size)[0];
            if (ptr != 0) {
                inst.deallocFunction.apply(inst.contextBufferPtr, inst.contextBufferSize);
            }
        } catch (RuntimeException | StackOverflowError e) {
            inst.trapped = true;
            throw new EvaluatorException("Failed to grow the context buffer (the WASM instance is retired)", e);
        }
        if (ptr == 0) {
            throw new EvaluatorException("Failed to grow the context buffer to " + size + " bytes");
        }
        inst.contextBufferPtr = ptr;
        inst.contextBufferSize = size;
    }

    /**
     * Copies {@code len} bytes at {@code ptr} out of the instance's WASM memory into its reusable
     * result buffer (grown when needed), eight bytes per read. Avoids the per-call array that
     * {@link Memory#readBytes} allocates.
     */
    private static byte[] readInto(WasmInstance inst, int ptr, int len) {
        byte[] dst = inst.result;
        if (dst.length < len) {
            dst = new byte[Math.max(len, dst.length * 2)];
            inst.result = dst;
        }
        Memory mem = inst.memory;
        int i = 0;
        for (; i + 8 <= len; i += 8) {
            long v = mem.readLong(ptr + i); // little-endian, like WASM memory
            dst[i] = (byte) v;
            dst[i + 1] = (byte) (v >>> 8);
            dst[i + 2] = (byte) (v >>> 16);
            dst[i + 3] = (byte) (v >>> 24);
            dst[i + 4] = (byte) (v >>> 32);
            dst[i + 5] = (byte) (v >>> 40);
            dst[i + 6] = (byte) (v >>> 48);
            dst[i + 7] = (byte) (v >>> 56);
        }
        for (; i < len; i++) {
            dst[i] = mem.read(ptr + i);
        }
        return dst;
    }

    /**
     * Evaluates a flag with an EvaluationContext.
     *
     * <p>The value is converted to {@code type}: {@code Boolean} and {@code String} must match,
     * {@code Integer} accepts a number without a fractional part that fits an {@code int}
     * ({@code 2.0}, not {@code 2.5}), {@code Double} accepts any number (an integer beyond 2^53
     * loses precision), and {@code Value} wraps any value, objects included. Any other class
     * accepts a value that is an instance of it, so {@code Object} returns the value as decoded.
     * A value that does not fit gives a result with reason {@code ERROR} and error code
     * {@code TYPE_MISMATCH} instead of a value.
     *
     * @param <T>     the type of the flag value
     * @param type    the type the flag value is converted to
     * @param flagKey the key of the flag to evaluate
     * @param context the evaluation context
     * @return the evaluation result containing value, variant, reason, and metadata
     * @throws IllegalArgumentException if {@code flagKey} is null
     * @throws IllegalStateException    if the evaluator is closed
     */
    public <T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, EvaluationContext context) {
        checkKey(flagKey);
        ensureOpen();
        try {
            // Without a direct type the result is always an EvaluationResult.
            @SuppressWarnings("unchecked")
            EvaluationResult<Object> raw = (EvaluationResult<Object>) evaluateRaw(flagKey, context, null);
            return coerceResult(type, raw);
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            return failure(e);
        }
    }

    /**
     * {@link #evaluateFlag(Class, String, EvaluationContext)} with the value as decoded, not
     * converted. Binary results are decoded with {@link #decoded}: with {@code direct}
     * set, the result is a {@link ProviderEvaluation} of that type where the code allows it, else
     * (and for pre-evaluated, unknown and error results) an {@link EvaluationResult}.
     */
    private Object evaluateRaw(String flagKey, EvaluationContext context, Class<?> direct)
            throws EvaluatorException {
        // Load cache snapshot (lock-free volatile read)
        CacheSnapshot snap = current.cache;

        // Fast path: return cached result for static/disabled flags
        EvaluationResult<Object> cached = snap.preEvaluated.get(flagKey);
        if (cached != null) {
            return cached;
        }

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.cacheFlags != null) {
            CompiledFlagEntry entry = snap.cacheFlags.get(flagKey);
            if (entry == null) {
                return flagNotFound(snap, flagKey);
            }
            return evaluateCached(snap, flagKey, entry, context, null, direct);
        }

        // Unknown flags have no index: answered on the host
        if (snap.plans.get(flagKey) == null) {
            return flagNotFound(snap, flagKey);
        }

        WasmInstance inst = takeInstance();
        try {
            // Generation guard: if the instance is on a different config generation than the
            // snapshot we read, re-read the snapshot and re-check the pre-evaluated cache.
            if (snap != inst.generation.cache) {
                snap = inst.generation.cache;
                cached = snap.preEvaluated.get(flagKey);
                if (cached != null) {
                    return cached;
                }
            }
            FlagPlan plan = snap.plans.get(flagKey);
            if (plan == null) {
                return flagNotFound(snap, flagKey);
            }

            // The context is filtered to the keys the targeting rule references when they
            // are known; the module adds $flagd.flagKey, $flagd.timestamp (passed as an
            // argument); no default targetingKey.
            EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;
            int contextLen = writeContext(inst, plan, ctx);
            return evaluateByIndex(plan, contextLen > 0 ? inst.contextBufferPtr : 0, contextLen, inst, direct);
        } finally {
            release(inst);
        }
    }

    // ─────────────────────────────────────────────────────────
    // Compile-cache mode (Builder#compileCache)
    //
    // updateState validates and parses the configuration once (prepare_flags on a single
    // instance) and keeps, per targeting flag, a self-contained payload and its 64-bit content
    // hash in an immutable CacheSnapshot ("cold storage"), published with one volatile write.
    // WASM instances hold no flag state: each compiles a flag on first use (eval_compile_bin) and
    // serves later calls from its own cache (eval_cached_bin). Every update makes a new generation
    // (same instance memory, new snapshot), incrementally (#329): it sends the reuse token of every
    // flag it holds (prepare_flags_since), the module prepares only the flags that changed, and
    // the next snapshot is the current one with those replaced. Payload hashes are content
    // addresses, so the instances keep their compile caches across generations and forget only
    // the hashes of the flags that changed or went away (ForgetLog, tidyCache).
    //
    // Thread safety: an evaluation answers from the snapshot it read; per-instance
    // cache bookkeeping is touched only by the thread that has checked the instance out of the
    // pool. Updates are serialized by updateLock and run on a new instance, so evaluations keep
    // running on the pool during an update.
    // ─────────────────────────────────────────────────────────

    /**
     * Compile-cache update on the loader instance (#329): sends the reuse token of every flag the
     * current snapshot holds ({@code prepare_flags_since}), so only the flags that changed are
     * prepared, and returns the next generation: the current snapshot with those replaced
     * (incremental), or a snapshot of the response alone (a whole prepare). Returns null when
     * nothing changed: the current generation stays. Instances hold no flag state, so the new
     * generation starts from the same memory as the current one, and its pool instances keep
     * their compile caches: the generation lists the hashes no flag uses any more, which
     * {@link #applyUpdate} logs for them to forget once it is published.
     */
    private Generation loadCached(WasmInstance inst, byte[] configBytes, String[] knownKeys, byte[] known)
            throws EvaluatorException {
        Generation oldGen = current;
        CacheSnapshot old = oldGen.cache;
        Prepared prep = prepareOn(inst, configBytes, known);
        PrepareResult prepared = prep.result;
        if (!prepared.isSuccess()) {
            throw new EvaluatorException(
                    prepared.getError() != null ? prepared.getError() : "prepare_flags returned success=false");
        }

        Map<String, String> hashes = prepared.getHashes() != null ? prepared.getHashes() : Collections.emptyMap();
        int[] stale = prepared.getStale() != null ? prepared.getStale() : new int[0];
        boolean incremental = prepared.isIncremental() && old.cacheFlags != null;
        lastIncremental = incremental;
        if (incremental && stale.length == 0 && hashes.isEmpty() && old.untokened.isEmpty()) {
            // Every flag held is unchanged (and so are the flag-set metadata and $evaluators,
            // which every token covers): nothing to publish.
            return null;
        }

        Map<String, CompiledFlagEntry> entries = new HashMap<>();
        if (prepared.getCacheFlags() != null) {
            for (Map.Entry<String, PrepareResult.PreparedFlag> e : prepared.getCacheFlags().entrySet()) {
                PrepareResult.PreparedFlag f = e.getValue();
                BinaryResult.Flag binary;
                try {
                    binary = BinaryResult.Flag.fromPayload(OBJECT_MAPPER, OBJECT_MAPPER.readTree(f.getPayload()));
                } catch (Exception ex) {
                    throw new EvaluatorException("Failed to read the payload of flag " + e.getKey(), ex);
                }
                entries.put(e.getKey(), new CompiledFlagEntry(
                        f.getHash().longValue(), f.getPayload().getBytes(StandardCharsets.UTF_8), binary));
            }
        }
        Map<String, byte[]> tokens = new HashMap<>();
        if (prepared.getReuse() != null) {
            try {
                for (Map.Entry<String, String> e : prepared.getReuse().entrySet()) {
                    tokens.put(e.getKey(), PrepareResult.tokenRecord(e.getValue()));
                }
            } catch (IllegalArgumentException e) {
                throw new EvaluatorException("Failed to read a reuse token", e);
            }
        }

        // Compile-cache instances hold no flag table: no index-based calls, whatever the module sends.
        prepared.setFlagIndices(null);

        long gen = oldGen.id + 1;
        CacheSnapshot base;
        try {
            base = buildCacheSnapshot(gen, prepared, null, null);
        } catch (IllegalArgumentException e) {
            throw new EvaluatorException("Failed to convert flag-set metadata", e);
        }

        Map<String, EvaluationResult<Object>> preEvaluated;
        Map<String, Set<String>> requiredContextKeys;
        Map<String, CompiledFlagEntry> cacheFlags;
        Map<String, String> allHashes;
        Map<String, byte[]> reuse;
        // The flags whose entries in the current snapshot no longer hold, each once.
        Collection<String> gone;
        List<String> changed;
        if (incremental) {
            // Those of stale tokens, those held without a token (always prepared again when
            // present) and those prepared again.
            Set<String> g = new LinkedHashSet<>();
            for (int i : stale) {
                if (i >= 0 && i < knownKeys.length) {
                    g.add(knownKeys[i]);
                }
            }
            g.addAll(old.untokened);
            g.addAll(hashes.keySet());
            gone = g;
            preEvaluated = merged(old.preEvaluated, gone, base.preEvaluated);
            requiredContextKeys = merged(old.requiredContextKeys, gone, base.requiredContextKeys);
            cacheFlags = merged(old.cacheFlags, gone, entries);
            allHashes = merged(old.hashes, gone, hashes);
            reuse = merged(old.reuse, gone, tokens);
            changed = changedSince(old.hashes, hashes, gone);
        } else {
            gone = old.cacheFlags != null ? old.cacheFlags.keySet() : Collections.emptySet();
            preEvaluated = base.preEvaluated;
            requiredContextKeys = base.requiredContextKeys;
            cacheFlags = entries;
            allHashes = new HashMap<>(hashes);
            reuse = tokens;
            changed = changedFlags(old.hashes, hashes);
        }
        List<String> untokened = new ArrayList<>();
        for (String k : hashes.keySet()) {
            if (!tokens.containsKey(k)) {
                untokened.add(k);
            }
        }

        Map<String, BinaryResult.Flag> binaryFlags = new HashMap<>(cacheFlags.size() * 2);
        for (Map.Entry<String, CompiledFlagEntry> e : cacheFlags.entrySet()) {
            binaryFlags.put(e.getKey(), e.getValue().binary);
        }
        CacheSnapshot cache = new CacheSnapshot(gen, preEvaluated, requiredContextKeys, base.flagIndices,
                base.flagSetMetadata, Collections.unmodifiableMap(cacheFlags),
                Collections.unmodifiableMap(allHashes), base.notFoundMetadata, binaryFlags);
        cache.reuse = reuse;
        cache.untokened = untokened;

        // Recycle reference: the setup memory, what this prepare needed (measured on the loader),
        // or, after an incremental prepare, which measured only the changed flags, what the last
        // whole prepare needed per flag scaled to the merged set, whichever is largest.
        int preparedPages = inst.memory.pages();
        int basePages = loaderBase != null ? loaderBase.pages : oldGen.pages;
        double perFlag;
        int recyclePages = Math.max(oldGen.pages, preparedPages);
        if (incremental) {
            perFlag = oldGen.prepPagesPerFlag;
            recyclePages = Math.max(recyclePages,
                    basePages + (int) Math.ceil(perFlag * allHashes.size()));
        } else if (hashes.size() >= MIN_FLAGS_TO_MEASURE) {
            perFlag = (double) Math.max(0, preparedPages - basePages) / hashes.size();
        } else {
            perFlag = DEFAULT_PREPARE_PAGES_PER_FLAG;
        }
        Generation next = new Generation(gen, oldGen.memory, oldGen.pages, recyclePages,
                oldGen.contextBufferPtr, oldGen.contextBufferSize, cache);
        next.prepPagesPerFlag = perFlag;
        // What Strict validates before the publish: the prepare's reduced configuration when this
        // update is incremental here. When it is not (a whole prepare, or the first one, with no
        // compile cache to merge into, even if the module prepared incrementally), the whole
        // configuration is validated: next.reduced stays null.
        next.reduced = incremental ? prep.reduced : null;
        next.result = new UpdateStateResult(true, null, changed);

        // The compiled hashes no flag uses any more: removed, or prepared with another payload.
        if (old.cacheFlags != null) {
            long[] forget = new long[gone.size()];
            int n = 0;
            for (String k : gone) {
                CompiledFlagEntry was = old.cacheFlags.get(k);
                if (was == null) {
                    continue;
                }
                CompiledFlagEntry now = cacheFlags.get(k);
                if (now == null || now.hash != was.hash) {
                    forget[n++] = was.hash;
                }
            }
            if (n > old.cacheFlags.size() / 2) {
                // Most compiled flags are gone: every instance clears its cache instead.
                next.forgetAll = true;
            } else {
                next.forget = Arrays.copyOf(forget, n);
            }
        }
        return next;
    }

    /** A copy of {@code old} without the keys {@code gone}, with {@code changed} put in. */
    private static <V> Map<String, V> merged(Map<String, V> old, Collection<String> gone, Map<String, V> changed) {
        Map<String, V> m = old != null ? new HashMap<>(old) : new HashMap<>();
        for (String k : gone) {
            m.remove(k);
        }
        m.putAll(changed);
        return m;
    }

    /**
     * {@link #changedFlags} for an incremental update: only the flags in the response
     * ({@code hashes}) and those gone from {@code old} can have changed.
     */
    private static List<String> changedSince(Map<String, String> old, Map<String, String> hashes,
                                             Collection<String> gone) {
        Map<String, String> before = old != null ? old : Collections.emptyMap();
        List<String> changed = new ArrayList<>();
        for (String k : gone) {
            String now = hashes.get(k);
            String was = before.get(k);
            if (now == null ? was != null : !now.equals(was)) {
                changed.add(k);
            }
        }
        changed.sort(FlagEvaluator::compareCodePoints);
        return changed;
    }

    /** A {@code prepare_flags_since} response and, after an incremental prepare, what it loaded. */
    private static final class Prepared {
        final PrepareResult result;
        final byte[] reduced;

        Prepared(PrepareResult result, byte[] reduced) {
            this.result = result;
            this.reduced = reduced;
        }
    }

    /**
     * Calls {@code prepare_flags_since} on an instance with the reuse token records
     * {@code known} (none: a whole prepare); after a successful prepare, takes
     * {@code take_load_reduced}.
     */
    private static Prepared prepareOn(WasmInstance inst, byte[] configBytes, byte[] known)
            throws EvaluatorException {
        long configPtr = inst.allocFunction.apply(configBytes.length)[0];
        long knownPtr = 0;
        try {
            inst.memory.write((int) configPtr, configBytes);
            if (known.length > 0) {
                knownPtr = inst.allocFunction.apply(known.length)[0];
                inst.memory.write((int) knownPtr, known);
            }
            long packed = inst.prepareFlagsFunction.apply(configPtr, configBytes.length, knownPtr, known.length)[0];
            int resultPtr = ptr(packed);
            int resultLen = len(packed);
            byte[] resultBytes = inst.memory.readBytes(resultPtr, resultLen);
            inst.deallocFunction.apply(resultPtr, resultLen);
            PrepareResult result = OBJECT_MAPPER.readValue(resultBytes, PrepareResult.class);
            return new Prepared(result, result.isSuccess() ? takeReduced(inst) : null);
        } catch (Exception e) {
            throw new EvaluatorException("Failed to update state", e);
        } finally {
            if (knownPtr != 0) {
                inst.deallocFunction.apply(knownPtr, known.length);
            }
            inst.deallocFunction.apply(configPtr, configBytes.length);
        }
    }

    /**
     * ERROR/FLAG_NOT_FOUND answered by the host, without WASM, with the flag-set metadata; before the
     * first configuration, the module's error for an evaluation without state.
     */
    private static <T> EvaluationResult<T> flagNotFound(CacheSnapshot snap, String flagKey) {
        EvaluationResult<T> r = new EvaluationResult<>();
        if (snap.generation == 0) {
            r.setReason("ERROR");
            r.setErrorCode("FLAG_NOT_FOUND");
            r.setErrorMessage("Flag '" + flagKey + "' not found: no configuration is loaded");
            return r;
        }
        r.setReason("ERROR");
        r.setErrorCode("FLAG_NOT_FOUND");
        r.setErrorMessage("Flag '" + flagKey + "' not found in configuration");
        r.setFlagMetadata(snap.notFoundMetadata);
        return r;
    }

    /**
     * Writes the context into the instance's WASM context buffer: filtered to the flag's
     * required keys when they are known, else in full. The module adds {@code $flagd} (no default
     * {@code targetingKey}).
     *
     * @return the context length in bytes
     */
    private int fillContext(WasmInstance inst, CacheSnapshot snap, String flagKey, EvaluationContext context)
            throws EvaluatorException {
        EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;
        return writeContext(inst, snap.plans.get(flagKey), ctx);
    }

    /**
     * Compile-cache evaluation on a pooled instance. The context is either an
     * {@link EvaluationContext} or, when that is null, raw JSON bytes. The result is decoded with
     * {@link #decoded} ({@code direct}: see there).
     */
    private Object evaluateCached(
            CacheSnapshot snap, String flagKey, CompiledFlagEntry entry,
            EvaluationContext context, byte[] rawContext, Class<?> direct) throws EvaluatorException {
        if (rawContext != null && rawContext.length > MAX_CONTEXT_SIZE) {
            throw new InvalidContextException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }
        Runnable hook = beforeTakeHook;
        if (hook != null) {
            beforeTakeHook = null;
            hook.run();
        }
        WasmInstance inst = takeInstance();
        try {
            // Any instance serves any snapshot: its compile cache is keyed by payload hash. Before
            // the context is written: forgetting goes through the context buffer.
            tidyCache(inst);
            int contextLen = rawContext != null
                    ? copyContextIn(inst, inst.context.copyOf(rawContext))
                    : fillContext(inst, snap, flagKey, context);
            return evaluateCachedOn(inst, snap, flagKey, entry, contextLen > 0 ? inst.contextBufferPtr : 0,
                    contextLen, direct);
        } finally {
            release(inst);
        }
    }

    /**
     * Gets an instance's compile cache ready for one more flag: clears it when it is at the limit
     * or behind the forget log, and otherwise drops the hashes the log gained since the instance
     * last looked and those it compiled from a replaced snapshot (see {@link #noteCompiled}).
     * Uses the context buffer: call it before the context is written. A trap marks the instance
     * for retirement.
     */
    private void tidyCache(WasmInstance inst) throws EvaluatorException {
        try {
            if (cacheFull(inst)) {
                clearCache(inst);
                return;
            }
            long epoch = inst.forgotEpoch;
            long[] logged = null;
            int n = 0;
            if (epoch != forgets.epoch()) {
                logged = forgets.since(epoch);
                if (logged == null) {
                    // The log no longer reaches back to this instance.
                    clearCache(inst);
                    return;
                }
                n = logged.length - 1;
                epoch = logged[n];
            }
            int total = n + inst.staleCount;
            if (total > inst.cacheCount) {
                // More hashes than the cache has flags: dropping everything is cheaper.
                clearCache(inst);
                return;
            }
            if (total > 0) {
                long[] hashes = new long[total];
                if (n > 0) {
                    System.arraycopy(logged, 0, hashes, 0, n);
                }
                System.arraycopy(inst.staleCompiled, 0, hashes, n, inst.staleCount);
                forgetOn(inst, hashes);
                readCacheBytes(inst);
            }
            inst.staleCount = 0;
            inst.forgotEpoch = epoch;
        } catch (RuntimeException | StackOverflowError e) {
            inst.trapped = true;
            throw new EvaluatorException("Failed to tidy the compile cache (the WASM instance is retired)", e);
        }
    }

    /**
     * Drops {@code hashes} from the instance's compile cache ({@code forget_cached}), through the
     * context buffer in chunks: no allocation in the instance, so catching up never grows its
     * memory.
     */
    private static void forgetOn(WasmInstance inst, long[] hashes) {
        int chunk = inst.contextBufferSize / 8;
        ByteBuffer buf = ByteBuffer.allocate(8 * Math.min(hashes.length, chunk)).order(ByteOrder.LITTLE_ENDIAN);
        for (int from = 0; from < hashes.length; from += chunk) {
            int n = Math.min(chunk, hashes.length - from);
            buf.clear();
            for (int i = 0; i < n; i++) {
                buf.putLong(hashes[from + i]);
            }
            inst.memory.write((int) inst.contextBufferPtr, buf.array(), 0, 8 * n);
            long dropped = inst.forgetCachedFunction.apply(inst.contextBufferPtr, 8 * n)[0];
            inst.cacheCount = (int) Math.max(0, inst.cacheCount - dropped);
        }
    }

    /** Drops an instance's whole compile cache. */
    private void clearCache(WasmInstance inst) {
        long epoch = forgets.epoch(); // the cleared cache holds nothing older
        inst.clearCacheFunction.apply();
        inst.cacheCount = 0;
        inst.cacheBytes = 0;
        inst.staleCount = 0;
        inst.forgotEpoch = epoch;
    }

    /**
     * Records that the instance compiled {@code hash} for {@code key} from {@code snap}: when an
     * update has replaced {@code snap} meanwhile and the current snapshot holds the key with
     * another hash (or not at all), the hash may be one the update logged for the instances to
     * forget, and that this instance applied before compiling it. It forgets it on its next
     * {@link #tidyCache}. A flag the update left unchanged stays compiled.
     */
    private void noteCompiled(WasmInstance inst, CacheSnapshot snap, String key, long hash) {
        if (snap == null) {
            return;
        }
        CacheSnapshot cur = current.cache;
        if (cur == snap) {
            return;
        }
        CompiledFlagEntry now = cur.cacheFlags != null ? cur.cacheFlags.get(key) : null;
        if (now == null || now.hash != hash) {
            if (inst.staleCount == inst.staleCompiled.length) {
                inst.staleCompiled = Arrays.copyOf(inst.staleCompiled, Math.max(4, 2 * inst.staleCount));
            }
            inst.staleCompiled[inst.staleCount++] = hash;
        }
    }

    /**
     * Evaluates a flag through this instance's compile cache ({@code eval_cached_bin}); on a miss
     * compiles the payload, caches it and evaluates ({@code eval_compile_bin}). The context, already
     * in WASM memory ({@code contextLen} bytes at {@code contextPtr}), is reused on a miss. The
     * cache is cleared first when a limit is reached (see {@link #cacheFull}). {@code snap} and {@code key} say
     * where the entry comes from (see {@link #noteCompiled}; null snap: not recorded). A trap
     * marks the instance for retirement.
     */
    @SuppressWarnings("unchecked")
    private <T> EvaluationResult<T> evaluateCachedOn(WasmInstance inst, CacheSnapshot snap, String key,
            CompiledFlagEntry entry, long contextPtr, int contextLen) throws EvaluatorException {
        return (EvaluationResult<T>) evaluateCachedOn(inst, snap, key, entry, contextPtr, contextLen, null);
    }

    /**
     * {@link #evaluateCachedOn(WasmInstance, CacheSnapshot, String, CompiledFlagEntry, long, int)},
     * decoded with {@link #decoded} ({@code direct}: see there).
     */
    private Object evaluateCachedOn(WasmInstance inst, CacheSnapshot snap, String key,
            CompiledFlagEntry entry, long contextPtr, int contextLen, Class<?> direct) throws EvaluatorException {
        try {
            if (cacheFull(inst)) {
                clearCache(inst);
            }
            long now = nowSeconds();
            long[] args = inst.args4;
            args[0] = entry.hash;
            args[1] = contextPtr;
            args[2] = contextLen;
            args[3] = now;
            int code = (int) inst.evalCachedBinFunction.apply(args)[0];
            if (code == BinaryResult.CACHE_MISS) {
                code = compileOn(inst, entry, contextPtr, contextLen, now);
                if (inst.compiled) {
                    noteCompiled(inst, snap, key, entry.hash);
                }
            }
            return decoded(inst, code, entry.binary, direct);
        } catch (RuntimeException | StackOverflowError e) {
            inst.trapped = true;
            throw new EvaluatorException("Failed to evaluate flag (the WASM instance is retired)", e);
        }
    }

    /**
     * Compiles a flag into the instance's cache ({@code eval_compile_bin}) and evaluates it;
     * returns the code and sets {@link WasmInstance#compiled} to whether the cache gained the flag.
     */
    private int compileOn(WasmInstance inst, CompiledFlagEntry entry, long contextPtr, int contextLen,
                          long now) {
        long flagPtr = inst.allocFunction.apply(entry.payload.length)[0];
        inst.memory.write((int) flagPtr, entry.payload);
        int code = (int) inst.evalCompileBinFunction.apply(
                entry.hash, flagPtr, entry.payload.length, contextPtr, contextLen, now)[0];
        inst.deallocFunction.apply(flagPtr, entry.payload.length);
        if (((code >>> BinaryResult.ERROR_SHIFT) & BinaryResult.FIELD_MASK) != 0) {
            // An error result: the payload may not have compiled (nothing cached). Rare; ask the
            // module rather than guess.
            int n = (int) inst.cacheLenFunction.apply()[0];
            inst.compiled = n > inst.cacheCount;
            inst.cacheCount = n;
        } else {
            inst.compiled = true;
            inst.cacheCount++;
        }
        readCacheBytes(inst);
        return code;
    }

    /**
     * Whether an instance's compile cache is at the flag limit or the byte budget: it is cleared
     * before the next compile.
     */
    private boolean cacheFull(WasmInstance inst) {
        return (compileCacheLimit > 0 && inst.cacheCount >= compileCacheLimit)
                || (compileCacheBytes > 0 && inst.cacheBytes >= compileCacheBytes);
    }

    /** Refreshes an instance's estimated cache bytes ({@code cache_bytes}), with a byte budget only. */
    private void readCacheBytes(WasmInstance inst) {
        if (compileCacheBytes > 0) {
            inst.cacheBytes = inst.cacheBytesFunction.apply()[0] & 0xFFFF_FFFFL;
        }
    }

    /**
     * Test hook, run once by the next compile-cache evaluation after it read the snapshot and
     * before it takes an instance: lets a test run an update in between. Set and read by the same
     * thread.
     */
    Runnable beforeTakeHook;

    // Diagnostics of the last update, written under the update lock (tests and benchmarks): the
    // time it spent retiring, closing and spawning instances after it published, and whether its
    // prepare was incremental (compile-cache mode).
    private volatile long lastHousekeepingNanos;
    private volatile boolean lastIncremental;

    /** Nanoseconds the last update spent on pool housekeeping (retire, close, spawn) after publishing. */
    long lastHousekeepingNanos() {
        return lastHousekeepingNanos;
    }

    /** Whether the last compile-cache update's prepare was incremental (tests). */
    boolean lastUpdateIncremental() {
        return lastIncremental;
    }

    /** Test hook: the next batch call into the module traps (see {@link #evaluateOutOfBounds}). */
    volatile boolean trapNextBatch;

    /**
     * Test hook: evaluates a targeting flag with a context pointer past the end of linear memory,
     * so the guest traps reading it. Exercises recovery without changing the module.
     */
    <T> EvaluationResult<T> evaluateOutOfBounds(String flagKey) throws EvaluatorException {
        long badPtr = 0x7FFF_0000L; // far beyond any memory these tests use
        WasmInstance inst = takeInstance();
        try {
            CacheSnapshot snap = compileCache ? current.cache : inst.generation.cache;
            if (snap.cacheFlags != null) {
                return evaluateCachedOn(inst, null, flagKey, snap.cacheFlags.get(flagKey), badPtr, 64);
            }
            return evaluateByIndex(snap.plans.get(flagKey), badPtr, 64, inst);
        } finally {
            release(inst);
        }
    }

    private WasmInstance takeInstance() throws EvaluatorException {
        try {
            return pool.take();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new EvaluatorException("Interrupted while acquiring WASM instance", e);
        }
    }

    /** Takes every live instance out of the pool (blocks until all are free). */
    private List<WasmInstance> drainPool() throws EvaluatorException {
        try {
            return pool.drain();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new EvaluatorException("Interrupted while draining the pool", e);
        }
    }

    /** The current host-side pre-evaluated results (diagnostics and tests). */
    Map<String, EvaluationResult<Object>> preEvaluatedFlags() {
        return current.cache.preEvaluated;
    }

    /** The current context keys per flag, used to filter the context on the host (diagnostics and tests). */
    Map<String, Set<String>> requiredContextKeys() {
        return current.cache.requiredContextKeys;
    }

    /** The current flag indices for {@code evaluate_by_index_bin}; stateful mode (diagnostics and tests). */
    Map<String, Integer> flagIndices() {
        return current.cache.flagIndices;
    }

    /**
     * Total number of flags compiled across all pool instances (compile-cache mode diagnostics;
     * 0 otherwise). Blocks evaluations while it runs.
     */
    int compileCacheCount() throws EvaluatorException {
        List<WasmInstance> instances = drainPool();
        try {
            int total = 0;
            for (WasmInstance inst : instances) {
                if (inst.cacheLenFunction != null) {
                    total += (int) inst.cacheLenFunction.apply()[0];
                }
            }
            return total;
        } finally {
            pool.putAll(instances);
        }
    }

    /**
     * Total estimated compiled bytes across all pool instances' caches (compile-cache mode
     * diagnostics; 0 otherwise). Blocks evaluations while it runs.
     */
    long compileCacheBytes() throws EvaluatorException {
        List<WasmInstance> instances = drainPool();
        try {
            long total = 0;
            for (WasmInstance inst : instances) {
                if (compileCache) {
                    ExportFunction fn = inst.cacheBytesFunction != null
                            ? inst.cacheBytesFunction : inst.instance.export("cache_bytes");
                    total += fn.apply()[0] & 0xFFFF_FFFFL;
                }
            }
            return total;
        } finally {
            pool.putAll(instances);
        }
    }

    /**
     * Evaluates each flag once on every pool instance: the worst-case compile-cache fill
     * (diagnostics and benchmarks). Blocks evaluations while it runs.
     */
    void evaluateOnEveryInstance(Iterable<String> flagKeys, EvaluationContext context) throws EvaluatorException {
        List<WasmInstance> instances = drainPool();
        try {
            for (WasmInstance inst : instances) {
                CacheSnapshot snap = current.cache;
                if (snap.cacheFlags == null) {
                    throw new IllegalStateException("compile-cache mode with a loaded configuration required");
                }
                for (String key : flagKeys) {
                    CompiledFlagEntry entry = snap.cacheFlags.get(key);
                    if (entry != null) {
                        tidyCache(inst);
                        int contextLen = fillContext(inst, snap, key, context);
                        evaluateCachedOn(inst, snap, key, entry, contextLen > 0 ? inst.contextBufferPtr : 0,
                                contextLen);
                    }
                }
            }
        } finally {
            for (WasmInstance inst : instances) {
                release(inst);
            }
        }
    }

    /**
     * Returns the number of live WASM instances, checked out ones included: between
     * {@code poolMin} and {@code poolMax}, except while a replacement instance is being spawned
     * and after a replacement failed to spawn (the next evaluation then spawns one).
     *
     * @return the current pool size
     */
    public int getPoolSize() {
        return pool.size();
    }

    /** The most instances the pool grows to (tests). */
    int getPoolMax() {
        return pool.max();
    }

    /** Retires every instance and spawns {@code poolMin} new ones from the current generation (tests). */
    void respawnAll() throws EvaluatorException {
        for (WasmInstance inst : drainPool()) {
            pool.retire(inst);
        }
        pool.fill();
    }

    /** Takes {@code n} instances out of the pool, as evaluations in flight hold them (tests). */
    List<?> checkOut(int n) throws EvaluatorException {
        List<WasmInstance> instances = new ArrayList<>(n);
        for (int i = 0; i < n; i++) {
            instances.add(takeInstance());
        }
        return instances;
    }

    /** Returns one instance taken with {@link #checkOut(int)}, as an evaluation does (tests). */
    void checkIn(Object instance) {
        release((WasmInstance) instance);
    }

    /** Number of free instances in the pool (tests). */
    int freeInstances() {
        return pool.freeCount();
    }

    /** Pages of linear memory of the current generation (tests). */
    int generationPages() {
        return current.pages;
    }

    /** The current generation's recycle reference in pages (tests). */
    int recyclePages() {
        return current.recyclePages;
    }

    /** Stateful mode: updates that loaded only the changed flags (#330) (tests). */
    long incrementalLoads() {
        return incrementalLoads.get();
    }

    /**
     * Stateful mode: incremental attempts that failed with an error, each then loading the whole
     * configuration (tests). Refusals (most flags or a top-level member changed) are not errors.
     */
    long incrementalErrors() {
        return incrementalErrors.get();
    }

    /** The last incremental attempt's error, or null (tests). */
    String lastIncrementalError() {
        return lastIncrementalError;
    }

    /**
     * Run in an incremental update after the module loaded the changed flags and before the
     * response is merged; an exception it throws is a failed incremental attempt (tests).
     */
    volatile Runnable incrementalFault;

    /** The next update loads the whole configuration: the current generation forgets its tokens (tests). */
    void wholeOnly() {
        updateLock.lock();
        try {
            current.tokens = NO_TOKENS;
        } finally {
            updateLock.unlock();
        }
    }

    /** The last whole load's image size, which bounds an incremental load's (pages; tests). */
    int wholePages() {
        return current.wholePages;
    }

    /** Sets the last whole load's image size the next update is bounded by (tests). */
    void wholePages(int pages) {
        updateLock.lock();
        try {
            current.wholePages = pages;
        } finally {
            updateLock.unlock();
        }
    }

    /** The current generation's id (tests). */
    long generationId() {
        return current.id;
    }

    /** The current snapshot, for identity checks (tests). */
    Object currentSnapshot() {
        return current.cache;
    }

    /** The forget log's latest epoch: how many hashes it has logged, plus one per reset (tests). */
    long forgetEpoch() {
        return forgets.epoch();
    }

    /** The number of targeting flags the current snapshot holds in compile-cache mode (tests). */
    int cachedFlagCount() {
        Map<String, CompiledFlagEntry> flags = current.cache.cacheFlags;
        return flags != null ? flags.size() : 0;
    }

    /** The keys of the targeting flags the current snapshot holds in compile-cache mode (tests). */
    Set<String> cachedFlagKeys() {
        Map<String, CompiledFlagEntry> flags = current.cache.cacheFlags;
        return flags != null ? flags.keySet() : Collections.emptySet();
    }

    /** The largest linear memory, in pages, of the pool's instances (tests). Blocks evaluations while it runs. */
    int maxInstancePages() throws EvaluatorException {
        List<WasmInstance> instances = drainPool();
        try {
            int max = 0;
            for (WasmInstance inst : instances) {
                max = Math.max(max, inst.memory.pages());
            }
            return max;
        } finally {
            pool.putAll(instances);
        }
    }

    /**
     * Grows the memory of one free instance to {@code pages} and returns it to the pool, where it
     * is recycled if it is now oversized (tests). Blocks evaluations while it runs.
     */
    void growOneInstance(int pages) throws EvaluatorException {
        List<WasmInstance> instances = drainPool();
        Memory memory = instances.get(0).memory;
        if (pages > memory.pages()) {
            memory.grow(pages - memory.pages());
        }
        pool.putAll(instances);
    }

    /** Retires the free instances; instances in use are retired when they are returned. */
    @Override
    public void close() {
        closed = true;
        pool.close();
        // Drop the pending validation and wait for the one in flight: no handler call after close
        // returns, and no worker outlives the evaluator.
        Thread worker;
        synchronized (validationLock) {
            pendingValidation = null;
            worker = validationWorker;
        }
        if (worker != null && worker != Thread.currentThread()) {
            boolean interrupted = false;
            while (worker.isAlive()) {
                try {
                    worker.join();
                } catch (InterruptedException e) {
                    interrupted = true;
                }
            }
            if (interrupted) {
                Thread.currentThread().interrupt();
            }
        }
        updateLock.lock();
        try {
            loaderBase = null; // a closed evaluator that is still referenced holds no loader memory
        } finally {
            updateLock.unlock();
        }
        synchronized (validatorImageLock) {
            validatorImage = null; // nor validator memory; validatorImage() builds none after close
        }
    }

    // ─────────────────────────────────────────────────────────
    // Evaluator interface implementation
    // ─────────────────────────────────────────────────────────

    private UpdateStateResult updateStateAndHandleErrors(String flagConfigurationJson) throws FlagStoreException {
        UpdateStateResult result = updateState(flagConfigurationJson);
        if (!result.isSuccess()) {
            throw new FlagStoreException(result.getError());
        }
        return result;
    }

    @Override
    public void setFlags(String flagConfigurationJson) throws FlagStoreException {
        updateStateAndHandleErrors(flagConfigurationJson);
    }

    @Override
    public List<String> setFlagsAndGetChangedKeys(String flagConfigurationJson) throws FlagStoreException {
        return updateStateAndHandleErrors(flagConfigurationJson).getChangedFlags();
    }

    /**
     * Returns the flag-set metadata of the current configuration, without {@code $}-prefixed keys:
     * an unmodifiable map, empty before the first successful update and replaced only by a
     * successful one.
     */
    @Override
    public Map<String, Object> getFlagSetMetadata() {
        return current.cache.flagSetMetadata;
    }

    @Override
    public ProviderEvaluation<Boolean> resolveBooleanValue(String flagKey, Boolean defaultValue, EvaluationContext ctx) {
        return resolveTyped(Boolean.class, flagKey, defaultValue, ctx);
    }

    @Override
    public ProviderEvaluation<String> resolveStringValue(String flagKey, String defaultValue, EvaluationContext ctx) {
        return resolveTyped(String.class, flagKey, defaultValue, ctx);
    }

    @Override
    public ProviderEvaluation<Integer> resolveIntegerValue(String flagKey, Integer defaultValue, EvaluationContext ctx) {
        return resolveTyped(Integer.class, flagKey, defaultValue, ctx);
    }

    @Override
    public ProviderEvaluation<Double> resolveDoubleValue(String flagKey, Double defaultValue, EvaluationContext ctx) {
        return resolveTyped(Double.class, flagKey, defaultValue, ctx);
    }

    @Override
    public ProviderEvaluation<Value> resolveObjectValue(String flagKey, Value defaultValue, EvaluationContext ctx) {
        return resolveTyped(Value.class, flagKey, defaultValue, ctx);
    }

    /**
     * Evaluates a flag and maps the result onto a typed {@link ProviderEvaluation},
     * validating and converting the resolved value to the requested type.
     *
     * <p>The WASM result carries an untyped value (deserialized as a plain Object), so
     * type compatibility is checked here: a value that cannot be coerced to {@code type}
     * yields a {@code TYPE_MISMATCH} error with the caller default, mirroring the flagd
     * provider specification.
     */
    @SuppressWarnings("unchecked")
    private <T> ProviderEvaluation<T> resolveTyped(
            Class<T> type, String flagKey, T defaultValue, EvaluationContext ctx) {
        checkKey(flagKey);
        ensureOpen();
        final Object raw;
        try {
            raw = evaluateRaw(flagKey, ctx, type);
        } catch (EvaluatorException | RuntimeException | StackOverflowError e) {
            EvaluationResult<Object> error = failure(e);
            return evaluation(defaultValue, null, "ERROR", mapErrorCode(error.getErrorCode()),
                    error.getErrorMessage(), ImmutableMetadata.EMPTY);
        }
        // A binary result the variant table answers as is (#386).
        if (raw instanceof ProviderEvaluation) {
            return (ProviderEvaluation<T>) raw;
        }
        return typedEvaluation((EvaluationResult<Object>) raw, type, defaultValue);
    }

    /**
     * The typed {@link ProviderEvaluation} of a decoded result (the general path of
     * {@link #resolveTyped}): the caller default with the mapped error code for an error, a
     * TYPE_MISMATCH for a value that does not convert, else the converted value.
     */
    static <T> ProviderEvaluation<T> typedEvaluation(EvaluationResult<Object> result, Class<T> type,
                                                     T defaultValue) {
        // Already the reported reason: the core's FALLBACK is mapped to DEFAULT where results are
        // decoded, a resolve rule's reason is passed through as is.
        String reason = result.getReason();

        // Engine-reported error: return the caller default with the mapped error code.
        if (result.getErrorCode() != null) {
            return evaluation(defaultValue, null, reason != null ? reason : "ERROR",
                    mapErrorCode(result.getErrorCode()), result.getErrorMessage(), orEmpty(result.getFlagMetadata()));
        }

        // Validate/convert the resolved value to the requested type.
        final T value;
        try {
            value = coerceValue(result.getValue(), type);
        } catch (TypeMismatch e) {
            // Null stays null here, as the builder kept an explicit null.
            return evaluation(defaultValue, null, "ERROR", ErrorCode.TYPE_MISMATCH, e.getMessage(),
                    metadataOf(result));
        }

        return evaluation(value != null ? value : defaultValue, result.getVariant(), reason, null, null,
                orEmpty(result.getFlagMetadata()));
    }

    /** A {@link ProviderEvaluation} through its all-arguments constructor: no builder per call. */
    static <T> ProviderEvaluation<T> evaluation(T value, String variant, String reason, ErrorCode errorCode,
                                                String errorMessage, ImmutableMetadata flagMetadata) {
        return new ProviderEvaluation<>(value, variant, reason, errorCode, errorMessage, flagMetadata);
    }

    /** The metadata, or {@link ImmutableMetadata#EMPTY} (the builder's default) for none. */
    static ImmutableMetadata orEmpty(ImmutableMetadata flagMetadata) {
        return flagMetadata != null ? flagMetadata : ImmutableMetadata.EMPTY;
    }

    /**
     * Converts an untyped resolved value to the requested type, throwing {@link TypeMismatch}
     * when the value is incompatible. Numbers are converted between Integer and Double (as the
     * flagd spec allows); the conversion to Double is not checked, so an integer beyond 2^53 loses
     * precision. Object values are wrapped as an SDK {@link Value}. Any other class accepts a
     * value that is an instance of it.
     */
    @SuppressWarnings("unchecked")
    private static <T> T coerceValue(Object raw, Class<T> type) {
        if (raw == null) {
            return null;
        }
        if (type == Value.class) {
            if (raw instanceof Map) {
                return (T) Value.objectToValue(raw); // builds new structures: no copy needed
            }
            throw new TypeMismatch("expected an object but got " + raw.getClass().getSimpleName());
        }
        if (type == Boolean.class) {
            if (raw instanceof Boolean) {
                return (T) raw;
            }
            throw new TypeMismatch("expected Boolean but got " + raw.getClass().getSimpleName());
        }
        if (type == String.class) {
            if (raw instanceof String) {
                return (T) raw;
            }
            throw new TypeMismatch("expected String but got " + raw.getClass().getSimpleName());
        }
        if (type == Integer.class) {
            if (raw instanceof Integer) {
                return (T) raw;
            }
            // Accept other numeric types only when they have no fractional part and fit
            // in an int; a genuinely fractional value (e.g. 2.5) is a type mismatch.
            if (raw instanceof Long) {
                long l = (Long) raw;
                if (l >= Integer.MIN_VALUE && l <= Integer.MAX_VALUE) {
                    return (T) Integer.valueOf((int) l);
                }
                throw new TypeMismatch("expected Integer but got Long");
            }
            if (raw instanceof Double) {
                double d = (Double) raw;
                // NaN and infinities fail the comparisons
                if (d == Math.rint(d) && d >= Integer.MIN_VALUE && d <= Integer.MAX_VALUE) {
                    return (T) Integer.valueOf((int) d);
                }
                throw new TypeMismatch("expected Integer but got Double");
            }
            if (raw instanceof Number) {
                try {
                    // lossless or it fails: no truncation, no saturation
                    return (T) Integer.valueOf(new java.math.BigDecimal(raw.toString()).intValueExact());
                } catch (ArithmeticException | NumberFormatException ignored) {
                    // falls through to the mismatch
                }
            }
            throw new TypeMismatch("expected Integer but got " + raw.getClass().getSimpleName());
        }
        if (type == Double.class) {
            if (raw instanceof Double) {
                return (T) raw;
            }
            if (raw instanceof Number) {
                return (T) Double.valueOf(((Number) raw).doubleValue());
            }
            throw new TypeMismatch("expected Double but got " + raw.getClass().getSimpleName());
        }
        if (type.isInstance(raw)) {
            // maps and lists may be shared with the pre-evaluated cache: copy those only
            return (T) BinaryResult.copyJson(raw);
        }
        throw new TypeMismatch("expected " + type.getSimpleName() + " but got " + raw.getClass().getSimpleName());
    }

    /**
     * Converts the value of a raw result to the requested type for {@code evaluateFlag}. An error
     * result, a result without a value and a value that already has the type are returned as they
     * are; the result is always a new object with the value copied where it is a map or a list,
     * because pre-evaluated results are shared between callers. A value that does not fit gives reason {@code ERROR} with error code
     * {@code TYPE_MISMATCH}, no value, and the flag metadata.
     */
    @SuppressWarnings("unchecked")
    private static <T> EvaluationResult<T> coerceResult(Class<T> type, EvaluationResult<Object> raw) {
        EvaluationResult<T> result = new EvaluationResult<>();
        result.setFlagMetadata(raw.getFlagMetadata());
        result.setVariant(raw.getVariant());
        result.setReason(raw.getReason());
        result.setErrorCode(raw.getErrorCode());
        result.setErrorMessage(raw.getErrorMessage());
        Object rawValue = raw.getValue();
        if (rawValue == null || raw.getErrorCode() != null) {
            result.setValue((T) BinaryResult.copyJson(rawValue));
            return result;
        }
        try {
            result.setValue(coerceValue(rawValue, type));
        } catch (TypeMismatch e) {
            result.setVariant(null);
            result.setReason("ERROR");
            result.setErrorCode("TYPE_MISMATCH");
            result.setErrorMessage(e.getMessage());
        }
        return result;
    }

    /**
     * The reason this wrapper reports for a reason of the core: the core's {@code FALLBACK} (no
     * variant, the caller's default applies) as {@code DEFAULT}, as Java's flagd-core does; every
     * other reason as is. Applied to the base reason of a binary result only, never to a
     * {@code resolve} rule's reason.
     */
    static String normalizeReason(String reason) {
        return "FALLBACK".equals(reason) ? "DEFAULT" : reason;
    }

    /** Signals that a resolved value is not compatible with the requested type. */
    private static final class TypeMismatch extends RuntimeException {
        TypeMismatch(String message) {
            super(message);
        }
    }

    private static ImmutableMetadata metadataOf(EvaluationResult<?> result) {
        return result.getFlagMetadata();
    }

    private static ErrorCode mapErrorCode(String code) {
        if (code == null) {
            return ErrorCode.GENERAL;
        }
        switch (code) {
            case "FLAG_NOT_FOUND":       return ErrorCode.FLAG_NOT_FOUND;
            case "PARSE_ERROR":          return ErrorCode.PARSE_ERROR;
            case "TYPE_MISMATCH":        return ErrorCode.TYPE_MISMATCH;
            case "TARGETING_KEY_MISSING": return ErrorCode.TARGETING_KEY_MISSING;
            case "INVALID_CONTEXT":      return ErrorCode.INVALID_CONTEXT;
            default:                     return ErrorCode.GENERAL;
        }
    }

    /**
     * Validation mode determines how validation errors are handled.
     */
    public enum ValidationMode {
        /**
         * Validate flag configurations during the load and reject invalid ones (strict mode, the
         * default)
         */
        STRICT(0),
        /**
         * Load flag configurations without schema validation and validate them in the background
         * (permissive mode): the update succeeds at once, schema errors go to the
         * {@link Builder#validationWarningHandler(Consumer) warning handler}
         */
        PERMISSIVE(1),
        /**
         * Do not validate flag configurations against the schema, for configurations validated
         * upstream (off mode)
         */
        OFF(2);

        private final int value;

        ValidationMode(int value) {
            this.value = value;
        }

        int getValue() {
            return value;
        }
    }
}

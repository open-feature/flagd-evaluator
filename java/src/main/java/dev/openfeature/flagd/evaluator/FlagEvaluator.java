package dev.openfeature.flagd.evaluator;

import run.endive.runtime.ExportFunction;
import run.endive.runtime.Instance;
import run.endive.runtime.Memory;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.node.ObjectNode;
import com.fasterxml.jackson.databind.module.SimpleModule;
import dev.openfeature.flagd.evaluator.jackson.EvaluationContextSerializer;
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

import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Set;
import java.util.concurrent.CompletableFuture;
import java.util.concurrent.atomic.AtomicLong;
import java.util.concurrent.locks.ReentrantLock;

/**
 * Thread-safe flag evaluator using a pool of flagd-evaluator WASM instances.
 *
 * <p>This class provides a type-safe API for evaluating feature flags using the
 * bundled WASM module. It maintains a pool of WASM instances sized to the number
 * of available processors, enabling parallel evaluation from multiple threads.
 *
 * <p>Pre-evaluated (static/disabled) flags are served lock-free from a volatile
 * cache snapshot. Targeting flags acquire a WASM instance from the pool, evaluate,
 * and return it. This allows near-linear throughput scaling with thread count.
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
    private static final EvaluationContextSerializer CONTEXT_SERIALIZER = new EvaluationContextSerializer();
    private static final EvaluationContext EMPTY_CONTEXT = new ImmutableContext();
    private static final byte[] EMPTY_BYTES = new byte[0];

    // Pre-allocated buffer sizes for WASM memory
    private static final int MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
    /**
     * Prototype (#135): send contexts without {@code $flagd} to the {@code _ts} exports, the
     * timestamp as an argument ({@code -Dflagd.evaluator.flagdOutOfBand=true}).
     */
    static final boolean FLAGD_OUT_OF_BAND = Boolean.getBoolean("flagd.evaluator.flagdOutOfBand");
    private static final int MAX_CONFIG_SIZE = 100 * 1024 * 1024;   // 100MB

    static {
        // Register custom serializers/deserializers with the ObjectMapper
        SimpleModule module = new SimpleModule();
        module.addDeserializer(ImmutableMetadata.class, new ImmutableMetadataDeserializer());
        module.addSerializer(EvaluationContext.class, CONTEXT_SERIALIZER);
        module.addDeserializer(EvaluationResult.class, new EvaluationResultDeserializer<>());
        OBJECT_MAPPER.registerModule(module);
    }

    /**
     * Encapsulates a single WASM instance with its exports and pre-allocated buffers.
     * Each instance has its own linear memory and can evaluate independently.
     */
    private static class WasmInstance {
        final Instance instance;
        final ExportFunction updateStateFunction;
        final ExportFunction allocFunction;
        final ExportFunction deallocFunction;
        final Memory memory;
        final long contextBufferPtr;
        long generation; // stamped during updateState

        // Binary-result exports (see BinaryResult)
        final ExportFunction evaluateByIndexBinFunction;
        // Prototype (#135): $flagd out of band, null when off
        final ExportFunction evaluateByIndexBinTsFunction;
        final ExportFunction evalCachedBinTsFunction;
        final ExportFunction evalCompileBinTsFunction;
        final ExportFunction variantTableFunction;
        final ExportFunction binaryMessageFunction;

        // Compile-cache exports (null when compile-cache mode is off)
        final ExportFunction prepareFlagsFunction;
        final ExportFunction evalCachedBinFunction;
        final ExportFunction evalCompileBinFunction;
        final ExportFunction clearCacheFunction;
        final ExportFunction cacheLenFunction;
        // Compile-cache bookkeeping, touched only by the thread that has this instance checked
        // out: the snapshot generation this instance's cache belongs to, and how many flags it
        // has compiled since the last clear.
        long cacheGeneration;
        int cacheCount;

        // Host-side buffers, used only by the thread that has this instance checked out: the
        // context document before its copy into WASM memory, and the error message of a result.
        final ContextWriter context = new ContextWriter(4096);
        byte[] result = new byte[256];

        WasmInstance(Instance instance, boolean compileCache) {
            this.instance = instance;
            this.updateStateFunction = instance.export("update_state");
            this.allocFunction = instance.export("alloc");
            this.deallocFunction = instance.export("dealloc");
            this.memory = instance.memory();

            this.evaluateByIndexBinFunction = instance.export("evaluate_by_index_bin");
            this.evaluateByIndexBinTsFunction = FLAGD_OUT_OF_BAND ? instance.export("evaluate_by_index_bin_ts") : null;
            this.evalCachedBinTsFunction = FLAGD_OUT_OF_BAND && compileCache ? instance.export("eval_cached_bin_ts") : null;
            this.evalCompileBinTsFunction = FLAGD_OUT_OF_BAND && compileCache ? instance.export("eval_compile_bin_ts") : null;
            this.variantTableFunction = instance.export("variant_table");
            this.binaryMessageFunction = instance.export("binary_result_message");

            this.prepareFlagsFunction = compileCache ? instance.export("prepare_flags") : null;
            this.evalCachedBinFunction = compileCache ? instance.export("eval_cached_bin") : null;
            this.evalCompileBinFunction = compileCache ? instance.export("eval_compile_bin") : null;
            this.clearCacheFunction = compileCache ? instance.export("clear_cache") : null;
            this.cacheLenFunction = compileCache ? instance.export("cache_len") : null;

            this.contextBufferPtr = allocFunction.apply(MAX_CONTEXT_SIZE)[0];
        }

        void close() {
            deallocFunction.apply(contextBufferPtr, MAX_CONTEXT_SIZE);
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
        final Map<String, Object> flagSetMetadata;
        /**
         * Per flag of the configuration (stateful mode: every indexed flag; compile-cache mode:
         * every flag with known required keys): everything the hot path needs, in one lookup.
         */
        final Map<String, FlagPlan> plans;
        /** Variant table entries by flag key; null before the first update. */
        final Map<String, BinaryResult.Flag> binaryFlags;
        /** Flag-set metadata without internal {@code $} keys, returned with FLAG_NOT_FOUND. */
        final ImmutableMetadata notFoundMetadata;

        // Compile-cache mode only (null otherwise): the host-held "cold storage".
        /** Targeting flags by key: content hash plus the payload an instance compiles on a miss. */
        final Map<String, CompiledFlagEntry> cacheFlags;
        /** Definition hash of every flag (including pre-evaluated ones), for changedFlags. */
        final Map<String, String> hashes;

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
            this.binaryFlags = binaryFlags;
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
                        required != null ? new ContextWriter.Plan(key, required) : null,
                        binaryFlags != null ? binaryFlags.get(key) : null));
            }
            return plans;
        }

        static final CacheSnapshot EMPTY = new CacheSnapshot(
            0, Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap());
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

    // Pool of WASM instances
    // LIFO: a thread keeps getting the instance it used last (see InstancePool)
    private final InstancePool<WasmInstance> pool;
    private final int poolSize;

    // Host-side caches — atomically swapped on updateState
    private volatile CacheSnapshot cache = CacheSnapshot.EMPTY;

    // Generation counter — incremented on each updateState
    private final AtomicLong generation = new AtomicLong(0);

    // Serializes updateState calls
    private final ReentrantLock updateLock = new ReentrantLock();

    // Compile-cache mode (see Builder#compileCache)
    private final boolean compileCache;
    private final int compileCacheLimit;

    /**
     * Creates a new flag evaluator with strict validation mode and default pool size.
     */
    public FlagEvaluator() {
        this(ValidationMode.STRICT);
    }

    /**
     * Creates a new flag evaluator with the specified validation mode and default pool size.
     *
     * @param validationMode the validation mode to use
     */
    public FlagEvaluator(ValidationMode validationMode) {
        this(validationMode, Runtime.getRuntime().availableProcessors());
    }

    /**
     * Creates a new flag evaluator with the specified validation mode and pool size.
     *
     * @param validationMode the validation mode to use
     * @param poolSize       the number of WASM instances in the pool
     */
    public FlagEvaluator(ValidationMode validationMode, int poolSize) {
        this(validationMode, poolSize, false, 0, false);
    }

    private FlagEvaluator(ValidationMode validationMode, int poolSize, boolean compileCache, int compileCacheLimit,
                          boolean bytecode) {
        if (poolSize < 1) {
            throw new IllegalArgumentException("Pool size must be >= 1, got " + poolSize);
        }
        if (compileCacheLimit < 0) {
            throw new IllegalArgumentException("Compile cache limit must be >= 0, got " + compileCacheLimit);
        }
        this.poolSize = poolSize;
        this.pool = new InstancePool<>(poolSize);
        this.compileCache = compileCache;
        this.compileCacheLimit = compileCacheLimit;

        for (int i = 0; i < poolSize; i++) {
            WasmInstance inst = createWasmInstance(validationMode, compileCache, bytecode);
            pool.add(inst);
        }
    }

    /**
     * Returns a builder for a {@link FlagEvaluator} with non-default options, such as the
     * opt-in compile cache.
     *
     * <pre>{@code
     * FlagEvaluator evaluator = FlagEvaluator.builder()
     *     .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
     *     .compileCache(true)
     *     .build();
     * }</pre>
     *
     * @return a new builder with the defaults of {@link #FlagEvaluator()}
     */
    public static Builder builder() {
        return new Builder();
    }

    /**
     * Builder for {@link FlagEvaluator}. Defaults: strict validation, pool size = available
     * processors, compile cache off.
     */
    public static final class Builder {
        private ValidationMode validationMode = ValidationMode.STRICT;
        private int poolSize = Runtime.getRuntime().availableProcessors();
        private boolean compileCache;
        private int compileCacheLimit;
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
         * Sets the number of WASM instances in the pool (default: available processors).
         *
         * @param poolSize the pool size, at least 1
         * @return this builder
         */
        public Builder poolSize(int poolSize) {
            this.poolSize = poolSize;
            return this;
        }

        /**
         * Enables the compile cache (default off).
         *
         * <p>With the cache, {@link FlagEvaluator#updateState(String)} validates and parses the
         * configuration once, on a single WASM instance, and the host keeps every targeting
         * flag's definition ("cold storage"). WASM instances hold no flag state: each compiles a
         * flag the first time it evaluates it and serves later calls from its own cache. Static,
         * disabled and constant-folded flags and unknown flags are answered on the host. This
         * makes updates cheaper and keeps memory proportional to the flags actually evaluated,
         * at the cost of one compilation per flag and instance on first use.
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

        /** Run on the generated JVM bytecode, never on Redline native code. For tests. */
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
            return new FlagEvaluator(validationMode, poolSize, compileCache, compileCacheLimit, bytecode);
        }
    }

    /**
     * Creates a single WASM instance configured with the given validation mode.
     */
    private static WasmInstance createWasmInstance(
            ValidationMode validationMode, boolean compileCache, boolean bytecode) {
        Instance instance = bytecode ? WasmRuntime.createBytecodeInstance() : WasmRuntime.createInstance();
        WasmInstance inst = new WasmInstance(instance, compileCache);
        ExportFunction setValidationMode = instance.export("set_validation_mode");
        setValidationMode.apply(validationMode.getValue());
        return inst;
    }

    /**
     * Updates the flag state across all WASM instances in the pool.
     *
     * <p>The config string is passed directly to the WASM module, which handles
     * format detection and any necessary conversion internally. Both JSON and YAML
     * flag configurations are accepted.
     *
     * <p>All instances are drained from the pool, updated (in parallel for instances
     * beyond the first), then returned with a new generation stamp.
     *
     * @param config the flag configuration as either a JSON or YAML string
     * @return the update result containing changed flag keys
     * @throws EvaluatorException if the update fails or the config cannot be parsed
     */
    public UpdateStateResult updateState(String config) throws EvaluatorException {
        updateLock.lock();
        try {
            byte[] configBytes = config.getBytes(StandardCharsets.UTF_8);
            if (configBytes.length > MAX_CONFIG_SIZE) {
                throw new EvaluatorException("Config exceeds maximum size of " + MAX_CONFIG_SIZE + " bytes");
            }
            if (compileCache) {
                return updateStateCached(configBytes);
            }

            // Drain all instances from pool
            List<WasmInstance> instances = new ArrayList<>(poolSize);
            for (int i = 0; i < poolSize; i++) {
                try {
                    instances.add(pool.take());
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    // Return any already-drained instances
                    for (WasmInstance inst : instances) {
                        pool.add(inst);
                    }
                    throw new EvaluatorException("Interrupted while draining pool", e);
                }
            }

            try {
                // Update first instance and capture result
                UpdateStateResult result = updateInstance(instances.get(0), configBytes);

                // Update remaining instances in parallel
                if (instances.size() > 1) {
                    CompletableFuture<?>[] futures = new CompletableFuture[instances.size() - 1];
                    for (int i = 1; i < instances.size(); i++) {
                        final WasmInstance inst = instances.get(i);
                        futures[i - 1] = CompletableFuture.runAsync(() -> {
                            try {
                                updateInstance(inst, configBytes);
                            } catch (EvaluatorException e) {
                                throw new RuntimeException(e);
                            }
                        });
                    }
                    CompletableFuture.allOf(futures).join();
                }

                // Variant table for binary results: the same on every instance (same configuration)
                Map<String, BinaryResult.Flag> binaryFlags = readVariantTable(instances.get(0));

                // Increment generation, stamp on cache and all instances
                long gen = generation.incrementAndGet();
                CacheSnapshot newCache = buildCacheSnapshot(gen, result, binaryFlags);
                for (WasmInstance inst : instances) {
                    inst.generation = gen;
                }

                // Atomic cache swap
                this.cache = newCache;

                return result;
            } finally {
                // Return all instances to pool
                for (WasmInstance inst : instances) {
                    pool.add(inst);
                }
            }
        } finally {
            updateLock.unlock();
        }
    }

    /**
     * Updates a single WASM instance with the given config bytes.
     */
    private static UpdateStateResult updateInstance(WasmInstance inst, byte[] configBytes) throws EvaluatorException {
        long configPtr = inst.allocFunction.apply(configBytes.length)[0];
        try {
            inst.memory.write((int) configPtr, configBytes);
            long packedResult = inst.updateStateFunction.apply(configPtr, configBytes.length)[0];
            int resultPtr = (int) (packedResult >>> 32);
            int resultLen = (int) (packedResult & 0xFFFFFFFFL);
            String resultJson = inst.memory.readString(resultPtr, resultLen);
            inst.deallocFunction.apply(resultPtr, resultLen);
            UpdateStateResult result = OBJECT_MAPPER.readValue(resultJson, UpdateStateResult.class);
            if (!result.isSuccess()) {
                throw new EvaluatorException(
                        result.getError() != null ? result.getError() : "update_state returned success=false");
            }
            return result;
        } catch (EvaluatorException e) {
            throw e;
        } catch (Exception e) {
            throw new EvaluatorException("Failed to update state", e);
        } finally {
            inst.deallocFunction.apply(configPtr, configBytes.length);
        }
    }

    /**
     * Builds an immutable CacheSnapshot from an UpdateStateResult.
     */
    private static CacheSnapshot buildCacheSnapshot(
            long generation, UpdateStateResult result, Map<String, BinaryResult.Flag> binaryFlags) {
        Map<String, EvaluationResult<Object>> preEval = result.getPreEvaluated();
        if (preEval == null) preEval = Collections.emptyMap();

        Map<String, Set<String>> keySets;
        Map<String, List<String>> reqKeys = result.getRequiredContextKeys();
        if (reqKeys != null) {
            keySets = new HashMap<>(reqKeys.size());
            for (Map.Entry<String, List<String>> entry : reqKeys.entrySet()) {
                keySets.put(entry.getKey(), new HashSet<>(entry.getValue()));
            }
        } else {
            keySets = Collections.emptyMap();
        }

        Map<String, Integer> indices = result.getFlagIndices();
        if (indices == null) indices = Collections.emptyMap();

        Map<String, Object> flagSetMeta = result.getFlagSetMetadata();
        if (flagSetMeta == null) flagSetMeta = Collections.emptyMap();

        return new CacheSnapshot(generation, preEval, keySets, indices, flagSetMeta, null, null,
                notFoundMetadata(flagSetMeta), binaryFlags);
    }

    /** The metadata of a FLAG_NOT_FOUND result: the flag-set metadata without {@code $} keys. */
    private static ImmutableMetadata notFoundMetadata(Map<String, Object> flagSetMetadata) {
        Map<String, Object> visible = new HashMap<>();
        for (Map.Entry<String, Object> e : flagSetMetadata.entrySet()) {
            if (!e.getKey().startsWith("$")) {
                visible.put(e.getKey(), e.getValue());
            }
        }
        return visible.isEmpty() ? null : OBJECT_MAPPER.convertValue(visible, ImmutableMetadata.class);
    }

    /**
     * Reads the {@code variant_table} export of an instance that has just been updated: one entry
     * per flag index.
     */
    private static Map<String, BinaryResult.Flag> readVariantTable(WasmInstance inst) throws EvaluatorException {
        try {
            long packed = inst.variantTableFunction.apply()[0];
            int ptr = (int) (packed >>> 32);
            int len = (int) (packed & 0xFFFFFFFFL);
            byte[] bytes = inst.memory.readBytes(ptr, len);
            inst.deallocFunction.apply(ptr, len);
            JsonNode table = OBJECT_MAPPER.readTree(bytes);
            Map<String, BinaryResult.Flag> flags = new HashMap<>(table.size() * 2);
            for (JsonNode entry : table) {
                flags.put(entry.get("key").asText(), BinaryResult.Flag.fromTableEntry(OBJECT_MAPPER, entry));
            }
            return flags;
        } catch (Exception e) {
            throw new EvaluatorException("Failed to read the variant table", e);
        }
    }

    /**
     * Evaluates a flag with the given context JSON string.
     *
     * @param <T>         the type of the flag value
     * @param type        the class of the expected flag value type
     * @param flagKey     the key of the flag to evaluate
     * @param contextJson the evaluation context as JSON (use null or "" for empty context)
     * @return the evaluation result containing value, variant, reason, and metadata
     * @throws EvaluatorException if the evaluation fails
     */
    @SuppressWarnings("unchecked")
    public <T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, String contextJson) throws EvaluatorException {
        // Load cache snapshot (lock-free volatile read)
        CacheSnapshot snap = this.cache;

        // Fast path: return cached result for static/disabled flags
        EvaluationResult<Object> cached = snap.preEvaluated.get(flagKey);
        if (cached != null) {
            return (EvaluationResult<T>) (EvaluationResult<?>) cached;
        }

        // The WASM module enriches a context without $flagd itself; a caller's $flagd is dropped,
        // as the module would replace it.
        byte[] contextBytes = rawContext(contextJson);

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.cacheFlags != null) {
            CompiledFlagEntry entry = snap.cacheFlags.get(flagKey);
            if (entry == null) {
                return flagNotFound(snap, flagKey);
            }
            return evaluateCached(type, snap, flagKey, entry, null, contextBytes);
        }
        if (contextBytes.length > MAX_CONTEXT_SIZE) {
            throw new EvaluatorException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }

        // Unknown flags have no index: answered on the host
        if (snap.plans.get(flagKey) == null) {
            return flagNotFound(snap, flagKey);
        }

        // Acquire instance from pool
        WasmInstance inst = takeInstance();
        try {
            // Generation guard: if updateState completed between cache read and pool acquire,
            // reload cache to match the instance's generation
            if (snap.generation != inst.generation) {
                snap = this.cache;
                cached = snap.preEvaluated.get(flagKey);
                if (cached != null) {
                    return (EvaluationResult<T>) (EvaluationResult<?>) cached;
                }
            }
            FlagPlan plan = snap.plans.get(flagKey);
            if (plan == null) {
                return flagNotFound(snap, flagKey);
            }
            int contextLen = copyContextIn(inst, inst.context.copyOf(contextBytes));
            return evaluateByIndex(plan, contextLen, inst);
        } finally {
            pool.add(inst);
        }
    }

    /**
     * The UTF-8 bytes of a raw JSON context, without a top-level {@code $flagd} (the module
     * replaces a caller's {@code $flagd}, and treats a context with one as already enriched).
     */
    private static byte[] rawContext(String contextJson) throws EvaluatorException {
        if (contextJson == null || contextJson.isEmpty()) {
            return EMPTY_BYTES;
        }
        if (!FLAGD_OUT_OF_BAND && contextJson.contains("$flagd")) {
            try {
                JsonNode node = OBJECT_MAPPER.readTree(contextJson);
                if (node instanceof ObjectNode && node.has("$flagd")) {
                    ((ObjectNode) node).remove("$flagd");
                    return OBJECT_MAPPER.writeValueAsBytes(node);
                }
            } catch (java.io.IOException e) {
                // Malformed JSON: the module reports it as PARSE_ERROR.
            }
        }
        return contextJson.getBytes(StandardCharsets.UTF_8);
    }

    /**
     * Evaluates a flag with the {@code evaluate_by_index_bin} WASM export; the context is already
     * in the instance's WASM context buffer ({@code contextLen} bytes).
     */
    private <T> EvaluationResult<T> evaluateByIndex(FlagPlan plan, int contextLen, WasmInstance inst)
            throws EvaluatorException {
        try {
            long contextPtr = contextLen > 0 ? inst.contextBufferPtr : 0;
            int code = FLAGD_OUT_OF_BAND
                    ? (int) inst.evaluateByIndexBinTsFunction.apply(
                            plan.index, contextPtr, contextLen, System.currentTimeMillis() / 1000)[0]
                    : (int) inst.evaluateByIndexBinFunction.apply(plan.index, contextPtr, contextLen)[0];
            return binaryResult(inst, code, plan.binary);
        } catch (RuntimeException e) {
            throw new EvaluatorException("Failed to evaluate flag by index: " + plan.index, e);
        }
    }

    /**
     * Rebuilds the result of a binary evaluation code, reading the error message from the module
     * when the code has one. A code that does not fit the layout or the table (fetched with the
     * same state, so not expected) is a GENERAL error.
     */
    private static <T> EvaluationResult<T> binaryResult(WasmInstance inst, int code, BinaryResult.Flag flag) {
        EvaluationResult<T> result = flag != null ? BinaryResult.decode(code, flag) : null;
        if (result == null) {
            result = new EvaluationResult<>();
            result.setReason("ERROR");
            result.setErrorCode("GENERAL");
            result.setErrorMessage("Binary result 0x" + Integer.toHexString(code) + " does not fit the variant table");
            return result;
        }
        if (BinaryResult.hasMessage(code)) {
            result.setErrorMessage(readBinaryMessage(inst));
        }
        return result;
    }

    /** The message of the last binary result: a module-owned buffer, not freed. */
    private static String readBinaryMessage(WasmInstance inst) {
        long packed = inst.binaryMessageFunction.apply()[0];
        int ptr = (int) (packed >>> 32);
        int len = (int) (packed & 0xFFFFFFFFL);
        return new String(readInto(inst, ptr, len), 0, len, StandardCharsets.UTF_8);
    }

    /**
     * Writes the flag's enriched context ({@code $flagd} and {@code targetingKey}) into the
     * instance's host buffer, filtered to the flag's required keys when they are known, else in
     * full, and copies it into the instance's pre-allocated WASM context buffer with one bulk
     * write.
     *
     * @return the context length in bytes
     */
    private static int writeContext(WasmInstance inst, String flagKey, FlagPlan plan, EvaluationContext ctx)
            throws EvaluatorException {
        if (FLAGD_OUT_OF_BAND) {
            return copyContextIn(inst, plan != null && plan.context != null
                    ? inst.context.writeNoFlagd(plan.context, ctx)
                    : inst.context.writeFullNoFlagd(ctx));
        }
        long now = System.currentTimeMillis() / 1000;
        int len = plan != null && plan.context != null
                ? inst.context.write(plan.context, ctx, now)
                : inst.context.writeFull(flagKey, ctx, now);
        return copyContextIn(inst, len);
    }

    /** Copies the first {@code len} bytes of the instance's context buffer into WASM memory. */
    private static int copyContextIn(WasmInstance inst, int len) throws EvaluatorException {
        if (len > MAX_CONTEXT_SIZE) {
            throw new EvaluatorException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }
        inst.memory.write((int) inst.contextBufferPtr, inst.context.buffer(), 0, len);
        return len;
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
     * @param <T>     the type of the flag value
     * @param type    the class of the expected flag value type
     * @param flagKey the key of the flag to evaluate
     * @param context the evaluation context
     * @return the evaluation result containing value, variant, reason, and metadata
     * @throws EvaluatorException if the evaluation or serialization fails
     */
    @SuppressWarnings("unchecked")
    public <T> EvaluationResult<T> evaluateFlag(Class<T> type, String flagKey, EvaluationContext context) throws EvaluatorException {
        try {
            // Load cache snapshot (lock-free volatile read)
            CacheSnapshot snap = this.cache;

            // Fast path: return cached result for static/disabled flags
            EvaluationResult<Object> cached = snap.preEvaluated.get(flagKey);
            if (cached != null) {
                return (EvaluationResult<T>) (EvaluationResult<?>) cached;
            }

            // Compile-cache mode (after the first successful update): host-held state
            if (snap.cacheFlags != null) {
                CompiledFlagEntry entry = snap.cacheFlags.get(flagKey);
                if (entry == null) {
                    return flagNotFound(snap, flagKey);
                }
                return evaluateCached(type, snap, flagKey, entry, context, null);
            }

            // Unknown flags have no index: answered on the host
            if (snap.plans.get(flagKey) == null) {
                return flagNotFound(snap, flagKey);
            }

            WasmInstance inst = takeInstance();
            try {
                // Generation guard: if the instance is on a different config generation than the
                // snapshot we read, re-read the snapshot and re-check the pre-evaluated cache.
                if (snap.generation != inst.generation) {
                    snap = this.cache;
                    cached = snap.preEvaluated.get(flagKey);
                    if (cached != null) {
                        return (EvaluationResult<T>) (EvaluationResult<?>) cached;
                    }
                }
                FlagPlan plan = snap.plans.get(flagKey);
                if (plan == null) {
                    return flagNotFound(snap, flagKey);
                }

                // The context is enriched on the host ($flagd.flagKey, $flagd.timestamp,
                // targetingKey) and filtered to the keys the targeting rule references when they
                // are known, so the module uses it as given.
                EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;
                return evaluateByIndex(plan, writeContext(inst, flagKey, plan, ctx), inst);
            } finally {
                pool.add(inst);
            }
        } catch (EvaluatorException e) {
            throw e;
        } catch (Exception e) {
            throw new EvaluatorException("Failed to serialize context", e);
        }
    }

    // ─────────────────────────────────────────────────────────
    // Compile-cache mode (Builder#compileCache)
    //
    // updateState validates and parses the configuration once (prepare_flags on a single
    // instance) and keeps, per targeting flag, a self-contained payload and its 64-bit content
    // hash in an immutable CacheSnapshot ("cold storage"), published with one volatile write.
    // WASM instances hold no flag state: each compiles a flag on first use (eval_compile_bin) and
    // serves later calls from its own cache (eval_cached_bin). Every update bumps the generation; an
    // instance clears its cache lazily the next time it is used with a newer snapshot.
    //
    // Thread safety: evaluations read the snapshot once (lock-free) and use only that snapshot;
    // cache entries are keyed by content hash, so an evaluation racing with an update yields the
    // old or the new result, never a mix. Per-instance cache bookkeeping is touched only by the
    // thread that has checked the instance out of the pool. Updates are serialized by updateLock
    // and borrow a single instance, so evaluations keep running on the others during an update.
    // ─────────────────────────────────────────────────────────

    /** Compile-cache update; called with updateLock held. A failure keeps the previous state. */
    private UpdateStateResult updateStateCached(byte[] configBytes) throws EvaluatorException {
        PrepareResult prepared;
        WasmInstance inst = takeInstance();
        try {
            long configPtr = inst.allocFunction.apply(configBytes.length)[0];
            try {
                inst.memory.write((int) configPtr, configBytes);
                long packed = inst.prepareFlagsFunction.apply(configPtr, configBytes.length)[0];
                int resultPtr = (int) (packed >>> 32);
                int resultLen = (int) (packed & 0xFFFFFFFFL);
                byte[] resultBytes = inst.memory.readBytes(resultPtr, resultLen);
                inst.deallocFunction.apply(resultPtr, resultLen);
                prepared = OBJECT_MAPPER.readValue(resultBytes, PrepareResult.class);
            } catch (Exception e) {
                throw new EvaluatorException("Failed to update state", e);
            } finally {
                inst.deallocFunction.apply(configPtr, configBytes.length);
            }
        } finally {
            pool.add(inst);
        }
        if (!prepared.isSuccess()) {
            throw new EvaluatorException(
                    prepared.getError() != null ? prepared.getError() : "prepare_flags returned success=false");
        }

        Map<String, String> hashes = prepared.getHashes() != null ? prepared.getHashes() : Collections.emptyMap();
        CacheSnapshot old = this.cache;
        Map<String, String> oldHashes = old.hashes != null ? old.hashes : Collections.emptyMap();

        // changedFlags: added, removed, or definition hash differs.
        List<String> changed = new ArrayList<>();
        for (Map.Entry<String, String> e : hashes.entrySet()) {
            if (!e.getValue().equals(oldHashes.get(e.getKey()))) {
                changed.add(e.getKey());
            }
        }
        for (String key : oldHashes.keySet()) {
            if (!hashes.containsKey(key)) {
                changed.add(key);
            }
        }
        Collections.sort(changed);

        Map<String, CompiledFlagEntry> cacheFlags = new HashMap<>();
        Map<String, BinaryResult.Flag> binaryFlags = new HashMap<>();
        if (prepared.getCacheFlags() != null) {
            for (Map.Entry<String, PrepareResult.PreparedFlag> e : prepared.getCacheFlags().entrySet()) {
                PrepareResult.PreparedFlag f = e.getValue();
                BinaryResult.Flag binary;
                try {
                    binary = BinaryResult.Flag.fromPayload(OBJECT_MAPPER, OBJECT_MAPPER.readTree(f.getPayload()));
                } catch (Exception ex) {
                    throw new EvaluatorException("Failed to read the payload of flag " + e.getKey(), ex);
                }
                binaryFlags.put(e.getKey(), binary);
                cacheFlags.put(e.getKey(), new CompiledFlagEntry(
                        f.getHash().longValue(), f.getPayload().getBytes(StandardCharsets.UTF_8), binary));
            }
        }

        UpdateStateResult result = new UpdateStateResult();
        result.setSuccess(true);
        result.setChangedFlags(changed);
        result.setPreEvaluated(prepared.getPreEvaluated());
        result.setRequiredContextKeys(prepared.getRequiredContextKeys());
        result.setFlagSetMetadata(prepared.getFlagSetMetadata());

        long gen = generation.incrementAndGet();
        CacheSnapshot base;
        try {
            base = buildCacheSnapshot(gen, result, null);
        } catch (IllegalArgumentException e) {
            throw new EvaluatorException("Failed to convert flag-set metadata", e);
        }
        this.cache = new CacheSnapshot(gen, base.preEvaluated, base.requiredContextKeys, base.flagIndices,
                base.flagSetMetadata, Collections.unmodifiableMap(cacheFlags),
                Collections.unmodifiableMap(new HashMap<>(hashes)), base.notFoundMetadata, binaryFlags);
        return result;
    }

    /**
     * FLAG_NOT_FOUND answered by the host, without WASM, with the flag-set metadata; before the
     * first configuration, the module's error for an evaluation without state.
     */
    private static <T> EvaluationResult<T> flagNotFound(CacheSnapshot snap, String flagKey) {
        EvaluationResult<T> r = new EvaluationResult<>();
        if (snap.generation == 0) {
            r.setReason("ERROR");
            r.setErrorCode("FLAG_NOT_FOUND");
            r.setErrorMessage("Flag state not initialized. Call update_state first.");
            return r;
        }
        r.setReason("FLAG_NOT_FOUND");
        r.setErrorCode("FLAG_NOT_FOUND");
        r.setErrorMessage("Flag '" + flagKey + "' not found in configuration");
        r.setFlagMetadata(snap.notFoundMetadata);
        return r;
    }

    /**
     * Writes the context into the instance's WASM context buffer, enriched on the host: filtered
     * to the flag's required keys when they are known, else in full.
     *
     * @return the context length in bytes
     */
    private int fillContext(WasmInstance inst, CacheSnapshot snap, String flagKey, EvaluationContext context)
            throws EvaluatorException {
        EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;
        return writeContext(inst, flagKey, snap.plans.get(flagKey), ctx);
    }

    /**
     * Compile-cache evaluation on a pooled instance. The context is either an
     * {@link EvaluationContext} or, when that is null, raw JSON bytes.
     */
    private <T> EvaluationResult<T> evaluateCached(
            Class<T> type, CacheSnapshot snap, String flagKey, CompiledFlagEntry entry,
            EvaluationContext context, byte[] rawContext) throws EvaluatorException {
        if (rawContext != null && rawContext.length > MAX_CONTEXT_SIZE) {
            throw new EvaluatorException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
        }
        WasmInstance inst = takeInstance();
        try {
            int contextLen = rawContext != null
                    ? copyContextIn(inst, inst.context.copyOf(rawContext))
                    : fillContext(inst, snap, flagKey, context);
            return evaluateCachedOn(type, inst, snap.generation, entry, contextLen);
        } catch (EvaluatorException e) {
            throw e;
        } catch (Exception e) {
            throw new EvaluatorException("Failed to evaluate flag: " + flagKey, e);
        } finally {
            pool.add(inst);
        }
    }

    /**
     * Evaluates a flag through this instance's compile cache ({@code eval_cached_bin}); on a miss
     * compiles the payload, caches it and evaluates ({@code eval_compile_bin}). The context, already
     * in the instance's WASM context buffer ({@code contextLen} bytes), is reused on a miss. The
     * cache is cleared first when it belongs to an older snapshot generation, or when the limit
     * (&gt; 0) is reached.
     */
    private <T> EvaluationResult<T> evaluateCachedOn(
            Class<T> type, WasmInstance inst, long generation, CompiledFlagEntry entry, int contextLen) {
        // Content-addressed entries stay correct across generations; clearing only drops flags the
        // current configuration may no longer use. Only move forward, so a caller still holding an
        // older snapshot does not wipe a cache that is already current.
        if (generation > inst.cacheGeneration || (compileCacheLimit > 0 && inst.cacheCount >= compileCacheLimit)) {
            inst.clearCacheFunction.apply();
            inst.cacheGeneration = Math.max(inst.cacheGeneration, generation);
            inst.cacheCount = 0;
        }

        long contextPtr = contextLen > 0 ? inst.contextBufferPtr : 0;
        long now = System.currentTimeMillis() / 1000;
        int code = FLAGD_OUT_OF_BAND
                ? (int) inst.evalCachedBinTsFunction.apply(entry.hash, contextPtr, contextLen, now)[0]
                : (int) inst.evalCachedBinFunction.apply(entry.hash, contextPtr, contextLen)[0];
        if (code == BinaryResult.CACHE_MISS) {
            long flagPtr = inst.allocFunction.apply(entry.payload.length)[0];
            try {
                inst.memory.write((int) flagPtr, entry.payload);
                code = FLAGD_OUT_OF_BAND
                        ? (int) inst.evalCompileBinTsFunction.apply(
                                entry.hash, flagPtr, entry.payload.length, contextPtr, contextLen, now)[0]
                        : (int) inst.evalCompileBinFunction.apply(
                                entry.hash, flagPtr, entry.payload.length, contextPtr, contextLen)[0];
                inst.cacheCount++;
            } finally {
                inst.deallocFunction.apply(flagPtr, entry.payload.length);
            }
        }
        return binaryResult(inst, code, entry.binary);
    }

    private WasmInstance takeInstance() throws EvaluatorException {
        try {
            return pool.take();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new EvaluatorException("Interrupted while acquiring WASM instance", e);
        }
    }

    /** Takes every instance out of the pool (blocks until all are free). */
    private List<WasmInstance> drainPool() throws EvaluatorException {
        List<WasmInstance> instances = new ArrayList<>(poolSize);
        try {
            for (int i = 0; i < poolSize; i++) {
                instances.add(takeInstance());
            }
        } catch (EvaluatorException e) {
            pool.addAll(instances);
            throw e;
        }
        return instances;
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
            pool.addAll(instances);
        }
    }

    /**
     * Evaluates each flag once on every pool instance: the worst-case compile-cache fill
     * (diagnostics and benchmarks). Blocks evaluations while it runs.
     */
    void evaluateOnEveryInstance(Iterable<String> flagKeys, EvaluationContext context) throws EvaluatorException {
        CacheSnapshot snap = this.cache;
        if (snap.cacheFlags == null) {
            throw new IllegalStateException("compile-cache mode with a loaded configuration required");
        }
        List<WasmInstance> instances = drainPool();
        try {
            for (WasmInstance inst : instances) {
                for (String key : flagKeys) {
                    CompiledFlagEntry entry = snap.cacheFlags.get(key);
                    if (entry != null) {
                        evaluateCachedOn(Object.class, inst, snap.generation, entry,
                                fillContext(inst, snap, key, context));
                    }
                }
            }
        } finally {
            pool.addAll(instances);
        }
    }

    /**
     * Returns the number of WASM instances in the pool.
     *
     * @return the pool size
     */
    public int getPoolSize() {
        return poolSize;
    }

    @Override
    public void close() {
        // Drain pool non-blocking and deallocate each instance's buffers
        WasmInstance inst;
        while ((inst = pool.poll()) != null) {
            inst.close();
        }
    }

    // ─────────────────────────────────────────────────────────
    // Evaluator interface implementation
    // ─────────────────────────────────────────────────────────

    private UpdateStateResult updateStateAndHandleErrors(String flagConfigurationJson) throws FlagStoreException {
        try {
            UpdateStateResult result = updateState(flagConfigurationJson);
            if (!result.isSuccess()) {
                throw new FlagStoreException(result.getError() != null ? result.getError() : "Failed to set flags");
            }
            return result;
        } catch (EvaluatorException e) {
            throw new FlagStoreException(e.getMessage(), e);
        }
    }

    @Override
    public void setFlags(String flagConfigurationJson) throws FlagStoreException {
        updateStateAndHandleErrors(flagConfigurationJson);
    }

    @Override
    public List<String> setFlagsAndGetChangedKeys(String flagConfigurationJson) throws FlagStoreException {
        UpdateStateResult result = updateStateAndHandleErrors(flagConfigurationJson);
        return result.getChangedFlags() != null ? result.getChangedFlags() : Collections.emptyList();
    }

    @Override
    public Map<String, Object> getFlagSetMetadata() {
        return cache.flagSetMetadata;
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
    private <T> ProviderEvaluation<T> resolveTyped(
            Class<T> type, String flagKey, T defaultValue, EvaluationContext ctx) {
        final EvaluationResult<T> result;
        try {
            result = evaluateFlag(type, flagKey, ctx);
        } catch (EvaluatorException e) {
            return errorEvaluation(defaultValue, e);
        }

        String reason = normalizeReason(result.getReason());

        // Engine-reported error: return the caller default with the mapped error code.
        if (result.getErrorCode() != null) {
            ProviderEvaluation.ProviderEvaluationBuilder<T, ?, ?> builder = ProviderEvaluation.<T>builder()
                    .value(defaultValue)
                    .reason(reason != null ? reason : "ERROR")
                    .errorCode(mapErrorCode(result.getErrorCode()))
                    .errorMessage(result.getErrorMessage());
            if (result.getFlagMetadata() != null) {
                builder.flagMetadata(result.getFlagMetadata());
            }
            return builder.build();
        }

        // Validate/convert the resolved value to the requested type.
        final T value;
        try {
            value = coerceValue(result.getValue(), type);
        } catch (TypeMismatch e) {
            return ProviderEvaluation.<T>builder()
                    .value(defaultValue)
                    .reason("ERROR")
                    .errorCode(ErrorCode.TYPE_MISMATCH)
                    .errorMessage(e.getMessage())
                    .build();
        }

        ProviderEvaluation.ProviderEvaluationBuilder<T, ?, ?> builder = ProviderEvaluation.<T>builder()
                .value(value != null ? value : defaultValue)
                .variant(result.getVariant())
                .reason(reason);
        if (result.getFlagMetadata() != null) {
            builder.flagMetadata(result.getFlagMetadata());
        }
        return builder.build();
    }

    /**
     * Converts an untyped resolved value to the requested type, throwing {@link TypeMismatch}
     * when the value is incompatible. Numbers are converted between Integer and Double (as the
     * flagd spec allows); object values are wrapped as an SDK {@link Value}.
     */
    @SuppressWarnings("unchecked")
    private static <T> T coerceValue(Object raw, Class<T> type) {
        if (raw == null) {
            return null;
        }
        if (type == Value.class) {
            return (T) Value.objectToValue(raw);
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
            if (raw instanceof Number) {
                double d = ((Number) raw).doubleValue();
                if (d == (int) d) {
                    return (T) Integer.valueOf((int) d);
                }
            }
            throw new TypeMismatch("expected Integer but got " + raw.getClass().getSimpleName());
        }
        if (type == Double.class) {
            if (raw instanceof Number) {
                return (T) Double.valueOf(((Number) raw).doubleValue());
            }
            throw new TypeMismatch("expected Double but got " + raw.getClass().getSimpleName());
        }
        return (T) raw;
    }

    /** Maps the engine's non-standard {@code FALLBACK} reason to the OpenFeature {@code DEFAULT}. */
    private static String normalizeReason(String reason) {
        return "FALLBACK".equals(reason) ? "DEFAULT" : reason;
    }

    /** Signals that a resolved value is not compatible with the requested type. */
    private static final class TypeMismatch extends RuntimeException {
        TypeMismatch(String message) {
            super(message);
        }
    }

    private <T> ProviderEvaluation<T> errorEvaluation(T defaultValue, EvaluatorException e) {
        return ProviderEvaluation.<T>builder()
                .value(defaultValue)
                .reason("ERROR")
                .errorCode(ErrorCode.GENERAL)
                .errorMessage(e.getMessage())
                .build();
    }

    private ErrorCode mapErrorCode(String code) {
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
         * Reject invalid flag configurations (strict mode)
         */
        STRICT(0),
        /**
         * Accept invalid flag configurations with warnings (permissive mode)
         */
        PERMISSIVE(1);

        private final int value;

        ValidationMode(int value) {
            this.value = value;
        }

        int getValue() {
            return value;
        }
    }
}

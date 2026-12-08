package dev.openfeature.flagd.evaluator;

import run.endive.runtime.ExportFunction;
import run.endive.runtime.Instance;
import run.endive.runtime.Memory;
import com.fasterxml.jackson.core.JsonFactory;
import com.fasterxml.jackson.core.JsonGenerator;
import com.fasterxml.jackson.databind.JavaType;
import com.fasterxml.jackson.databind.JsonNode;
import com.fasterxml.jackson.databind.ObjectMapper;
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

import java.io.ByteArrayOutputStream;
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
    private static final JsonFactory JSON_FACTORY = new JsonFactory();
    private static final Map<Class, JavaType> JAVA_TYPE_MAP = new HashMap<>();
    private static final EvaluationContextSerializer CONTEXT_SERIALIZER = new EvaluationContextSerializer();
    private static final EvaluationContext EMPTY_CONTEXT = new ImmutableContext();
    private static final byte[] EMPTY_BYTES = new byte[0];

    // ThreadLocal buffers for reducing allocations
    private static final ThreadLocal<ByteArrayOutputStream> JSON_BUFFER =
        ThreadLocal.withInitial(() -> new ByteArrayOutputStream(8192));

    // Pre-allocated buffer sizes for WASM memory
    private static final int MAX_FLAG_KEY_SIZE = 256;
    private static final int MAX_CONTEXT_SIZE = 1024 * 1024;        // 1MB
    private static final int MAX_CONFIG_SIZE = 100 * 1024 * 1024;   // 100MB

    static {
        // Register custom serializers/deserializers with the ObjectMapper
        SimpleModule module = new SimpleModule();
        module.addDeserializer(ImmutableMetadata.class, new ImmutableMetadataDeserializer());
        module.addSerializer(EvaluationContext.class, CONTEXT_SERIALIZER);
        module.addDeserializer(EvaluationResult.class, new EvaluationResultDeserializer<>());
        OBJECT_MAPPER.registerModule(module);
        JAVA_TYPE_MAP.put(Integer.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, Integer.class));
        JAVA_TYPE_MAP.put(Double.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, Double.class));
        JAVA_TYPE_MAP.put(String.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, String.class));
        JAVA_TYPE_MAP.put(Boolean.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, Boolean.class));
        JAVA_TYPE_MAP.put(Value.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, Value.class));
        JAVA_TYPE_MAP.put(Object.class, OBJECT_MAPPER.getTypeFactory()
                .constructParametricType(EvaluationResult.class, Object.class));
    }

    /**
     * Encapsulates a single WASM instance with its exports and pre-allocated buffers.
     * Each instance has its own linear memory and can evaluate independently.
     */
    private static class WasmInstance {
        final Instance instance;
        final ExportFunction updateStateFunction;
        final ExportFunction evaluateReusableFunction;
        final ExportFunction evaluateByIndexFunction; // may be null
        final ExportFunction allocFunction;
        final ExportFunction deallocFunction;
        final Memory memory;
        final long flagKeyBufferPtr;
        final long contextBufferPtr;
        long generation; // stamped during updateState

        // Compile-cache exports (null when the module lacks them or compile-cache mode is off)
        final ExportFunction prepareFlagsFunction;
        final ExportFunction evalCachedFunction;
        final ExportFunction evalCompileFunction;
        final ExportFunction clearCacheFunction;
        final ExportFunction cacheLenFunction;

        // Binary-result exports (null when the module lacks them or binary results are off)
        final ExportFunction evaluateByIndexBinFunction;
        final ExportFunction variantTableFunction;
        final ExportFunction binaryMessageFunction;
        final ExportFunction evalCachedBinFunction;
        final ExportFunction evalCompileBinFunction;
        // Compile-cache bookkeeping, touched only by the thread that has this instance checked
        // out: the snapshot generation this instance's cache belongs to, and how many flags it
        // has compiled since the last clear.
        long cacheGeneration;
        int cacheCount;

        // Host-side buffers, used only by the thread that has this instance checked out: the
        // context document before its copy into WASM memory, and the result after its copy out.
        final ContextWriter context = new ContextWriter(4096);
        byte[] result = new byte[256];

        WasmInstance(Instance instance, boolean compileCache, boolean binaryResult) {
            this.instance = instance;
            this.updateStateFunction = instance.export("update_state");
            this.evaluateReusableFunction = instance.export("evaluate_reusable");
            this.allocFunction = instance.export("alloc");
            this.deallocFunction = instance.export("dealloc");
            this.memory = instance.memory();

            ExportFunction evalByIndex = null;
            try {
                evalByIndex = instance.export("evaluate_by_index");
            } catch (Exception e) {
                // Older WASM module without evaluate_by_index
            }
            this.evaluateByIndexFunction = evalByIndex;

            this.prepareFlagsFunction = compileCache ? instance.export("prepare_flags") : null;
            this.evalCachedFunction = compileCache ? instance.export("eval_cached") : null;
            this.evalCompileFunction = compileCache ? instance.export("eval_compile") : null;
            this.clearCacheFunction = compileCache ? instance.export("clear_cache") : null;
            this.cacheLenFunction = compileCache ? instance.export("cache_len") : null;

            ExportFunction byIndexBin = null;
            ExportFunction variantTable = null;
            ExportFunction message = null;
            ExportFunction cachedBin = null;
            ExportFunction compileBin = null;
            if (binaryResult) {
                try {
                    byIndexBin = instance.export("evaluate_by_index_bin");
                    variantTable = instance.export("variant_table");
                    message = instance.export("binary_result_message");
                    if (compileCache) {
                        cachedBin = instance.export("eval_cached_bin");
                        compileBin = instance.export("eval_compile_bin");
                    }
                } catch (Exception e) {
                    // Older WASM module without the binary-result exports: JSON results only
                    byIndexBin = null;
                    variantTable = null;
                    message = null;
                    cachedBin = null;
                    compileBin = null;
                }
            }
            this.evaluateByIndexBinFunction = byIndexBin;
            this.variantTableFunction = variantTable;
            this.binaryMessageFunction = message;
            this.evalCachedBinFunction = cachedBin;
            this.evalCompileBinFunction = compileBin;

            this.flagKeyBufferPtr = allocFunction.apply(MAX_FLAG_KEY_SIZE)[0];
            this.contextBufferPtr = allocFunction.apply(MAX_CONTEXT_SIZE)[0];
        }

        void close() {
            deallocFunction.apply(flagKeyBufferPtr, MAX_FLAG_KEY_SIZE);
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
        /** Per targeting flag with known required keys: everything the hot path needs, in one lookup. */
        final Map<String, FlagPlan> plans;
        /** Variant table entries by flag key; null when binary results are not in use. */
        final Map<String, BinaryResult.Flag> binaryFlags;

        // Compile-cache mode only (null otherwise): the host-held "cold storage".
        /** Targeting flags by key: content hash plus the payload an instance compiles on a miss. */
        final Map<String, CompiledFlagEntry> cacheFlags;
        /** Definition hash of every flag (including pre-evaluated ones), for changedFlags. */
        final Map<String, String> hashes;
        /** Flag-set metadata without internal {@code $} keys, returned with FLAG_NOT_FOUND. */
        final ImmutableMetadata notFoundMetadata;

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
            if (requiredContextKeys.isEmpty()) {
                return Collections.emptyMap();
            }
            Map<String, FlagPlan> plans = new HashMap<>(requiredContextKeys.size() * 2);
            for (Map.Entry<String, Set<String>> e : requiredContextKeys.entrySet()) {
                Integer index = flagIndices.get(e.getKey());
                plans.put(e.getKey(), new FlagPlan(index != null ? index : -1,
                        new ContextWriter.Plan(e.getKey(), e.getValue()),
                        binaryFlags != null ? binaryFlags.get(e.getKey()) : null));
            }
            return plans;
        }

        static final CacheSnapshot EMPTY = new CacheSnapshot(
            0, Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap());
    }

    /**
     * Host-side data for one targeting flag whose required context keys are known: its
     * {@code evaluate_by_index} index (-1 if none), the precomputed parts of its context
     * document, the strings its results repeat, and its variant table entry for binary results
     * (null when binary results are not in use).
     */
    private static final class FlagPlan {
        final int index;
        final ContextWriter.Plan context;
        final MinimalResultDecoder.StringCache strings = new MinimalResultDecoder.StringCache();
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
     * variant and merged metadata) that {@code eval_compile} compiles on a miss, plus the variant
     * table entry built from that payload for binary results (null when not in use).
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

    // Binary evaluation results (see BinaryResult); on unless turned off for tests
    private final boolean binaryResult;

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
        this(validationMode, poolSize, false, 0, true, false);
    }

    private FlagEvaluator(ValidationMode validationMode, int poolSize, boolean compileCache, int compileCacheLimit,
                          boolean binaryResult, boolean bytecode) {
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
        this.binaryResult = binaryResult;

        for (int i = 0; i < poolSize; i++) {
            WasmInstance inst = createWasmInstance(validationMode, compileCache, binaryResult, bytecode);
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
        private boolean binaryResult = true;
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

        /**
         * Creates the evaluator.
         *
         * @return a new {@link FlagEvaluator}
         */
        /**
         * Whether to use binary evaluation results when the WASM module has the exports (default
         * true). Off: JSON results only. For tests that compare both paths.
         */
        Builder binaryResult(boolean binaryResult) {
            this.binaryResult = binaryResult;
            return this;
        }

        /** Run on the generated JVM bytecode, never on Redline native code. For tests. */
        Builder bytecode(boolean bytecode) {
            this.bytecode = bytecode;
            return this;
        }

        public FlagEvaluator build() {
            return new FlagEvaluator(validationMode, poolSize, compileCache, compileCacheLimit, binaryResult, bytecode);
        }
    }

    /**
     * Creates a single WASM instance configured with the given validation mode.
     */
    private static WasmInstance createWasmInstance(
            ValidationMode validationMode, boolean compileCache, boolean binaryResult, boolean bytecode) {
        Instance instance = bytecode ? WasmRuntime.createBytecodeInstance() : WasmRuntime.createInstance();
        WasmInstance inst = new WasmInstance(instance, compileCache, binaryResult);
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

        return new CacheSnapshot(generation, preEval, keySets, indices, flagSetMeta, null, null, null, binaryFlags);
    }

    /**
     * Reads the {@code variant_table} export of an instance that has just been updated: one entry
     * per flag index. Returns null when binary results are not in use.
     */
    private static Map<String, BinaryResult.Flag> readVariantTable(WasmInstance inst) throws EvaluatorException {
        if (inst.variantTableFunction == null || inst.evaluateByIndexBinFunction == null) {
            return null;
        }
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

        // Compile-cache mode (after the first successful update): host-held state
        if (snap.cacheFlags != null) {
            CompiledFlagEntry entry = snap.cacheFlags.get(flagKey);
            if (entry == null) {
                return flagNotFound(snap, flagKey);
            }
            // The WASM module enriches a context without $flagd itself.
            byte[] contextBytes = contextJson == null || contextJson.isEmpty()
                    ? EMPTY_BYTES : contextJson.getBytes(StandardCharsets.UTF_8);
            return evaluateCached(type, snap, flagKey, entry, null, contextBytes);
        }

        // Acquire instance from pool
        WasmInstance inst;
        try {
            inst = pool.take();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new EvaluatorException("Interrupted while acquiring WASM instance", e);
        }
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

            return evaluateFlagInternal(type, flagKey, contextJson, inst);
        } finally {
            pool.add(inst);
        }
    }

    /**
     * Serializes the full evaluation context to JSON without {@code $flagd}/{@code targetingKey}
     * enrichment. Used only by the deprecated key-string fallback path, where the WASM module
     * performs enrichment itself.
     */
    private String serializeFullContext(EvaluationContext context) throws java.io.IOException {
        ByteArrayOutputStream buffer = JSON_BUFFER.get();
        buffer.reset();
        try (JsonGenerator generator = JSON_FACTORY.createGenerator(buffer)) {
            OBJECT_MAPPER.writeValue(generator, context);
        }
        return buffer.toString(StandardCharsets.UTF_8.name());
    }

    /**
     * Internal evaluation using the flag key string and the {@code evaluate_reusable} WASM export.
     *
     * @deprecated The index path ({@link #evaluateByIndex}) is the primary route. This key-string
     *     path relies on WASM-side context enrichment and is retained only as a fallback for WASM
     *     modules that do not export {@code evaluate_by_index}.
     */
    @Deprecated
    private <T> EvaluationResult<T> evaluateFlagInternal(Class<T> type, String flagKey, String contextJson, WasmInstance inst) throws EvaluatorException {
        byte[] flagBytes = flagKey.getBytes(StandardCharsets.UTF_8);
        if (flagBytes.length > MAX_FLAG_KEY_SIZE) {
            throw new EvaluatorException("Flag key exceeds maximum size of " + MAX_FLAG_KEY_SIZE + " bytes");
        }

        inst.memory.write((int) inst.flagKeyBufferPtr, flagBytes);

        long contextPtr = 0;
        int contextLen = 0;
        if (contextJson != null && !contextJson.isEmpty()) {
            byte[] contextBytes = contextJson.getBytes(StandardCharsets.UTF_8);
            if (contextBytes.length > MAX_CONTEXT_SIZE) {
                throw new EvaluatorException("Context exceeds maximum size of " + MAX_CONTEXT_SIZE + " bytes");
            }
            inst.memory.write((int) inst.contextBufferPtr, contextBytes);
            contextPtr = inst.contextBufferPtr;
            contextLen = contextBytes.length;
        }

        try {
            long packedResult = inst.evaluateReusableFunction.apply(inst.flagKeyBufferPtr, flagBytes.length, contextPtr, contextLen)[0];
            int resultPtr = (int) (packedResult >>> 32);
            int resultLen = (int) (packedResult & 0xFFFFFFFFL);

            String resultJson = inst.memory.readString(resultPtr, resultLen);
            inst.deallocFunction.apply(resultPtr, resultLen);

            return OBJECT_MAPPER.readValue(resultJson, JAVA_TYPE_MAP.get(type));
        } catch (Exception e) {
            throw new EvaluatorException("Failed to evaluate flag: " + flagKey, e);
        }
    }

    /**
     * Evaluates a flag using the numeric index path (evaluate_by_index WASM export).
     *
     * <p>The context is filtered and enriched on the host ({@code $flagd.*} and
     * {@code targetingKey}) by {@link ContextWriter}, straight into the instance's reusable
     * buffer, and copied into WASM memory with one bulk write. The small primitive result
     * is decoded directly via {@link MinimalResultDecoder}, falling back to Jackson for object/
     * numeric/{@code Value} results, error/metadata fields, or any shape the fast decoder declines.
     */
    private <T> EvaluationResult<T> evaluateByIndex(
            Class<T> type, FlagPlan plan, EvaluationContext ctx, WasmInstance inst)
            throws EvaluatorException {
        int contextLen = writeContext(inst, plan, ctx);
        try {
            if (plan.binary != null && inst.evaluateByIndexBinFunction != null) {
                int code = (int) inst.evaluateByIndexBinFunction.apply(plan.index, inst.contextBufferPtr, contextLen)[0];
                EvaluationResult<T> result = binaryResult(inst, code, plan.binary);
                if (result != null) {
                    return result;
                }
                // A code that does not fit the table: evaluate again on the JSON path (the
                // context is still in the buffer).
            }
            long packedResult = inst.evaluateByIndexFunction.apply(plan.index, inst.contextBufferPtr, contextLen)[0];
            return readResult(type, inst, packedResult, plan.strings);
        } catch (Exception e) {
            throw new EvaluatorException("Failed to evaluate flag by index: " + plan.index, e);
        }
    }

    /**
     * Rebuilds the result of a binary evaluation code; null when the code does not fit the layout
     * or the table. Reads the error message from the module when the code has one.
     */
    private static <T> EvaluationResult<T> binaryResult(WasmInstance inst, int code, BinaryResult.Flag flag) {
        EvaluationResult<T> result = BinaryResult.decode(code, flag);
        if (result != null && BinaryResult.hasMessage(code)) {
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
     * Writes the flag's filtered, enriched context into the instance's host buffer and copies it
     * into the instance's pre-allocated WASM context buffer with one bulk write.
     *
     * @return the context length in bytes
     */
    private static int writeContext(WasmInstance inst, FlagPlan plan, EvaluationContext ctx)
            throws EvaluatorException {
        int len = inst.context.write(plan.context, ctx, System.currentTimeMillis() / 1000);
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
     * Copies a packed result out of WASM memory, frees it, and decodes it: the common primitive
     * result via {@link MinimalResultDecoder}, anything else via Jackson.
     */
    private static <T> EvaluationResult<T> readResult(Class<T> type, WasmInstance inst, long packedResult)
            throws java.io.IOException {
        return readResult(type, inst, packedResult, null);
    }

    private static <T> EvaluationResult<T> readResult(
            Class<T> type, WasmInstance inst, long packedResult, MinimalResultDecoder.StringCache strings)
            throws java.io.IOException {
        int resultPtr = (int) (packedResult >>> 32);
        int resultLen = (int) (packedResult & 0xFFFFFFFFL);

        // Copy the result out of WASM memory into the instance's reusable buffer, then free it.
        byte[] resultBytes = readInto(inst, resultPtr, resultLen);
        inst.deallocFunction.apply(resultPtr, resultLen);

        // Fast path: decode the common primitive result without Jackson.
        EvaluationResult<T> fast = MinimalResultDecoder.decode(type, resultBytes, resultLen, strings);
        if (fast != null) {
            return fast;
        }
        // Fallback: full Jackson parse over the same bytes.
        return OBJECT_MAPPER.readValue(resultBytes, 0, resultLen, JAVA_TYPE_MAP.get(type));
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

            // Acquire instance from pool
            WasmInstance inst;
            try {
                inst = pool.take();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new EvaluatorException("Interrupted while acquiring WASM instance", e);
            }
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
                EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;

                // Primary path: index-based evaluation. The context is enriched entirely on the
                // host ($flagd.flagKey, $flagd.timestamp, targetingKey) and filtered to the keys
                // the targeting rule references, so no WASM-side enrichment or flag-key string
                // marshaling is needed.
                if (plan != null && plan.index >= 0 && inst.evaluateByIndexFunction != null) {
                    return evaluateByIndex(type, plan, ctx, inst);
                }

                // Deprecated fallback: key-string path. Used only when the WASM module lacks the
                // evaluate_by_index export or the flag has no recorded required keys. Context is
                // enriched WASM-side here, so the host serializes it unenriched.
                String contextJson = serializeFullContext(ctx);
                return evaluateFlagInternal(type, flagKey, contextJson, inst);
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
    // WASM instances hold no flag state: each compiles a flag on first use (eval_compile) and
    // serves later calls from its own cache (eval_cached). Every update bumps the generation; an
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
        Map<String, BinaryResult.Flag> binaryFlags = inst.evalCachedBinFunction != null ? new HashMap<>() : null;
        if (prepared.getCacheFlags() != null) {
            for (Map.Entry<String, PrepareResult.PreparedFlag> e : prepared.getCacheFlags().entrySet()) {
                PrepareResult.PreparedFlag f = e.getValue();
                BinaryResult.Flag binary = null;
                if (inst.evalCachedBinFunction != null) {
                    try {
                        binary = BinaryResult.Flag.fromPayload(OBJECT_MAPPER, OBJECT_MAPPER.readTree(f.getPayload()));
                    } catch (Exception ex) {
                        throw new EvaluatorException("Failed to read the payload of flag " + e.getKey(), ex);
                    }
                    binaryFlags.put(e.getKey(), binary);
                }
                cacheFlags.put(e.getKey(), new CompiledFlagEntry(
                        f.getHash().longValue(), f.getPayload().getBytes(StandardCharsets.UTF_8), binary));
            }
        }

        ImmutableMetadata notFoundMetadata = null;
        if (prepared.getFlagSetMetadata() != null) {
            Map<String, Object> visible = new HashMap<>();
            for (Map.Entry<String, Object> e : prepared.getFlagSetMetadata().entrySet()) {
                if (!e.getKey().startsWith("$")) {
                    visible.put(e.getKey(), e.getValue());
                }
            }
            if (!visible.isEmpty()) {
                try {
                    notFoundMetadata = OBJECT_MAPPER.convertValue(visible, ImmutableMetadata.class);
                } catch (IllegalArgumentException e) {
                    throw new EvaluatorException("Failed to convert flag-set metadata", e);
                }
            }
        }

        UpdateStateResult result = new UpdateStateResult();
        result.setSuccess(true);
        result.setChangedFlags(changed);
        result.setPreEvaluated(prepared.getPreEvaluated());
        result.setRequiredContextKeys(prepared.getRequiredContextKeys());
        result.setFlagSetMetadata(prepared.getFlagSetMetadata());

        long gen = generation.incrementAndGet();
        CacheSnapshot base = buildCacheSnapshot(gen, result, null);
        this.cache = new CacheSnapshot(gen, base.preEvaluated, base.requiredContextKeys, base.flagIndices,
                base.flagSetMetadata, Collections.unmodifiableMap(cacheFlags),
                Collections.unmodifiableMap(new HashMap<>(hashes)), notFoundMetadata, binaryFlags);
        return result;
    }

    /** FLAG_NOT_FOUND answered by the host, without WASM, with the flag-set metadata. */
    private static <T> EvaluationResult<T> flagNotFound(CacheSnapshot snap, String flagKey) {
        EvaluationResult<T> r = new EvaluationResult<>();
        r.setReason("FLAG_NOT_FOUND");
        r.setErrorCode("FLAG_NOT_FOUND");
        r.setErrorMessage("Flag '" + flagKey + "' not found in configuration");
        r.setFlagMetadata(snap.notFoundMetadata);
        return r;
    }

    /**
     * Writes the context into the instance's WASM context buffer: filtered to the flag's required
     * keys and enriched on the host when the keys are known, else in full (the WASM module then
     * enriches it).
     *
     * @return the context length in bytes
     */
    private int fillContext(WasmInstance inst, CacheSnapshot snap, String flagKey, EvaluationContext context)
            throws java.io.IOException, EvaluatorException {
        EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;
        FlagPlan plan = snap.plans.get(flagKey);
        if (plan != null) {
            return writeContext(inst, plan, ctx);
        }
        return copyContextIn(inst, inst.context.copyOf(serializeFullContext(ctx).getBytes(StandardCharsets.UTF_8)));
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
     * Evaluates a flag through this instance's compile cache ({@code eval_cached}); on a miss
     * compiles the payload, caches it and evaluates ({@code eval_compile}). The context, already
     * in the instance's WASM context buffer ({@code contextLen} bytes), is reused on a miss. The cache is cleared first when it belongs to an older snapshot
     * generation, or when the limit (&gt; 0) is reached.
     */
    private <T> EvaluationResult<T> evaluateCachedOn(
            Class<T> type, WasmInstance inst, long generation, CompiledFlagEntry entry, int contextLen)
            throws java.io.IOException {
        // Content-addressed entries stay correct across generations; clearing only drops flags the
        // current configuration may no longer use. Only move forward, so a caller still holding an
        // older snapshot does not wipe a cache that is already current.
        if (generation > inst.cacheGeneration || (compileCacheLimit > 0 && inst.cacheCount >= compileCacheLimit)) {
            inst.clearCacheFunction.apply();
            inst.cacheGeneration = Math.max(inst.cacheGeneration, generation);
            inst.cacheCount = 0;
        }

        long contextPtr = contextLen > 0 ? inst.contextBufferPtr : 0;

        if (entry.binary != null && inst.evalCachedBinFunction != null) {
            int code = (int) inst.evalCachedBinFunction.apply(entry.hash, contextPtr, contextLen)[0];
            if (code == BinaryResult.CACHE_MISS) {
                long flagPtr = inst.allocFunction.apply(entry.payload.length)[0];
                try {
                    inst.memory.write((int) flagPtr, entry.payload);
                    code = (int) inst.evalCompileBinFunction.apply(
                            entry.hash, flagPtr, entry.payload.length, contextPtr, contextLen)[0];
                    inst.cacheCount++;
                } finally {
                    inst.deallocFunction.apply(flagPtr, entry.payload.length);
                }
            }
            EvaluationResult<T> result = binaryResult(inst, code, entry.binary);
            if (result != null) {
                return result;
            }
            // A code that does not fit the table: evaluate again on the JSON path below.
        }

        long packed = inst.evalCachedFunction.apply(entry.hash, contextPtr, contextLen)[0];
        if (packed != 0) {
            return readResult(type, inst, packed);
        }

        long flagPtr = inst.allocFunction.apply(entry.payload.length)[0];
        try {
            inst.memory.write((int) flagPtr, entry.payload);
            packed = inst.evalCompileFunction.apply(entry.hash, flagPtr, entry.payload.length, contextPtr, contextLen)[0];
            inst.cacheCount++;
            return readResult(type, inst, packed);
        } finally {
            inst.deallocFunction.apply(flagPtr, entry.payload.length);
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
        } catch (java.io.IOException e) {
            throw new EvaluatorException("Failed to evaluate", e);
        } finally {
            pool.addAll(instances);
        }
    }

    /** Whether the current configuration is evaluated with binary results (tests). */
    boolean binaryResultInUse() {
        return cache.binaryFlags != null;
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

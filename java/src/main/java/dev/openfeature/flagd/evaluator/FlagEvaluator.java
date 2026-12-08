package dev.openfeature.flagd.evaluator;

import run.endive.runtime.ExportFunction;
import run.endive.runtime.Instance;
import run.endive.runtime.Memory;
import com.fasterxml.jackson.core.JsonFactory;
import com.fasterxml.jackson.core.JsonGenerator;
import com.fasterxml.jackson.databind.JavaType;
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
import java.util.concurrent.ArrayBlockingQueue;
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

        WasmInstance(Instance instance) {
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

        CacheSnapshot(long generation,
                      Map<String, EvaluationResult<Object>> preEvaluated,
                      Map<String, Set<String>> requiredContextKeys,
                      Map<String, Integer> flagIndices,
                      Map<String, Object> flagSetMetadata) {
            this.generation = generation;
            this.preEvaluated = preEvaluated;
            this.requiredContextKeys = requiredContextKeys;
            this.flagIndices = flagIndices;
            this.flagSetMetadata = flagSetMetadata;
        }

        static final CacheSnapshot EMPTY = new CacheSnapshot(
            0, Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap(), Collections.emptyMap());
    }

    // Pool of WASM instances
    private final ArrayBlockingQueue<WasmInstance> pool;
    private final int poolSize;

    // Host-side caches — atomically swapped on updateState
    private volatile CacheSnapshot cache = CacheSnapshot.EMPTY;

    // Generation counter — incremented on each updateState
    private final AtomicLong generation = new AtomicLong(0);

    // Serializes updateState calls
    private final ReentrantLock updateLock = new ReentrantLock();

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
        if (poolSize < 1) {
            throw new IllegalArgumentException("Pool size must be >= 1, got " + poolSize);
        }
        this.poolSize = poolSize;
        this.pool = new ArrayBlockingQueue<>(poolSize);

        for (int i = 0; i < poolSize; i++) {
            WasmInstance inst = createWasmInstance(validationMode);
            pool.add(inst);
        }
    }

    /**
     * Creates a single WASM instance configured with the given validation mode.
     */
    private static WasmInstance createWasmInstance(ValidationMode validationMode) {
        Instance instance = WasmRuntime.createInstance();
        WasmInstance inst = new WasmInstance(instance);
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

                // Increment generation, stamp on cache and all instances
                long gen = generation.incrementAndGet();
                CacheSnapshot newCache = buildCacheSnapshot(gen, result);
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
    private static CacheSnapshot buildCacheSnapshot(long generation, UpdateStateResult result) {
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

        return new CacheSnapshot(generation, preEval, keySets, indices, flagSetMeta);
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
     * <p>The context must already be host-enriched ({@code $flagd.*} and {@code targetingKey},
     * added by {@link EvaluationContextSerializer#serializeFiltered}). The small primitive result
     * is decoded directly via {@link MinimalResultDecoder}, falling back to Jackson for object/
     * numeric/{@code Value} results, error/metadata fields, or any shape the fast decoder declines.
     */
    private <T> EvaluationResult<T> evaluateByIndex(Class<T> type, int flagIndex, String contextJson, WasmInstance inst) throws EvaluatorException {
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
            long packedResult = inst.evaluateByIndexFunction.apply(flagIndex, contextPtr, contextLen)[0];
            int resultPtr = (int) (packedResult >>> 32);
            int resultLen = (int) (packedResult & 0xFFFFFFFFL);

            // Copy the result out of WASM memory, then free it.
            byte[] resultBytes = inst.memory.readBytes(resultPtr, resultLen);
            inst.deallocFunction.apply(resultPtr, resultLen);

            // Fast path: decode the common primitive result without Jackson.
            EvaluationResult<T> fast = MinimalResultDecoder.decode(type, resultBytes, resultLen);
            if (fast != null) {
                return fast;
            }
            // Fallback: full Jackson parse over the same bytes.
            String resultJson = new String(resultBytes, StandardCharsets.UTF_8);
            return OBJECT_MAPPER.readValue(resultJson, JAVA_TYPE_MAP.get(type));
        } catch (Exception e) {
            throw new EvaluatorException("Failed to evaluate flag by index: " + flagIndex, e);
        }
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

            // Acquire instance from pool
            WasmInstance inst;
            try {
                inst = pool.take();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new EvaluatorException("Interrupted while acquiring WASM instance", e);
            }
            try {
                Set<String> requiredKeys = snap.requiredContextKeys.get(flagKey);

                // Generation guard: if the instance is on a different config generation than the
                // snapshot we read, re-read the snapshot and re-check the pre-evaluated cache.
                if (snap.generation != inst.generation) {
                    snap = this.cache;
                    cached = snap.preEvaluated.get(flagKey);
                    if (cached != null) {
                        return (EvaluationResult<T>) (EvaluationResult<?>) cached;
                    }
                    requiredKeys = snap.requiredContextKeys.get(flagKey);
                }

                Integer flagIndex = snap.flagIndices.get(flagKey);
                EvaluationContext ctx = (context != null) ? context : EMPTY_CONTEXT;

                // Primary path: index-based evaluation. The context is enriched entirely on the
                // host ($flagd.flagKey, $flagd.timestamp, targetingKey via serializeFiltered) and
                // filtered to the keys the targeting rule references, so no WASM-side enrichment
                // or flag-key string marshaling is needed.
                if (flagIndex != null && requiredKeys != null && inst.evaluateByIndexFunction != null) {
                    String contextJson = EvaluationContextSerializer.serializeFiltered(ctx, requiredKeys, flagKey);
                    return evaluateByIndex(type, flagIndex, contextJson, inst);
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

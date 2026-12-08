package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// wasmInstance holds per-instance WASM state. Each instance has its own
// linear memory and can evaluate independently.
type wasmInstance struct {
	module         api.Module
	allocFn        api.Function
	deallocFn      api.Function
	updateStateFn  api.Function
	evalReusableFn api.Function
	evalByIndexFn  api.Function // nil if unavailable

	// Binary result exports; nil if unavailable (JSON path).
	evalByIndexBinFn api.Function
	variantTableFn   api.Function
	binMessageFn     api.Function
	evalCachedBinFn  api.Function
	evalCompileBinFn api.Function
	flagKeyBufPtr    uint32
	contextBufPtr    uint32
	generation       uint64 // set during UpdateState

	// Per-call scratch, reused across evaluations: the instance is held by one
	// goroutine at a time (pool checkout), so none of these need locking.
	stack      [callStackSize]uint64 // CallWithStack params/results
	ctxScratch []byte                // serialized context
	interned   interner              // variant / reason / string value strings

	// Compile-cache mode (spike); nil unless WithCompileCache.
	prepareFn     api.Function
	evalCachedFn  api.Function
	evalCompileFn api.Function
	clearCacheFn  api.Function
	cacheLenFn    api.Function
	cacheGen      uint64
	cacheLen      int
}

// cacheSnapshot holds all host-side caches. Replaced atomically on UpdateState.
type cacheSnapshot struct {
	generation      uint64
	preEvaluated    map[string]*EvaluationResult
	requiredCtxKey  map[string]*contextPlan // flag -> how to write its filtered context; present = filter
	flagIndex       map[string]uint32
	binTable        []*binaryFlag // per flag index; nil: JSON results only
	flagSetMetadata map[string]interface{}
	cacheFlags      map[string]cacheEntry  // compile-cache mode only
	hashes          map[string]string      // compile-cache mode only
	notFoundMeta    map[string]interface{} // flag-set metadata without $ keys, for FLAG_NOT_FOUND
	loaded          bool                   // built from a successful configuration: unknown flags are answered on the host
}

// contextPlan is the precomputed, per-configuration part of a flag's filtered
// context document: the JSON-escaped field names of the context keys to
// forward (targetingKey and $flagd.* excluded) and the escaped $flagd prefix.
type contextPlan struct {
	keys        []string // context keys to forward, as in the context map
	fields      [][]byte // `"<escaped key>":` for each of keys
	flagdPrefix []byte   // `,"$flagd":{"flagKey":"<escaped flag key>","timestamp":`
}

func newContextPlan(flagKey string, keys []string) *contextPlan {
	p := &contextPlan{keys: keys, fields: make([][]byte, len(keys))}
	for i, k := range keys {
		b := append(make([]byte, 0, len(k)+3), '"')
		b = appendEscapedJSONString(b, k)
		p.fields[i] = append(b, '"', ':')
	}
	b := append(make([]byte, 0, len(flagKey)+40), `,"$flagd":{"flagKey":"`...)
	b = appendEscapedJSONString(b, flagKey)
	p.flagdPrefix = append(b, `","timestamp":`...)
	return p
}

// FlagEvaluator evaluates feature flags using a pool of flagd-evaluator WASM
// instances. It is safe for concurrent use from multiple goroutines.
//
// Pre-evaluated (static/disabled) flags are served lock-free via atomic cache.
// Targeting flags evaluate in parallel up to the pool size.
type FlagEvaluator struct {
	ctx      context.Context
	rt       wazero.Runtime
	compiled wazero.CompiledModule

	// Pool of WASM instances (buffered channel)
	pool     chan *wasmInstance
	poolSize int

	// Host-side caches — atomically swapped on UpdateState
	cache atomic.Pointer[cacheSnapshot]

	// Serializes UpdateState calls
	updateMu sync.Mutex

	// Generation counter — incremented on each UpdateState
	generation atomic.Uint64

	// Config retained for creating new instances
	permissiveValidation bool
	evaluationTimeout    time.Duration

	compileCache      bool
	compileCacheLimit int
	jsonResultsOnly   bool
}

// NewFlagEvaluator creates a new flag evaluator with the given options.
// The WASM module is compiled once, then instantiated poolSize times.
// Call Close() when done to release resources.
func NewFlagEvaluator(opts ...Option) (*FlagEvaluator, error) {
	cfg := &evaluatorConfig{}
	for _, opt := range opts {
		opt(cfg)
	}

	poolSize := cfg.poolSize
	if poolSize <= 0 {
		poolSize = runtime.NumCPU()
	}

	ctx := context.Background()

	// Create runtime
	r := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig())

	// Register host functions (shared across all instances)
	if err := registerHostFunctions(ctx, r); err != nil {
		r.Close(ctx)
		return nil, fmt.Errorf("failed to register host functions: %w", err)
	}

	// Compile WASM module once
	compiled, err := r.CompileModule(ctx, wasmBytes)
	if err != nil {
		r.Close(ctx)
		return nil, fmt.Errorf("failed to compile WASM module: %w", err)
	}

	e := &FlagEvaluator{
		ctx:                  ctx,
		rt:                   r,
		compiled:             compiled,
		pool:                 make(chan *wasmInstance, poolSize),
		poolSize:             poolSize,
		permissiveValidation: cfg.permissiveValidation,
		evaluationTimeout:    cfg.evaluationTimeout,
		compileCache:         cfg.compileCache,
		compileCacheLimit:    cfg.compileCacheLimit,
		jsonResultsOnly:      cfg.jsonResultsOnly,
	}

	// Store empty cache
	e.cache.Store(&cacheSnapshot{
		preEvaluated:   make(map[string]*EvaluationResult),
		requiredCtxKey: make(map[string]*contextPlan),
		flagIndex:      make(map[string]uint32),
	})

	// Create pool of instances
	for i := 0; i < poolSize; i++ {
		inst, err := e.newInstance(i)
		if err != nil {
			e.Close()
			return nil, fmt.Errorf("failed to create WASM instance %d: %w", i, err)
		}
		e.pool <- inst
	}

	return e, nil
}

// newInstance creates a single WASM module instance with pre-allocated buffers.
func (e *FlagEvaluator) newInstance(id int) (*wasmInstance, error) {
	name := fmt.Sprintf("flagd_evaluator_%d", id)
	mod, err := e.rt.InstantiateModule(e.ctx, e.compiled,
		wazero.NewModuleConfig().WithName(name))
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate module %q: %w", name, err)
	}

	allocFn := mod.ExportedFunction("alloc")
	deallocFn := mod.ExportedFunction("dealloc")
	updateStateFn := mod.ExportedFunction("update_state")
	evalReusableFn := mod.ExportedFunction("evaluate_reusable")
	evalByIndexFn := mod.ExportedFunction("evaluate_by_index") // may be nil

	if allocFn == nil || deallocFn == nil || updateStateFn == nil || evalReusableFn == nil {
		mod.Close(e.ctx)
		return nil, fmt.Errorf("WASM module missing required exports")
	}

	// Pre-allocate buffers
	results, err := allocFn.Call(e.ctx, maxFlagKeySize)
	if err != nil {
		mod.Close(e.ctx)
		return nil, fmt.Errorf("failed to allocate flag key buffer: %w", err)
	}
	flagKeyBufPtr := uint32(results[0])

	results, err = allocFn.Call(e.ctx, maxContextSize)
	if err != nil {
		mod.Close(e.ctx)
		return nil, fmt.Errorf("failed to allocate context buffer: %w", err)
	}
	contextBufPtr := uint32(results[0])

	// Set validation mode
	setValidationFn := mod.ExportedFunction("set_validation_mode")
	if setValidationFn != nil {
		mode := uint64(0) // strict
		if e.permissiveValidation {
			mode = 1
		}
		if _, err := setValidationFn.Call(e.ctx, mode); err != nil {
			mod.Close(e.ctx)
			return nil, fmt.Errorf("failed to set validation mode: %w", err)
		}
	}

	inst := &wasmInstance{
		module:         mod,
		allocFn:        allocFn,
		deallocFn:      deallocFn,
		updateStateFn:  updateStateFn,
		evalReusableFn: evalReusableFn,
		evalByIndexFn:  evalByIndexFn,
		flagKeyBufPtr:  flagKeyBufPtr,
		contextBufPtr:  contextBufPtr,

		variantTableFn: mod.ExportedFunction("variant_table"),
		binMessageFn:   mod.ExportedFunction("binary_result_message"),
	}
	if inst.binMessageFn != nil && !e.jsonResultsOnly {
		if inst.variantTableFn != nil {
			inst.evalByIndexBinFn = mod.ExportedFunction("evaluate_by_index_bin")
		}
		inst.evalCachedBinFn = mod.ExportedFunction("eval_cached_bin")
		inst.evalCompileBinFn = mod.ExportedFunction("eval_compile_bin")
	}
	if e.compileCache {
		inst.prepareFn = mod.ExportedFunction("prepare_flags")
		inst.evalCachedFn = mod.ExportedFunction("eval_cached")
		inst.evalCompileFn = mod.ExportedFunction("eval_compile")
		inst.clearCacheFn = mod.ExportedFunction("clear_cache")
		inst.cacheLenFn = mod.ExportedFunction("cache_len")
		if inst.prepareFn == nil || inst.evalCachedFn == nil || inst.evalCompileFn == nil || inst.clearCacheFn == nil {
			mod.Close(e.ctx)
			return nil, fmt.Errorf("WASM module missing compile-cache exports")
		}
	}
	return inst, nil
}

// Close releases all resources associated with the evaluator.
func (e *FlagEvaluator) Close() error {
	// Drain and close all instances
	for i := 0; i < e.poolSize; i++ {
		select {
		case inst := <-e.pool:
			inst.deallocFn.Call(e.ctx, uint64(inst.flagKeyBufPtr), maxFlagKeySize)
			inst.deallocFn.Call(e.ctx, uint64(inst.contextBufPtr), maxContextSize)
			inst.module.Close(e.ctx)
		default:
			// Instance is in use; skip (runtime.Close will clean up)
		}
	}
	return e.rt.Close(e.ctx)
}

// GetFlagSetMetadata returns the flag-set level metadata from the most recent
// UpdateState call. Returns nil if no metadata was present or UpdateState has
// not been called yet.
func (e *FlagEvaluator) GetFlagSetMetadata() map[string]interface{} {
	snap := e.cache.Load()
	if snap == nil {
		return nil
	}
	return snap.flagSetMetadata
}

// UpdateState updates the flag configuration across all WASM instances.
// Returns information about changed flags and populates internal caches.
func (e *FlagEvaluator) UpdateState(configJSON string) (*UpdateStateResult, error) {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()

	configBytes := []byte(configJSON)
	if len(configBytes) > maxConfigSize {
		return nil, fmt.Errorf("config exceeds maximum size of %d bytes", maxConfigSize)
	}

	if e.compileCache {
		return e.updateStateCached(configBytes)
	}

	// Drain all instances from pool (blocks until all are returned)
	instances := make([]*wasmInstance, e.poolSize)
	for i := 0; i < e.poolSize; i++ {
		instances[i] = <-e.pool
	}

	// Update first instance and capture result
	result, err := updateInstance(e.ctx, instances[0], configBytes)
	if err != nil {
		// Return all instances before failing
		for _, inst := range instances {
			e.pool <- inst
		}
		return nil, err
	}
	if !result.Success {
		// Rejected configuration: the instances keep their flags, so keep the
		// host-side caches too (pre-evaluated results, indices, flag-set
		// metadata) instead of swapping in the empty ones of a failed result.
		for _, inst := range instances {
			e.pool <- inst
		}
		return result, nil
	}

	// Variant table for binary results, read once from the first instance
	// (all instances get the same state). Without it, JSON results are used.
	var binTable []*binaryFlag
	if instances[0].evalByIndexBinFn != nil {
		binTable, _ = fetchVariantTable(e.ctx, instances[0], result.FlagIndices)
	}

	// Update remaining instances in parallel
	if len(instances) > 1 {
		var wg sync.WaitGroup
		wg.Add(len(instances) - 1)
		for _, inst := range instances[1:] {
			go func(inst *wasmInstance) {
				defer wg.Done()
				updateInstance(e.ctx, inst, configBytes)
			}(inst)
		}
		wg.Wait()
	}

	// Increment generation and stamp on cache + all instances
	gen := e.generation.Add(1)

	snap := buildCacheSnapshot(result)
	snap.generation = gen
	snap.binTable = binTable

	for _, inst := range instances {
		inst.generation = gen
	}

	// Atomically swap caches, then return instances
	e.cache.Store(snap)
	for _, inst := range instances {
		e.pool <- inst
	}

	return result, nil
}

// updateInstance calls update_state on a single WASM instance.
func updateInstance(ctx context.Context, inst *wasmInstance, configBytes []byte) (*UpdateStateResult, error) {
	configPtr, configLen, err := writeToWasm(ctx, inst.module, inst.allocFn, configBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))

	results, err := inst.updateStateFn.Call(ctx, uint64(configPtr), uint64(configLen))
	if err != nil {
		return nil, fmt.Errorf("update_state call failed: %w", err)
	}

	resultPtr, resultLen := unpackPtrLen(results[0])
	resultBytes, err := readFromWasm(inst.module, resultPtr, resultLen)
	if err != nil {
		return nil, fmt.Errorf("failed to read update_state result: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(resultPtr), uint64(resultLen))

	var result UpdateStateResult
	if err := json.Unmarshal(resultBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal update_state result: %w", err)
	}
	return &result, nil
}

// buildCacheSnapshot constructs a cacheSnapshot from an UpdateStateResult.
func buildCacheSnapshot(result *UpdateStateResult) *cacheSnapshot {
	snap := &cacheSnapshot{
		preEvaluated:   make(map[string]*EvaluationResult),
		requiredCtxKey: make(map[string]*contextPlan),
		flagIndex:      make(map[string]uint32),
		loaded:         true,
	}

	if result.PreEvaluated != nil {
		snap.preEvaluated = result.PreEvaluated
	}

	if result.RequiredContextKeys != nil {
		keyCache := make(map[string]*contextPlan, len(result.RequiredContextKeys))
		for flagKey, keys := range result.RequiredContextKeys {
			// Deduplicated; targetingKey and $flagd.* are written separately.
			forward := make([]string, 0, len(keys))
			seen := make(map[string]bool, len(keys))
			for _, k := range keys {
				if k == "targetingKey" || k == "$flagd.flagKey" || k == "$flagd.timestamp" || seen[k] {
					continue
				}
				seen[k] = true
				forward = append(forward, k)
			}
			keyCache[flagKey] = newContextPlan(flagKey, forward)
		}
		snap.requiredCtxKey = keyCache
	}

	if result.FlagIndices != nil {
		snap.flagIndex = result.FlagIndices
	}

	if result.FlagSetMetadata != nil {
		snap.flagSetMetadata = result.FlagSetMetadata
	}
	// FLAG_NOT_FOUND carries the flag-set metadata without $ keys, as in the
	// core (nil when empty).
	for k, v := range result.FlagSetMetadata {
		if len(k) > 0 && k[0] == '$' {
			continue
		}
		if snap.notFoundMeta == nil {
			snap.notFoundMeta = map[string]interface{}{}
		}
		snap.notFoundMeta[k] = v
	}

	return snap
}

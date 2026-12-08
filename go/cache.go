package evaluator

// Spike: "v5 + cold storage + per-instance compile cache".
//
// With WithCompileCache, UpdateState validates and parses the configuration
// once (prepare_flags on a single instance) and keeps, per targeted flag, a
// self-contained payload (canonical rule JSON with $refs resolved, variants,
// default variant, merged metadata) and its 64-bit hash. WASM instances hold
// no flag state: each compiles a flag on first use (eval_compile) and serves
// later calls from its own cache (eval_cached). A configuration change bumps
// the generation; each instance clears its cache lazily on its next use.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
)

type cacheFlag struct {
	Hash    uint64 `json:"hash"`
	Payload string `json:"payload"`
}

type prepareResult struct {
	UpdateStateResult
	CacheFlags map[string]cacheFlag `json:"cacheFlags,omitempty"`
	Hashes     map[string]string    `json:"hashes,omitempty"`
}

type cacheEntry struct {
	hash    uint64
	payload []byte
	bin     *binaryFlag // nil: JSON results only
}

// WithCompileCache enables the per-instance compile cache mode (spike).
func WithCompileCache() Option {
	return func(c *evaluatorConfig) { c.compileCache = true }
}

// WithCompileCacheLimit bounds each instance's compile cache to n flags; the
// whole cache is dropped when it would exceed n (spike; 0 = unbounded).
func WithCompileCacheLimit(n int) Option {
	return func(c *evaluatorConfig) { c.compileCacheLimit = n }
}

func (e *FlagEvaluator) updateStateCached(configBytes []byte) (*UpdateStateResult, error) {
	// One instance does the parsing; the others are untouched.
	inst := <-e.pool
	res, err := prepareInstance(e.ctx, inst, configBytes)
	e.pool <- inst
	if err != nil {
		return nil, err
	}
	// changedFlags: added + removed + definition hash differs.
	old := e.cache.Load()
	changed := []string{}
	for k, h := range res.Hashes {
		if prev, ok := old.hashes[k]; !ok || prev != h {
			changed = append(changed, k)
		}
	}
	for k := range old.hashes {
		if _, ok := res.Hashes[k]; !ok {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	res.ChangedFlags = changed

	gen := e.generation.Add(1)
	snap := buildCacheSnapshot(&res.UpdateStateResult)
	snap.generation = gen
	snap.hashes = res.Hashes
	for k, v := range res.FlagSetMetadata {
		if len(k) > 0 && k[0] == '$' {
			continue
		}
		if snap.notFoundMeta == nil {
			snap.notFoundMeta = map[string]interface{}{}
		}
		snap.notFoundMeta[k] = v
	}
	snap.cacheFlags = make(map[string]cacheEntry, len(res.CacheFlags))
	for k, f := range res.CacheFlags {
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		if bin, err := binaryFlagFromPayload(entry.payload); err == nil {
			entry.bin = bin
		}
		snap.cacheFlags[k] = entry
	}
	e.cache.Store(snap)
	return &res.UpdateStateResult, nil
}

func prepareInstance(ctx context.Context, inst *wasmInstance, configBytes []byte) (*prepareResult, error) {
	configPtr, configLen, err := writeToWasm(ctx, inst.module, inst.allocFn, configBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	results, err := inst.prepareFn.Call(ctx, uint64(configPtr), uint64(configLen))
	if err != nil {
		return nil, fmt.Errorf("prepare_flags call failed: %w", err)
	}
	ptr, n := unpackPtrLen(results[0])
	b, err := readFromWasm(inst.module, ptr, n)
	if err != nil {
		return nil, err
	}
	defer inst.deallocFn.Call(ctx, uint64(ptr), uint64(n))
	var res prepareResult
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, fmt.Errorf("failed to unmarshal prepare_flags result: %w", err)
	}
	if !res.Success {
		return nil, fmt.Errorf("prepare_flags failed: %s", res.Error)
	}
	return &res, nil
}

// evaluateCached evaluates via the instance's compile cache, compiling on a miss.
func (e *FlagEvaluator) evaluateCached(ctx context.Context, inst *wasmInstance, snap *cacheSnapshot, entry cacheEntry, contextBytes []byte, out *EvaluationResult) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("WASM panic: %v", r)
		}
	}()
	if inst.cacheGen != snap.generation || (e.compileCacheLimit > 0 && inst.cacheLen >= e.compileCacheLimit) {
		if _, err := inst.call(ctx, inst.clearCacheFn); err != nil {
			return fmt.Errorf("clear_cache call failed: %w", err)
		}
		inst.cacheGen = snap.generation
		inst.cacheLen = 0
	}

	contextPtr, contextLen, err := inst.writeContext(contextBytes)
	if err != nil {
		return err
	}
	if entry.bin != nil && inst.evalCachedBinFn != nil && inst.evalCompileBinFn != nil {
		if ok, err := e.evaluateCachedBin(ctx, inst, entry, contextPtr, contextLen, out); ok || err != nil {
			return err
		}
	}
	packed, err := inst.call(ctx, inst.evalCachedFn, entry.hash, uint64(contextPtr), uint64(contextLen))
	if err != nil {
		return fmt.Errorf("eval_cached call failed: %w", err)
	}
	if packed != 0 {
		return readEvalResult(ctx, inst, packed, out)
	}
	return e.evaluateCompile(ctx, inst, entry, contextPtr, contextLen, out)
}

// evaluateCachedBin is evaluateCached with binary results: eval_cached_bin,
// then eval_compile_bin on a miss. ok is false when a code does not fit the
// flag's table (the caller then uses the JSON path).
func (e *FlagEvaluator) evaluateCachedBin(ctx context.Context, inst *wasmInstance, entry cacheEntry, contextPtr, contextLen uint32, out *EvaluationResult) (ok bool, err error) {
	code, err := inst.call(ctx, inst.evalCachedBinFn, entry.hash, uint64(contextPtr), uint64(contextLen))
	if err != nil {
		return false, fmt.Errorf("eval_cached_bin call failed: %w", err)
	}
	if uint32(code) == binCacheMiss {
		flagPtr, flagLen, err := writeToWasm(ctx, inst.module, inst.allocFn, entry.payload)
		if err != nil {
			return false, fmt.Errorf("failed to write flag payload: %w", err)
		}
		code, err = inst.call(ctx, inst.evalCompileBinFn, entry.hash, uint64(flagPtr), uint64(flagLen), uint64(contextPtr), uint64(contextLen))
		_, _ = inst.call(ctx, inst.deallocFn, uint64(flagPtr), uint64(flagLen))
		if err != nil {
			return false, fmt.Errorf("eval_compile_bin call failed: %w", err)
		}
		inst.cacheLen++
	}
	return decodeBinary(ctx, inst, uint32(code), entry.bin, out), nil
}

func (e *FlagEvaluator) evaluateCompile(ctx context.Context, inst *wasmInstance, entry cacheEntry, contextPtr, contextLen uint32, out *EvaluationResult) error {
	flagPtr, flagLen, err := writeToWasm(ctx, inst.module, inst.allocFn, entry.payload)
	if err != nil {
		return fmt.Errorf("failed to write flag payload: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(flagPtr), uint64(flagLen))
	packed, err := inst.call(ctx, inst.evalCompileFn, entry.hash, uint64(flagPtr), uint64(flagLen), uint64(contextPtr), uint64(contextLen))
	if err != nil {
		return fmt.Errorf("eval_compile call failed: %w", err)
	}
	inst.cacheLen++
	return readEvalResult(ctx, inst, packed, out)
}

// CompileCacheLen reports the summed per-instance cache sizes (spike diagnostics;
// call only while no evaluation is running).
func (e *FlagEvaluator) CompileCacheLen() int {
	total := 0
	insts := make([]*wasmInstance, e.poolSize)
	for i := range insts {
		insts[i] = <-e.pool
	}
	for _, inst := range insts {
		if inst.cacheLenFn != nil {
			if r, err := inst.cacheLenFn.Call(e.ctx); err == nil {
				total += int(r[0])
			}
		}
		e.pool <- inst
	}
	return total
}

// EvaluateOnEveryInstance evaluates each flag once on every pool instance
// (spike diagnostics: worst-case compile-cache fill). Blocks evaluations.
func (e *FlagEvaluator) EvaluateOnEveryInstance(flagKeys []string, ctx map[string]interface{}) error {
	insts := make([]*wasmInstance, e.poolSize)
	for i := range insts {
		insts[i] = <-e.pool
	}
	defer func() {
		for _, inst := range insts {
			e.pool <- inst
		}
	}()
	snap := e.cache.Load()
	for _, inst := range insts {
		for _, k := range flagKeys {
			entry, ok := snap.cacheFlags[k]
			if !ok {
				continue
			}
			b, err := json.Marshal(ctx)
			if err != nil {
				return err
			}
			if err := e.evaluateCached(e.ctx, inst, snap, entry, b, new(EvaluationResult)); err != nil {
				return err
			}
		}
	}
	return nil
}

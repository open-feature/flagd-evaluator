package evaluator

// Compile-cache mode ("cold storage + per-instance compile cache", the
// default; see WithCompileCache): UpdateState validates and parses the
// configuration once (prepare_flags on a single instance) and keeps, per
// targeted flag, a self-contained payload (canonical rule JSON with $refs
// resolved, variants, default variant, merged metadata) and its 64-bit hash.
// WASM instances hold no flag state: each compiles a flag on first use
// (eval_compile_bin) and serves later calls from its own cache (eval_cached_bin). A
// configuration change bumps the generation; each instance clears its cache
// lazily on its next use.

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
	updateResponse
	CacheFlags map[string]cacheFlag `json:"cacheFlags,omitempty"`
	Hashes     map[string]string    `json:"hashes,omitempty"`
}

type cacheEntry struct {
	hash    uint64
	payload []byte
	bin     *binaryFlag
}

// WithCompileCache selects the mode (default true). In compile-cache mode
// UpdateState validates and parses the configuration once, on a single
// instance, and the host keeps every targeting flag; instances hold no flag
// state and compile a flag on first use. WithCompileCache(false) selects
// stateful mode: every instance holds the parsed flag state.
func WithCompileCache(enabled bool) Option {
	return func(c *evaluatorConfig) { c.compileCache = enabled }
}

// WithCompileCacheLimit bounds each instance's compile cache to n flags; the
// whole cache is dropped when it would exceed n (default 0 = unbounded).
func WithCompileCacheLimit(n int) Option {
	return func(c *evaluatorConfig) { c.compileCacheLimit = n }
}

func (e *FlagEvaluator) updateStateCached(configBytes []byte) (*UpdateStateResult, error) {
	// One instance does the parsing: a fresh copy of the setup image, so
	// its memory afterwards is what prepare_flags needed for this
	// configuration, not what an earlier compile cache left.
	old := e.cache.Load()
	loader, err := e.spawnFrom(old.image)
	if err != nil {
		return nil, err
	}
	var res *prepareResult
	err = loaderStep(loader, func() (err error) {
		res, err = prepareInstance(e.ctx, loader, configBytes)
		return err
	})
	if err != nil {
		evaluatorSource{e}.retire(loader)
		return nil, err
	}
	if !res.Success {
		// Rejected configuration, as in stateful mode: the current
		// generation keeps serving.
		evaluatorSource{e}.retire(loader)
		return res.public(), nil
	}
	return e.commitPrepared(old, loader, res)
}

// commitPrepared turns a successful prepare_flags result into the next
// generation: it builds the host-side entries, stores the snapshot and
// adopts the loader. When a payload does not parse it retires the loader
// and returns an error; the current generation keeps serving and the
// generation counter is untouched.
func (e *FlagEvaluator) commitPrepared(old *cacheSnapshot, loader *wasmInstance, res *prepareResult) (*UpdateStateResult, error) {
	// Instances holding a compile cache of this configuration may grow as
	// large: the recycle reference is at least this size.
	preparedPages := loader.module.Memory().Size() / wasmPageSize

	// changedFlags: added + removed + definition hash differs.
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

	snap := buildCacheSnapshot(&res.updateResponse)
	snap.hashes = res.Hashes
	// prepare_flags keeps no state in the instance: every generation of
	// this mode spawns from the setup image, and instances clear their
	// compile cache lazily on the new generation.
	snap.image = old.image
	snap.recyclePages = max(old.image.pages, preparedPages)
	snap.cacheFlags = make(map[string]cacheEntry, len(res.CacheFlags))
	for k, f := range res.CacheFlags {
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		bin, err := binaryFlagFromPayload(entry.payload)
		if err != nil {
			evaluatorSource{e}.retire(loader)
			return nil, fmt.Errorf("invalid payload for flag %q: %w", k, err)
		}
		entry.bin = bin
		snap.cacheFlags[k] = entry
	}
	snap.generation = e.generation.Add(1)
	e.cache.Store(snap)
	// The loader is at the setup image: it joins the pool if there is room.
	if e.pool.adopt(loader) {
		e.pool.put(loader)
	}
	return res.public(), nil
}

func prepareInstance(ctx context.Context, inst *wasmInstance, configBytes []byte) (*prepareResult, error) {
	configPtr, configLen, err := inst.write(ctx, configBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	results, err := inst.prepareFn.Call(ctx, uint64(configPtr), uint64(configLen))
	if err != nil {
		inst.trapped = true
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
	return &res, nil
}

// evaluateCached evaluates via the instance's compile cache, compiling on a miss.
func (e *FlagEvaluator) evaluateCached(ctx context.Context, inst *wasmInstance, snap *cacheSnapshot, entry cacheEntry, contextBytes []byte, out *EvaluationResult) (err error) {
	defer func() {
		if r := recover(); r != nil {
			inst.trapped = true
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
	return e.evaluateCachedBin(ctx, inst, entry, contextPtr, contextLen, out)
}

// evaluateCachedBin evaluates with binary results: eval_cached_bin, then
// eval_compile_bin on a miss.
func (e *FlagEvaluator) evaluateCachedBin(ctx context.Context, inst *wasmInstance, entry cacheEntry, contextPtr, contextLen uint32, out *EvaluationResult) error {
	now := nowSeconds()
	code, err := inst.call(ctx, inst.evalCachedBinFn, entry.hash, uint64(contextPtr), uint64(contextLen), now)
	if err != nil {
		return fmt.Errorf("eval_cached_bin call failed: %w", err)
	}
	if uint32(code) == binCacheMiss {
		flagPtr, flagLen, err := inst.write(ctx, entry.payload)
		if err != nil {
			return fmt.Errorf("failed to write flag payload: %w", err)
		}
		code, err = inst.call(ctx, inst.evalCompileBinFn, entry.hash, uint64(flagPtr), uint64(flagLen), uint64(contextPtr), uint64(contextLen), now)
		_, _ = inst.call(ctx, inst.deallocFn, uint64(flagPtr), uint64(flagLen))
		if err != nil {
			return fmt.Errorf("eval_compile_bin call failed: %w", err)
		}
		inst.cacheLen++
	}
	decodeBinaryOrError(ctx, inst, uint32(code), entry.bin, out)
	return nil
}

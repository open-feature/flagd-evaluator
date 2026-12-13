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
	"encoding/binary"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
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
	old := e.cache.Load()
	loader, res, err := e.prepareOnLoader(old.image, configBytes)
	if err != nil {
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

// prepareOnLoader runs prepare_flags on a loader: a fresh copy of img, so its
// memory afterwards is what prepare_flags needed for this configuration, not
// what an earlier compile cache left. On an error the loader is retired;
// otherwise the caller adopts or retires it.
func (e *FlagEvaluator) prepareOnLoader(img *image, configBytes []byte) (*wasmInstance, *prepareResult, error) {
	loader, err := e.spawnFrom(img)
	if err != nil {
		return nil, nil, err
	}
	var res *prepareResult
	err = loaderStep(loader, func() (err error) {
		res, err = prepareInstance(e.ctx, loader, configBytes)
		return err
	})
	if err != nil {
		evaluatorSource{e}.retire(loader)
		return nil, nil, err
	}
	return loader, res, nil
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
	e.adoptLoader(loader)
	return res.public(), nil
}

// adoptLoader adds a prepare_flags loader to the pool if there is room and
// it is not much larger than a fresh instance; otherwise it retires it.
// prepare_flags leaves nothing in the instance (its compile cache is
// empty), so a loader grown by a large configuration would only hold that
// memory: ~30 MiB at 10,000 flags, against ~2 MiB for a fresh one (#277).
func (e *FlagEvaluator) adoptLoader(loader *wasmInstance) {
	limit := recycleFactor*wasmPageSize*uint64(loader.image.pages) + validationAllowance
	if uint64(loader.module.Memory().Size()) > limit {
		evaluatorSource{e}.retire(loader)
		_ = e.pool.fill() // a failed spawn is retried on demand
		return
	}
	if e.pool.adopt(loader) {
		e.pool.put(loader)
	}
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
	if err := e.tidyCache(ctx, inst, inst.cacheGen != snap.generation); err != nil {
		return err
	}
	inst.cacheGen = snap.generation

	contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
	if err != nil {
		return err
	}
	_, err = e.evaluateCachedBin(ctx, inst, entry, contextPtr, contextLen, out)
	return err
}

// evaluateCachedBin evaluates with binary results: eval_cached_bin, then
// eval_compile_bin on a miss. compiled reports whether the cache gained the
// flag.
func (e *FlagEvaluator) evaluateCachedBin(ctx context.Context, inst *wasmInstance, entry cacheEntry, contextPtr, contextLen uint32, out *EvaluationResult) (compiled bool, err error) {
	now := nowSeconds()
	code, err := inst.call(ctx, inst.evalCachedBinFn, entry.hash, uint64(contextPtr), uint64(contextLen), now)
	if err != nil {
		return false, fmt.Errorf("eval_cached_bin call failed: %w", err)
	}
	if uint32(code) == binCacheMiss {
		var c uint32
		if c, compiled, err = e.compileBin(ctx, inst, entry, contextPtr, contextLen, now); err != nil {
			return false, err
		}
		code = uint64(c)
	}
	decodeBinaryOrError(ctx, inst, uint32(code), entry.bin, out)
	return compiled, nil
}

// compileBin compiles a flag missing from the instance's compile cache and
// evaluates it (eval_compile_bin): the result's code, and whether the cache
// gained the flag.
func (e *FlagEvaluator) compileBin(ctx context.Context, inst *wasmInstance, entry cacheEntry, contextPtr, contextLen uint32, now uint64) (code uint32, compiled bool, err error) {
	flagPtr, flagLen, err := inst.write(ctx, entry.payload)
	if err != nil {
		return 0, false, fmt.Errorf("failed to write flag payload: %w", err)
	}
	c, err := inst.call(ctx, inst.evalCompileBinFn, entry.hash, uint64(flagPtr), uint64(flagLen), uint64(contextPtr), uint64(contextLen), now)
	_, _ = inst.call(ctx, inst.deallocFn, uint64(flagPtr), uint64(flagLen))
	if err != nil {
		return 0, false, fmt.Errorf("eval_compile_bin call failed: %w", err)
	}
	code = uint32(c)
	compiled = true
	if (code>>binErrorShift)&binFieldMask != 0 {
		// An error result: the payload may not have compiled (nothing
		// cached). Rare; ask the module rather than guess.
		n, err := inst.call(ctx, inst.cacheLenFn)
		if err != nil {
			return 0, false, fmt.Errorf("cache_len call failed: %w", err)
		}
		compiled = int(uint32(n)) > inst.cacheLen
		inst.cacheLen = int(uint32(n))
	} else {
		inst.cacheLen++
	}
	return code, compiled, nil
}

// tidyCache gets an instance's compile cache ready for one more flag: it
// clears the cache when clear is set (a new UpdateState generation) or the
// cache is at WithCompileCacheLimit, and otherwise drops the hashes Forget
// logged since the instance last looked.
func (e *FlagEvaluator) tidyCache(ctx context.Context, inst *wasmInstance, clear bool) error {
	if clear || (e.compileCacheLimit > 0 && inst.cacheLen >= e.compileCacheLimit) {
		return e.clearCache(ctx, inst)
	}
	if inst.forgotEpoch == e.forgets.epoch.Load() {
		return nil
	}
	hashes, epoch, all := e.forgets.since(inst.forgotEpoch)
	if all || len(hashes) > inst.cacheLen {
		// The log no longer reaches back to this instance, or it holds more
		// hashes than the cache has flags: dropping everything is cheaper.
		return e.clearCache(ctx, inst)
	}
	if inst.cacheLen > 0 {
		// Through the context buffer, in chunks: no allocation in the
		// instance, so catching up never grows its memory.
		const chunk = contextBufSize / 8
		buf := make([]byte, 8*min(len(hashes), chunk))
		for len(hashes) > 0 {
			n := min(len(hashes), chunk)
			for i, h := range hashes[:n] {
				binary.LittleEndian.PutUint64(buf[8*i:], h)
			}
			hashes = hashes[n:]
			ptr, length, err := inst.writeContext(ctx, buf[:8*n])
			if err != nil {
				return err
			}
			dropped, err := inst.call(ctx, inst.forgetCachedFn, uint64(ptr), uint64(length))
			if err != nil {
				return fmt.Errorf("forget_cached call failed: %w", err)
			}
			// Forget is for prepared flags; an UpdateState flag with the same
			// payload may be dropped too (it compiles again).
			d := int(uint32(dropped))
			inst.cacheLen = max(0, inst.cacheLen-d)
			inst.preparedLen = max(0, min(inst.preparedLen-d, inst.cacheLen))
		}
	}
	inst.forgotEpoch = epoch
	return nil
}

// clearCache drops an instance's whole compile cache.
func (e *FlagEvaluator) clearCache(ctx context.Context, inst *wasmInstance) error {
	epoch := e.forgets.epoch.Load() // the cleared cache holds nothing older
	if _, err := inst.call(ctx, inst.clearCacheFn); err != nil {
		return fmt.Errorf("clear_cache call failed: %w", err)
	}
	inst.cacheLen = 0
	inst.preparedLen = 0
	inst.forgotEpoch = epoch
	return nil
}

// maxForgetLog bounds the forget log: an instance that has not looked at it
// for this many forgotten hashes clears its whole cache instead.
const maxForgetLog = 1 << 16

// forgetLog is the evaluator-wide log of hashes Forget dropped. Entry i of
// hashes is epoch base+i+1; epoch is the latest. Each instance remembers
// the epoch it has applied (wasmInstance.forgotEpoch) and applies the rest
// on its next use, so Forget never waits for busy instances.
type forgetLog struct {
	mu     sync.Mutex
	base   uint64
	hashes []uint64
	epoch  atomic.Uint64 // base + len(hashes), read without the lock
}

// add logs hashes.
func (l *forgetLog) add(hashes []uint64) {
	if len(hashes) == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hashes = append(l.hashes, hashes...)
	if over := len(l.hashes) - maxForgetLog; over > 0 {
		drop := max(over, maxForgetLog/2)
		l.hashes = append([]uint64(nil), l.hashes[drop:]...)
		l.base += uint64(drop)
	}
	l.epoch.Store(l.base + uint64(len(l.hashes)))
}

// since returns the hashes logged after epoch from, and the latest epoch;
// all is true when the log no longer holds every hash after from.
func (l *forgetLog) since(from uint64) (hashes []uint64, epoch uint64, all bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	epoch = l.base + uint64(len(l.hashes))
	if from < l.base {
		return nil, epoch, true
	}
	return append([]uint64(nil), l.hashes[from-l.base:]...), epoch, false
}

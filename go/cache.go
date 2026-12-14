package evaluator

// Compile-cache mode ("cold storage + per-instance compile cache", the
// default; see WithCompileCache): UpdateState validates and parses the
// configuration once (prepare_flags on a single instance) and keeps, per
// targeted flag, a self-contained payload (canonical rule JSON with $refs
// resolved, variants, default variant, merged metadata) and its 64-bit hash.
// WASM instances hold no flag state: each compiles a flag on first use
// (eval_compile_bin) and serves later calls from its own cache (eval_cached_bin).
//
// A configuration change is incremental (#274): UpdateState sends the reuse
// token of every flag it holds (prepare_flags_since), the module prepares
// only the flags that changed, and the next snapshot is the current one with
// those replaced. Payload hashes are content addresses, so the instances
// keep their compile caches across generations and only forget the hashes
// of the flags that changed or went away.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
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
	// prepare_flags_since: the response holds only the changed flags, the
	// known tokens at the Stale indices matched no flag, and Reuse is the
	// token of each flag in the response that a later call can reuse.
	Incremental bool                  `json:"incremental,omitempty"`
	Stale       []uint32              `json:"stale,omitempty"`
	Reuse       map[string]reuseToken `json:"reuse,omitempty"`
}

// reuseToken lets prepare_flags_since reuse a prepared flag: the hash of
// its source (and everything else it depends on) and the $ref budget it
// took.
type reuseToken struct {
	Hash uint64 `json:"hash"`
	Cost uint64 `json:"cost"`
}

// knownTokens lays out tokens for prepare_flags_since: 16-byte records
// (hash, cost, little-endian) in the order of keys.
func knownTokens(tokens map[string]reuseToken) (keys []string, known []byte) {
	keys = make([]string, 0, len(tokens))
	known = make([]byte, 0, 16*len(tokens))
	for k, t := range tokens {
		keys = append(keys, k)
		known = binary.LittleEndian.AppendUint64(known, t.Hash)
		known = binary.LittleEndian.AppendUint64(known, t.Cost)
	}
	return keys, known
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
	validator, err := e.validatorImage()
	if err != nil {
		return nil, err
	}
	keys, known := knownTokens(old.reuse)
	loader, res, err := e.prepareOnLoader(validator, configBytes, known)
	if err != nil {
		return nil, err
	}
	if !res.Success {
		// Rejected configuration, as in stateful mode: the current
		// generation keeps serving.
		evaluatorSource{e}.retire(loader)
		return res.public(), nil
	}
	return e.commitPrepared(old, loader, res, keys)
}

// prepareOnLoader runs prepare_flags on a loader: a fresh copy of img, so its
// memory afterwards is what prepare_flags needed for this configuration, not
// what an earlier compile cache left. known are the reuse tokens the
// caller holds (see knownTokens). On an error the loader is retired;
// otherwise the caller adopts or retires it.
func (e *FlagEvaluator) prepareOnLoader(img *image, configBytes, known []byte) (*wasmInstance, *prepareResult, error) {
	loader, err := e.spawnFrom(img)
	if err != nil {
		return nil, nil, err
	}
	var res *prepareResult
	err = loaderStep(loader, func() (err error) {
		res, err = prepareInstance(e.ctx, loader, configBytes, known)
		return err
	})
	if err != nil {
		evaluatorSource{e}.retire(loader)
		return nil, nil, err
	}
	return loader, res, nil
}

// commitPrepared turns a successful prepare_flags_since result into the
// next generation: the current snapshot with the changed flags replaced
// (incremental), or a snapshot of the response alone. keys are the flags of
// the tokens sent, in order. It stores the snapshot, logs the compiled
// hashes no flag uses any more for the instances to forget, and retires the
// loader. When a payload does not parse it retires the loader and returns
// an error; the current generation keeps serving and the generation counter
// is untouched.
func (e *FlagEvaluator) commitPrepared(old *cacheSnapshot, loader *wasmInstance, res *prepareResult, keys []string) (*UpdateStateResult, error) {
	// Instances holding a compile cache of this configuration may grow as
	// large: the recycle reference is at least this size.
	preparedPages := loader.module.Memory().Size() / wasmPageSize

	entries := make(map[string]cacheEntry, len(res.CacheFlags))
	for k, f := range res.CacheFlags {
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		bin, err := binaryFlagFromPayload(entry.payload)
		if err != nil {
			evaluatorSource{e}.retire(loader)
			return nil, fmt.Errorf("invalid payload for flag %q: %w", k, err)
		}
		entry.bin = bin
		entries[k] = entry
	}

	snap := buildCacheSnapshot(&res.updateResponse)
	// prepare_flags keeps no state in the instance: every generation of
	// this mode spawns from the setup image.
	snap.image = old.image
	// The flags whose old entries no longer hold: removed, or prepared again.
	var gone []string
	if res.Incremental {
		gone = mergeSnapshot(snap, old, res, keys, entries)
		res.ChangedFlags = changedSince(old.hashes, res.Hashes, gone)
		// A full compile cache of the merged flags may be as large as an
		// earlier generation's.
		snap.recyclePages = max(old.recyclePages, preparedPages)
	} else {
		snap.cacheFlags = entries
		snap.hashes = res.Hashes
		snap.reuse = res.Reuse
		res.ChangedFlags = changedFlags(old.hashes, res.Hashes)
		for k := range old.cacheFlags {
			gone = append(gone, k)
		}
		snap.recyclePages = max(old.image.pages, preparedPages)
	}
	if snap.reuse == nil {
		snap.reuse = map[string]reuseToken{}
	}
	for k := range res.Hashes {
		if _, ok := res.Reuse[k]; !ok {
			snap.untokened = append(snap.untokened, k)
		}
	}

	snap.generation = e.generation.Add(1)
	e.cache.Store(snap)
	// After the store: an evaluation that compiles one of these hashes
	// from the previous snapshot after its instance applied the log notices
	// the newer snapshot (see noteCompiled).
	var forget []uint64
	for _, k := range gone {
		was, ok := old.cacheFlags[k]
		if !ok {
			continue
		}
		if now, ok := snap.cacheFlags[k]; !ok || now.hash != was.hash {
			forget = append(forget, was.hash)
		}
	}
	if len(forget) > len(old.cacheFlags)/2 {
		// Most compiled flags are gone: every instance clears its cache, and
		// the log keeps no hashes for it.
		e.forgets.reset()
	} else {
		e.forgets.add(forget)
	}
	// The loader holds the compiled schema and what prepare_flags needed,
	// none of which evaluating uses: pool instances spawn from the setup
	// image instead (#309).
	evaluatorSource{e}.retire(loader)
	_ = e.pool.fill() // a failed spawn is retried on demand
	return res.public(), nil
}

// mergeSnapshot fills snap (built from an incremental response: the
// changed flags only) with the current snapshot's flags that did not
// change, and returns the flags whose entries in old no longer hold: those
// of stale tokens, those held without a token (always prepared again when
// present) and those prepared again.
func mergeSnapshot(snap, old *cacheSnapshot, res *prepareResult, keys []string, entries map[string]cacheEntry) []string {
	gone := make([]string, 0, len(res.Stale)+len(old.untokened)+len(res.Hashes))
	for _, i := range res.Stale {
		if int(i) < len(keys) {
			gone = append(gone, keys[i])
		}
	}
	gone = append(gone, old.untokened...)
	for k := range res.Hashes {
		gone = append(gone, k)
	}

	pre := maps.Clone(old.preEvaluated)
	req := maps.Clone(old.requiredCtxKey)
	flags := maps.Clone(old.cacheFlags)
	hashes := maps.Clone(old.hashes)
	reuse := maps.Clone(old.reuse)
	for _, k := range gone {
		delete(pre, k)
		delete(req, k)
		delete(flags, k)
		delete(hashes, k)
		delete(reuse, k)
	}
	if hashes == nil {
		hashes = make(map[string]string, len(res.Hashes))
	}
	if reuse == nil {
		reuse = make(map[string]reuseToken, len(res.Reuse))
	}
	for k, v := range snap.preEvaluated {
		pre[k] = v
	}
	for k, v := range snap.requiredCtxKey {
		req[k] = v
	}
	for k, v := range entries {
		flags[k] = v
	}
	for k, v := range res.Hashes {
		hashes[k] = v
	}
	for k, v := range res.Reuse {
		reuse[k] = v
	}
	snap.preEvaluated, snap.requiredCtxKey, snap.cacheFlags, snap.hashes, snap.reuse = pre, req, flags, hashes, reuse
	return gone
}

// changedSince is changedFlags for an incremental update: only the flags in
// the response (hashes) and the ones gone from old can have changed.
func changedSince(old, hashes map[string]string, gone []string) []string {
	changed := []string{}
	seen := make(map[string]struct{}, len(gone))
	for _, k := range gone {
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		now, present := hashes[k]
		if was, held := old[k]; !present && held || present && (!held || was != now) {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	return changed
}

// prepareInstance calls prepare_flags_since on a single instance with the
// reuse tokens known (see knownTokens; none: a whole prepare).
func prepareInstance(ctx context.Context, inst *wasmInstance, configBytes, known []byte) (*prepareResult, error) {
	configPtr, configLen, err := inst.write(ctx, configBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	var knownPtr, knownLen uint32
	if len(known) > 0 {
		if knownPtr, knownLen, err = inst.write(ctx, known); err != nil {
			return nil, fmt.Errorf("failed to write reuse tokens to WASM: %w", err)
		}
		defer inst.deallocFn.Call(ctx, uint64(knownPtr), uint64(knownLen))
	}
	results, err := inst.prepareFn.Call(ctx, uint64(configPtr), uint64(configLen), uint64(knownPtr), uint64(knownLen))
	if err != nil {
		inst.trapped = true
		return nil, fmt.Errorf("prepare_flags_since call failed: %w", err)
	}
	ptr, n := unpackPtrLen(results[0])
	b, err := readFromWasm(inst.module, ptr, n)
	if err != nil {
		return nil, err
	}
	defer inst.deallocFn.Call(ctx, uint64(ptr), uint64(n))
	var res prepareResult
	if err := json.Unmarshal(b, &res); err != nil {
		return nil, fmt.Errorf("failed to unmarshal prepare_flags_since result: %w", err)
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
	if err := e.tidyCache(ctx, inst); err != nil {
		return err
	}
	contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
	if err != nil {
		return err
	}
	compiled, err := e.evaluateCachedBin(ctx, inst, entry, contextPtr, contextLen, out)
	if compiled {
		e.noteCompiled(inst, snap, entry.hash)
	}
	return err
}

// noteCompiled records a flag compiled from snap: when snap is no longer
// the current snapshot, the hash may be one that the update replacing it
// logged for the instances to forget, and that this instance applied
// before compiling it. The instance forgets it on its next tidyCache (if
// the flag is still current, it is compiled again). Rare: an evaluation
// that compiles while an update commits.
func (e *FlagEvaluator) noteCompiled(inst *wasmInstance, snap *cacheSnapshot, hash uint64) {
	if snap != nil && e.cache.Load() != snap {
		inst.staleCompiled = append(inst.staleCompiled, hash)
	}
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
// clears the cache when it is at WithCompileCacheLimit, and otherwise drops
// the hashes Forget and UpdateState logged since the instance last looked,
// and the ones it compiled from a replaced snapshot (see noteCompiled).
func (e *FlagEvaluator) tidyCache(ctx context.Context, inst *wasmInstance) error {
	if e.compileCacheLimit > 0 && inst.cacheLen >= e.compileCacheLimit {
		return e.clearCache(ctx, inst)
	}
	epoch := inst.forgotEpoch
	var hashes []uint64
	if epoch != e.forgets.epoch.Load() {
		var all bool
		hashes, epoch, all = e.forgets.since(inst.forgotEpoch)
		if all {
			// The log no longer reaches back to this instance.
			return e.clearCache(ctx, inst)
		}
	}
	hashes = append(hashes, inst.staleCompiled...)
	inst.staleCompiled = inst.staleCompiled[:0]
	if len(hashes) > inst.cacheLen {
		// More hashes than the cache has flags: dropping everything is
		// cheaper.
		return e.clearCache(ctx, inst)
	}
	if inst.cacheLen > 0 && len(hashes) > 0 {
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
	inst.staleCompiled = inst.staleCompiled[:0]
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

// reset empties the log: every instance that has not applied it all yet
// is behind it, and clears its whole cache on its next use.
func (l *forgetLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.base += uint64(len(l.hashes)) + 1
	l.hashes = nil
	l.epoch.Store(l.base)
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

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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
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

	// reduced is the configuration an incremental prepare prepared, from
	// take_load_reduced (#362); nil after a whole prepare.
	reduced []byte
}

// reuseToken lets prepare_flags_since reuse a prepared flag. It is opaque:
// the record prepare_flags_since takes back, which the module sends as 48
// hex digits (a 128-bit hash of the flag's source and everything else it
// depends on, and the $ref budget it took).
type reuseToken [24]byte

func (t *reuseToken) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	if hex.DecodedLen(len(s)) != len(t) {
		return fmt.Errorf("reuse token of %d hex digits, want %d", len(s), 2*len(t))
	}
	_, err := hex.Decode(t[:], []byte(s))
	return err
}

// knownTokens lays out tokens for prepare_flags_since: their records in
// the order of keys.
func knownTokens(tokens map[string]reuseToken) (keys []string, known []byte) {
	keys = make([]string, 0, len(tokens))
	known = make([]byte, 0, len(reuseToken{})*len(tokens))
	for k, t := range tokens {
		keys = append(keys, k)
		known = append(known, t[:]...)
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

// WithCompileCacheBytes bounds each instance's compile cache by n bytes of
// the module's estimate of its compiled size (each flag, plus each distinct
// rule once: flags with the same rule share it). Before a compile, an
// instance at n drops its whole cache, so a cache exceeds n by at most one
// flag's rule (default 0 = unbounded). It applies alongside
// WithCompileCacheLimit: either one drops the cache.
func WithCompileCacheBytes(n int64) Option {
	return func(c *evaluatorConfig) { c.compileCacheBytes = n }
}

// errNoCacheBytes: WithCompileCacheBytes with a module that has no
// cache_bytes export (built before #344).
var errNoCacheBytes = errors.New("WithCompileCacheBytes needs a WASM module with the cache_bytes export (#344); this module has none")

// cacheFull reports whether an instance's compile cache is at
// WithCompileCacheLimit or WithCompileCacheBytes: it is cleared before the
// next compile.
func (e *FlagEvaluator) cacheFull(inst *wasmInstance) bool {
	return (e.compileCacheLimit > 0 && inst.cacheLen >= e.compileCacheLimit) ||
		(e.compileCacheBytes > 0 && inst.cacheBytes >= e.compileCacheBytes)
}

// readCacheBytes refreshes an instance's cacheBytes from the module, with
// WithCompileCacheBytes only (one call, after a compile or a forget).
func (e *FlagEvaluator) readCacheBytes(ctx context.Context, inst *wasmInstance) error {
	if e.compileCacheBytes <= 0 {
		return nil
	}
	n, err := inst.call(ctx, inst.cacheBytesFn)
	if err != nil {
		return fmt.Errorf("cache_bytes call failed: %w", err)
	}
	inst.cacheBytes = int64(uint32(n))
	return nil
}

func (e *FlagEvaluator) updateStateCached(configBytes []byte) (*UpdateStateResult, error) {
	old := e.cache.Load()
	keys, known := knownTokens(old.reuse)
	base, err := e.loaderImage()
	if err != nil {
		return nil, err
	}
	loader, res, err := e.prepareOnLoader(base, configBytes, known)
	if err != nil {
		return nil, err
	}
	if !res.Success {
		// Rejected configuration, as in stateful mode: the current
		// generation keeps serving.
		evaluatorSource{e}.retire(loader)
		return res.public(), nil
	}
	// ValidationStrict validates what was prepared, before it serves: the
	// changed flags after an incremental prepare (the flags behind the
	// tokens held passed this validation when they were prepared), the
	// whole configuration after a whole one.
	if reject, err := e.strictCheck(configBytes, res.reduced, res.Incremental); err != nil || reject != nil {
		evaluatorSource{e}.retire(loader)
		return reject, err
	}
	e.recordPrepare(res, len(configBytes), loader.module.Memory().Size()/wasmPageSize)
	return e.commitPrepared(old, loader, res, keys, configBytes)
}

// prepareOnLoader runs prepare_flags on a loader: a fresh copy of img, so its
// memory afterwards is what prepare_flags needed for this configuration, not
// what an earlier compile cache left. known are the reuse tokens the
// caller holds (see knownTokens). On an error the loader is retired;
// otherwise the caller adopts or retires it.
//
// The loader's memory is reserved for what the last whole prepare needed,
// scaled to this configuration (see loaderMemory); the caller records a
// successful whole one that it keeps (after the validation of
// ValidationStrict) as the next one's reference (recordPrepare). With
// tokens, the module decides whether the prepare is whole, so the
// reservation is lazy (#360): taken only once the memory grows past what
// the last incremental prepare, which prepares only the changed flags,
// needed (lazyFrom; recordPrepare records it too). A lazy threshold at or
// past the reservation reserves at once. The caller holds updateMu.
func (e *FlagEvaluator) prepareOnLoader(img *image, configBytes, known []byte) (*wasmInstance, *prepareResult, error) {
	loader, err := e.spawnReserved(img, e.prepareReservation(img, len(configBytes), len(known) > 0))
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

// prepareReservation is the reservation of a prepare's loader, spawned from
// img, for configLen bytes, with or without reuse tokens (see
// prepareOnLoader).
func (e *FlagEvaluator) prepareReservation(img *image, configLen int, tokens bool) reservation {
	r := reservation{bytes: loaderReserve(e.lastPrepare, img, configLen, prepareBytesPerConfigByte)}
	if tokens && r.bytes > 0 {
		if r.from = lazyFrom(e.lastIncremental, img, configLen); r.from >= r.bytes {
			r.from = 0
		}
	}
	return r
}

// recordPrepare makes a prepare of configLen bytes that needed pages of
// memory the next one's reference (see prepareOnLoader), once it succeeded
// and passed the validation of ValidationStrict: a whole one for the
// reservation, an incremental one for when a prepare with tokens takes it.
func (e *FlagEvaluator) recordPrepare(res *prepareResult, configLen int, pages uint32) {
	switch {
	case !res.Success:
	case res.Incremental:
		e.lastIncremental.record(configLen, pages)
	default:
		e.lastPrepare.record(configLen, pages)
	}
}

// commitPrepared turns a successful prepare_flags_since result into the
// next generation: the current snapshot with the changed flags replaced
// (incremental), or a snapshot of the response alone. keys are the flags of
// the tokens sent, in order. It stores the snapshot, logs the compiled
// hashes no flag uses any more for the instances to forget, and retires the
// loader; after a whole prepare of configBytes it may release the garbage
// (releaseAfterLoad). An update that changes nothing keeps the current
// snapshot and generation. When a payload does not parse it retires the
// loader and returns an error; the current generation keeps serving and
// the generation counter is untouched.
func (e *FlagEvaluator) commitPrepared(old *cacheSnapshot, loader *wasmInstance, res *prepareResult, keys []string, configBytes []byte) (*UpdateStateResult, error) {
	if res.Incremental && len(res.Stale) == 0 && len(res.Hashes) == 0 && len(old.untokened) == 0 {
		// Every flag held is unchanged (and so are the flag-set metadata and
		// $evaluators, which every token covers): nothing to store.
		evaluatorSource{e}.retire(loader)
		res.ChangedFlags = nil
		return res.public(), nil
	}
	// Instances holding a compile cache of this configuration may grow as
	// large as prepare_flags needed for it.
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
	// The flags whose old entries no longer hold (removed, or prepared
	// again), each once.
	var gone []string
	if res.Incremental {
		gone = mergeSnapshot(snap, old, res, keys, entries)
		res.ChangedFlags = changedSince(old.hashes, res.Hashes, gone)
		// The reduced prepare's memory says nothing about the merged set:
		// scale the last whole prepare's to it, so the reference follows
		// the set as it grows or shrinks.
		snap.prepPagesPerFlag = old.prepPagesPerFlag
		snap.recyclePages = max(old.image.pages, preparedPages, e.preparePagesFor(snap.prepPagesPerFlag, len(snap.hashes)))
	} else {
		snap.cacheFlags = entries
		snap.hashes = res.Hashes
		snap.reuse = res.Reuse
		res.ChangedFlags = changedFlags(old.hashes, res.Hashes)
		gone = make([]string, 0, len(old.cacheFlags))
		for k := range old.cacheFlags {
			gone = append(gone, k)
		}
		snap.prepPagesPerFlag = e.preparePagesPerFlag(preparedPages, len(res.Hashes))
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
	// The loader holds what prepare_flags needed, which evaluating does
	// not use: pool instances spawn from the setup
	// image instead (#309).
	evaluatorSource{e}.retire(loader)
	_ = e.pool.fill() // a failed spawn is retried on demand
	if !res.Incremental {
		e.releaseAfterLoad(len(configBytes), preparedPages)
	}
	return res.public(), nil
}

// defaultPreparePagesPerFlag is the memory per flag a prepare is assumed to
// need when no whole prepare of a few flags measured it: a compiled flag's
// allowance (see compiledFlagAllowance), in pages.
const defaultPreparePagesPerFlag = float64(compiledFlagAllowance) / wasmPageSize

// preparePagesPerFlag is what a whole prepare of n flags needed per flag, in
// pages, above the loader image it ran on.
func (e *FlagEvaluator) preparePagesPerFlag(preparedPages uint32, n int) float64 {
	if n < 100 || e.loader == nil {
		// Too few flags to tell the per-flag memory from the fixed part.
		return defaultPreparePagesPerFlag
	}
	return float64(preparedPages-min(preparedPages, e.loader.pages)) / float64(n)
}

// preparePagesFor estimates the pages a whole prepare of n flags needs at
// perFlag pages a flag: the recycle reference of an incremental update.
func (e *FlagEvaluator) preparePagesFor(perFlag float64, n int) uint32 {
	var base uint32
	if e.loader != nil {
		base = e.loader.pages
	}
	return base + uint32(math.Ceil(perFlag*float64(n)))
}

// mergeSnapshot fills snap (built from an incremental response: the
// changed flags only) with the current snapshot's flags that did not
// change, and returns the flags whose entries in old no longer hold, each
// once: those of stale tokens, those held without a token (always prepared
// again when present) and those prepared again.
func mergeSnapshot(snap, old *cacheSnapshot, res *prepareResult, keys []string, entries map[string]cacheEntry) []string {
	n := len(res.Stale) + len(old.untokened) + len(res.Hashes)
	seen := make(map[string]struct{}, n)
	gone := make([]string, 0, n)
	add := func(k string) {
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			gone = append(gone, k)
		}
	}
	for _, i := range res.Stale {
		if int(i) < len(keys) {
			add(keys[i])
		}
	}
	for _, k := range old.untokened {
		add(k)
	}
	for k := range res.Hashes {
		add(k)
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
// the response (hashes) and the ones gone from old (each once) can have
// changed.
func changedSince(old, hashes map[string]string, gone []string) []string {
	changed := []string{}
	for _, k := range gone {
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
	// Taken in every validation mode, before the instance goes back to the
	// pool or is retired, so its memory keeps no copy of it (#362).
	if res.Success {
		if res.reduced, err = takeOut(ctx, inst, inst.takeReducedFn, "take_load_reduced"); err != nil {
			return nil, err
		}
	}
	return &res, nil
}

// evaluateCached evaluates via the instance's compile cache, compiling on a miss.
func (e *FlagEvaluator) evaluateCached(ctx context.Context, inst *wasmInstance, snap *cacheSnapshot, key string, entry cacheEntry, contextBytes []byte, out *EvaluationResult) (err error) {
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
		e.noteCompiled(inst, snap, key, entry.hash)
	}
	return err
}

// noteCompiled records the flag key compiled from snap with hash: when an
// update has replaced snap meanwhile and the current snapshot holds key
// with another hash (or not at all), hash may be one the update logged for
// the instances to forget, and that this instance applied before compiling
// it. The instance forgets it on its next tidyCache. A flag the update left
// unchanged stays compiled.
func (e *FlagEvaluator) noteCompiled(inst *wasmInstance, snap *cacheSnapshot, key string, hash uint64) {
	if snap == nil {
		return
	}
	if cur := e.cache.Load(); cur != snap {
		if now, ok := cur.cacheFlags[key]; !ok || now.hash != hash {
			inst.staleCompiled = append(inst.staleCompiled, hash)
		}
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
	if err := e.readCacheBytes(ctx, inst); err != nil {
		return 0, false, err
	}
	return code, compiled, nil
}

// tidyCache gets an instance's compile cache ready for one more flag: it
// clears the cache when it is at WithCompileCacheLimit or
// WithCompileCacheBytes (see cacheFull), and otherwise drops
// the hashes Forget and UpdateState logged since the instance last looked,
// and the ones it compiled from a replaced snapshot (see noteCompiled).
func (e *FlagEvaluator) tidyCache(ctx context.Context, inst *wasmInstance) error {
	if e.cacheFull(inst) {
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
		if err := e.readCacheBytes(ctx, inst); err != nil {
			return err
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
	inst.cacheBytes = 0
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

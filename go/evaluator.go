package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"runtime"
	"runtime/metrics"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// wasmInstance holds per-instance WASM state. Each instance has its own
// linear memory and can evaluate independently.
type wasmInstance struct {
	module      api.Module
	allocFn     api.Function
	deallocFn   api.Function
	loadFlagsFn api.Function
	// takeTokensFn hands over the reuse tokens of the last load (#330).
	takeTokensFn api.Function
	// takeReducedFn hands over the configuration an incremental load or
	// prepare loaded (#362): what ValidationStrict validates.
	takeReducedFn api.Function
	// possibleFn tells whether an incremental load would load (#330).
	possibleFn api.Function

	// Binary result exports (see ARCHITECTURE.md, "Binary Evaluation Result").
	evalByIndexBinFn api.Function
	binMessageFn     api.Function
	evalCachedBinFn  api.Function // compile cache (see prepareFn)
	evalCompileBinFn api.Function // compile cache (see prepareFn)
	contextBufPtr    uint32       // the context buffer (see writeContext)
	contextBufSize   uint32
	image            *image      // the generation's snapshot this instance was spawned from
	idle             atomic.Bool // free in the pool (see instancePool)
	trapped          bool        // a call failed: retired instead of pooled
	lastUsed         int64       // pool clock when last returned (see instancePool)

	// Per-call scratch, reused across evaluations: the instance is held by one
	// goroutine at a time (pool checkout), so none of these need locking.
	stack      [callStackSize]uint64 // CallWithStack params/results
	ctxScratch []byte                // serialized context

	// The compile cache: UpdateState's in compile-cache mode, and prepared
	// flags' in both modes.
	prepareFn      api.Function
	clearCacheFn   api.Function
	forgetCachedFn api.Function
	cacheLenFn     api.Function
	cacheBytesFn   api.Function // only with WithCompileCacheBytes
	// Hashes compiled from a snapshot that an update replaced meanwhile,
	// forgotten on the next tidyCache (see noteCompiled).
	staleCompiled []uint64
	cacheLen      int    // flags in the cache (an upper bound after a forget)
	cacheBytes    int64  // estimated compiled bytes (read only with WithCompileCacheBytes)
	preparedLen   int    // of those, compiled for prepared flags (see compiledFlagAllowance)
	forgotEpoch   uint64 // forget log entries applied to the cache (see forgetLog)

	// Batch evaluation (EvaluateAll, EvaluatePreparedFlags): the exports, and
	// the buffer the flags' ids are written to (allocated on first use,
	// grown on demand).
	evalCachedBatchFn api.Function
	evalIndexBatchFn  api.Function
	batchPtr          uint32
	batchCap          uint32

	calls uint64 // WASM calls made through call (tests: no-WASM-call checks)

	// A validator module instance (#348) binds only alloc, dealloc and these.
	validateFn api.Function // validate_flags
}

// cacheSnapshot holds all host-side caches. Replaced atomically on UpdateState.
type cacheSnapshot struct {
	generation     uint64
	preEvaluated   map[string]*sharedResult
	requiredCtxKey map[string]*contextPlan // flag -> how to write its filtered context; present = filter
	flagIndex      map[string]uint32
	binTable       []*binaryFlag         // per flag index
	cacheFlags     map[string]cacheEntry // compile-cache mode only
	hashes         map[string]string     // definition hash per flag: changedFlags of the next update
	reuse          map[string]reuseToken // compile-cache mode: what the next update sends to reuse a flag
	untokened      []string              // compile-cache mode: flags without a reuse token (prepared on every update)
	// tokens is the reuse token record of each flag by index (stateful
	// mode): what the next update sends to load only the changed flags.
	tokens []byte
	// wholePages and wholeFlags are the image size and the flag count of the
	// last whole load (stateful mode): an incremental load's image may not
	// be larger than that load's scaled to its flag count (pageLimit).
	wholePages uint32
	wholeFlags int
	// prepPagesPerFlag is the memory per flag of the last whole prepare
	// (compile-cache mode), in pages: an incremental update scales it to
	// its merged set for the recycle reference.
	prepPagesPerFlag float64
	notFoundMeta     map[string]interface{} // flag-set metadata without $ keys: FlagSetMetadata and FLAG_NOT_FOUND
	notFound         *sharedResult          // how to copy a FLAG_NOT_FOUND result's notFoundMeta (nil without any)
	loaded           bool                   // built from a successful configuration: unknown flags are answered on the host
	image            *image                 // the instances' snapshot for this generation
	// recyclePages is the recycle reference in pages: the image's pages
	// (stateful), or the larger of the setup image's pages and the pages
	// prepare_flags needed for this generation (compile cache).
	recyclePages uint32

	// The snapshot's flags laid out for EvaluateAll, built on first use.
	batchOnce sync.Once
	batch     *snapshotBatch
}

// contextPlan is the precomputed, per-configuration part of a flag's filtered
// context document: the JSON-escaped field names of the context keys to
// forward. The module adds $flagd.
type contextPlan struct {
	keys   []string // context keys to forward, as in the context map
	fields [][]byte // `"<escaped key>":` for each of keys
	// sorted: keys are in byte order (the module sends them sorted), so a
	// context much smaller than the plan can be walked instead of the plan,
	// binary-searching keys (#343). No index: nothing per key.
	sorted bool
}

// minWalkPlan is the fewest plan keys for which the context is ever walked
// instead of the plan (#343): under it, the plan walk costs well under a
// microsecond.
const minWalkPlan = 32

// walkContext reports whether a context of ctxLen keys is cheaper to walk
// than the plan: each context key costs a binary search of the plan
// (about log2 plan comparisons) where each plan key costs one map lookup,
// so the break-even context is about plan/log2(plan) keys (see
// BenchmarkFilteredContextWalks: 32/5, 64/9, 256/28, 4096/315).
func (p *contextPlan) walkContext(ctxLen int) bool {
	n := len(p.keys)
	return p.sorted && ctxLen*bits.Len(uint(n)) <= n
}

func newContextPlan(keys []string) *contextPlan {
	p := &contextPlan{keys: keys, fields: make([][]byte, len(keys))}
	for i, k := range keys {
		b := append(make([]byte, 0, len(k)+3), '"')
		b = appendEscapedJSONString(b, k)
		p.fields[i] = append(b, '"', ':')
	}
	p.sorted = len(keys) >= minWalkPlan && slices.IsSorted(keys)
	return p
}

// FlagEvaluator evaluates feature flags using a pool of flagd-evaluator WASM
// instances. It is safe for concurrent use from multiple goroutines.
//
// Pre-evaluated (static/disabled) flags are served lock-free via atomic cache.
// Targeting flags evaluate in parallel up to the pool's maximum size.
type FlagEvaluator struct {
	ctx context.Context

	// The runtime and compiled module instances are created from; replaced
	// once if a caller's compilation cache stops working (see replaceEngine).
	engine        atomic.Pointer[wasmEngine]
	engineMu      sync.Mutex
	enginesClosed bool          // set by Close, under engineMu
	oldEngines    []*wasmEngine // replaced engines, closed by Close
	// The module instances the evaluator created: Close closes them (the
	// shared engine's runtime outlives the evaluator, see ownedModules).
	// Allocated apart from the evaluator, for its cleanup.
	modules *ownedModules
	// validatorWanted: the evaluator asked for the validator module (#348;
	// tests: the shared engine's compilation is the process's).
	validatorWanted atomic.Bool
	initialMem      uint32 // a fresh instance's memory size

	// Pool of WASM instances, all spawned from the current cache snapshot's
	// image (see instancePool).
	pool    *instancePool
	retired atomic.Uint64 // instances retired so far

	// Host-side caches and the instances' image: swapped atomically on
	// UpdateState, which starts a new generation.
	cache atomic.Pointer[cacheSnapshot]

	// Serializes UpdateState calls, and Close with them
	updateMu sync.Mutex

	// The image every UpdateState loader is spawned from (see
	// loaderImage), made on the first update; under updateMu.
	loader *image

	// The validator module's image (see validatorImage), made on the first
	// validation; under validatorMu (the background validation of
	// ValidationPermissive runs outside updateMu).
	validatorMu sync.Mutex
	validator   *image
	// validateHook, when set, is called with the configuration each
	// ValidationStrict validation validates (tests).
	validateHook func(config []byte)

	// Set by Close: evaluations and updates fail as results from then on.
	closed atomic.Bool

	// Generation counter — incremented on each UpdateState
	generation atomic.Uint64

	// Stateful updates that loaded only the changed flags (#330).
	incrementalLoads atomic.Uint64
	// Memory retired by incremental updates since the last GC
	// collectRetired forced (under updateMu), and the GCs it forced.
	retiredSinceGC uint64
	forcedGCs      atomic.Uint64

	// Config retained for creating new instances
	validationMode ValidationMode

	// The background validation of ValidationPermissive (nil otherwise).
	validation *backgroundValidator

	compileCache      bool
	compileCacheLimit int
	compileCacheBytes int64

	noMemoryRelease bool // WithoutMemoryRelease (replaceEngine, UpdateState)

	// What the last whole load (stateful mode) and the last whole prepare
	// (compile-cache mode, and large PrepareFlags) needed, for reserving
	// the next loader's memory (under updateMu; see loaderMemory).
	lastLoad, lastPrepare loadEstimate
	// What the last incremental prepare needed, for the threshold of a
	// prepare with reuse tokens (#360; under updateMu; see lazyFrom).
	lastIncremental loadEstimate
	// What the last Strict validation needed, for reserving the next
	// validator instance's memory (#348; under updateMu).
	lastValidate loadEstimate

	// Loads that returned their garbage to the OS (#345).
	loadReleases  atomic.Uint64
	releaseWanted bool // a load marked a release (releaseAfterLoad; under updateMu)
	// When the last release of a load or of the background validation
	// ran: they share one releaseInterval (#376).
	releases releaseClock
	// Background validations (ValidationPermissive) that returned their
	// garbage to the OS (#376; see backgroundValidator.releaseDue).
	validationReleases atomic.Uint64
	// What loader memories did (#345, #360; see loaderStats).
	loaderStats *loaderStats
	// The same for validator module instances (#348).
	validatorStats *loaderStats

	// Hashes Forget dropped, applied to each instance's compile cache on its
	// next use.
	forgets forgetLog
}

// NewFlagEvaluator creates a new flag evaluator with the given options.
// The WASM module is compiled once; the pool starts with WithPoolMin
// instances. Call Close() when done to release resources.
//
// When it compiled the module (the first evaluator on a compilation cache,
// or with WithoutCompilationCache), NewFlagEvaluator then runs one
// process-wide GC and returns the free heap to the OS (debug.FreeOSMemory),
// so the compiler's ~120 MB of garbage does not stay resident. Its cost grows
// with the host's live heap; WithoutMemoryRelease turns it off. A large
// UpdateState releases its garbage the same way (see WithoutMemoryRelease).
func NewFlagEvaluator(opts ...Option) (*FlagEvaluator, error) {
	cfg := &evaluatorConfig{compileCache: true}
	for _, opt := range opts {
		opt(cfg)
	}
	if m := cfg.mode(); m < ValidationStrict || m > ValidationOff {
		return nil, fmt.Errorf("invalid validation mode %d", int(m))
	}
	pc := poolConfig{min: cfg.poolMin, max: cfg.poolMax, idleTimeout: cfg.idleTimeout, now: cfg.clock}
	if pc.min <= 0 {
		pc.min = defaultPoolMin
	}
	if pc.max <= 0 {
		pc.max = defaultPoolMax()
	}
	if pc.max < pc.min {
		pc.max = pc.min
	}
	if pc.idleTimeout == 0 {
		pc.idleTimeout = defaultIdleTimeout
	}

	ctx := context.Background()

	// ValidationStrict compiles the validator module (#348) with the
	// evaluator module, at once; ValidationPermissive compiles it on the
	// background validation's first job, ValidationOff never.
	strict := cfg.mode() == ValidationStrict
	en, compiled, err := newEngine(ctx, cfg, strict)
	if err != nil {
		return nil, err
	}

	e := &FlagEvaluator{
		ctx:               ctx,
		initialMem:        initialMemoryBytes(en.compiled),
		validationMode:    cfg.mode(),
		compileCache:      cfg.compileCache,
		compileCacheLimit: cfg.compileCacheLimit,
		compileCacheBytes: cfg.compileCacheBytes,
		noMemoryRelease:   cfg.noMemoryRelease,
		modules:           &ownedModules{},
		loaderStats:       new(loaderStats),
		validatorStats:    new(loaderStats),
	}
	e.engine.Store(en)
	e.validatorWanted.Store(strict)
	if e.validationMode == ValidationPermissive {
		e.validation = newBackgroundValidator(e, cfg.warningHandler)
	}

	// The first instance is set up; its image is the generation before the
	// first configuration, and every other instance is spawned from it.
	first, err := e.setupInstance()
	if err != nil {
		e.closeEngines()
		return nil, fmt.Errorf("failed to create WASM instance: %w", err)
	}
	img, err := takeImage(first, e.initialMem)
	if err != nil {
		e.closeEngines()
		return nil, err
	}
	first.image = img
	e.cache.Store(&cacheSnapshot{
		preEvaluated:   make(map[string]*sharedResult),
		requiredCtxKey: make(map[string]*contextPlan),
		flagIndex:      make(map[string]uint32),
		image:          img,
		recyclePages:   img.pages,
	})

	insts := []*wasmInstance{first}
	for len(insts) < pc.min {
		inst, err := e.spawnFrom(img)
		if err != nil {
			e.closeEngines()
			return nil, fmt.Errorf("failed to create WASM instance %d: %w", len(insts), err)
		}
		insts = append(insts, inst)
	}
	garbage := compiled.garbage()
	if strict {
		// Compiled meanwhile; a failure fails the evaluator.
		_, info, err := en.validatorModule(ctx)
		if err != nil {
			e.closeEngines()
			return nil, err
		}
		garbage = garbage || info.garbage()
	}
	e.pool = newInstancePool(evaluatorSource{e}, pc, insts)
	// An evaluator dropped without Close: its instances live in the shared
	// engine's runtime, which outlives it (#326), so the GC would not take
	// them with the evaluator. The cleanup closes them. It must not reach
	// the evaluator: modules, and everything the runtime keeps of an
	// instance (its memory allocator: loaderStats), is allocated apart.
	runtime.AddCleanup(e, func(m *ownedModules) { m.closeAll(context.Background()) }, e.modules)

	// After the instances are set up, so their set-up garbage goes too.
	if garbage && !e.noMemoryRelease {
		releaseMemory()
	}
	return e, nil
}

// initialMemoryBytes is the size of a fresh instance's memory.
func initialMemoryBytes(compiled wazero.CompiledModule) uint32 {
	for _, m := range compiled.ExportedMemories() {
		return m.Min() * wasmPageSize
	}
	return 0
}

// Close releases all resources associated with the evaluator. It is
// idempotent: later calls do nothing and return nil. It waits for a running
// UpdateState and a running background validation (ValidationPermissive),
// drops a pending one, and no warning handler is called afterwards. It does
// not wait for the background worker's first job while that compiles the
// validator module (a second or more, #348): Close returns, the worker
// exits after the compile without validating, and the engines are closed
// then, in the background. Afterwards every evaluation, also of a flag answered on the
// host, is an ERROR/GENERAL result with an "evaluator is closed" message, and
// every UpdateState returns Success false with that message. An evaluation
// already running finishes, or fails as a GENERAL result when its instance is
// closed under it; one waiting for an instance stops waiting. Close closes
// the module instances the evaluator created; on the shared compilation
// cache the runtime they ran in stays open for the other evaluators (#326).
//
// Call Close when done. An evaluator dropped without it still has its
// instances closed, by a cleanup once the GC finds it unreachable; until
// then its pool's memory stays in use, and the GC decides when that is.
func (e *FlagEvaluator) Close() error {
	// Before updateMu, so a handler calling UpdateState does not deadlock
	// it; the worker spawns from the engines closed below. A worker still
	// compiling the validator module (its first job, #348) is not waited
	// for: the engines are closed once it exits.
	compiling := false
	if e.validation != nil {
		compiling = e.validation.stop()
	}
	e.updateMu.Lock()
	defer e.updateMu.Unlock()
	if !e.closed.CompareAndSwap(false, true) {
		return nil
	}
	e.pool.close()
	for _, inst := range e.pool.takeIdle() {
		e.closeInstance(inst)
	}
	// A closed evaluator that is still referenced holds no image.
	e.loader = nil
	e.validatorMu.Lock()
	e.validator = nil
	e.validatorMu.Unlock()
	if compiling {
		go func() {
			e.validation.wait()
			_ = e.closeEngines()
		}()
		return nil
	}
	return e.closeEngines()
}

// errClosedMessage is the error message of evaluations and updates after Close.
const errClosedMessage = "evaluator is closed"

// UpdateState validates and applies a flag configuration and returns the
// keys of the flags that changed. It never fails: a rejected configuration
// (invalid JSON or YAML, a schema error, a limit), one over the size limit,
// a trap in the module and an output that does not decode return a result
// with Success false and the reason in Error; the current configuration,
// its flag-set metadata and the host-side caches stay unchanged and keep
// serving.
func (e *FlagEvaluator) UpdateState(configJSON string) *UpdateStateResult {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()

	if e.closed.Load() {
		return failedUpdate(errClosedMessage)
	}
	if len(configJSON) > maxConfigSize {
		return failedUpdate(fmt.Sprintf("configuration of %d bytes exceeds the maximum of %d bytes", len(configJSON), maxConfigSize))
	}
	configBytes := []byte(configJSON)
	res, err := e.updateState(configBytes)
	// Posted before the release, which the validation then takes over
	// (see releasePending).
	if err == nil && res.Success && e.validation != nil {
		e.validation.post(configBytes)
	}
	e.releasePending()
	if err != nil {
		return failedUpdate(err.Error())
	}
	return res
}

// failedUpdate is the result of an update that did not apply.
func failedUpdate(message string) *UpdateStateResult {
	return &UpdateStateResult{Success: false, Error: message, ChangedFlags: []string{}}
}

// loaderStep runs one step of an update on the loader instance, before
// anything is stored: a panic in it (a trap wazero did not return as an
// error) becomes an error and marks the loader trapped, so the update fails
// with the current generation serving and the caller retires the loader.
// Nothing after the new snapshot is stored is recovered: from there the
// update has applied.
func loaderStep(loader *wasmInstance, step func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			loader.trapped = true
			err = fmt.Errorf("WASM panic: %v", r)
		}
	}()
	return step()
}

// updateState applies a configuration within the size limit (UpdateState
// holds updateMu). An error leaves the current generation serving.
func (e *FlagEvaluator) updateState(configBytes []byte) (*UpdateStateResult, error) {
	if e.compileCache {
		return e.updateStateCached(configBytes)
	}

	cur := e.cache.Load()

	// One instance loads the configuration, outside the pool, so the pool
	// keeps serving the current generation meanwhile. It is a copy of the
	// loader image, not of the current generation: its memory, the next
	// generation's image, then holds this configuration's load and no
	// remains of the previous ones (#309).
	base, err := e.loaderImage()
	if err != nil {
		return nil, err
	}
	// Only the changed flags, in a copy of the current image (#330), when
	// the module would load them: asked first in another small instance
	// (not the loader: the question's garbage would raise the whole load's
	// image, by 41 pages for a 20,000-flag set shrinking to 2,000), so an
	// update that loads whole (most flags or a top-level member changed)
	// copies no image for nothing.
	if cur.loaded && len(cur.tokens) > 0 {
		possible, err := e.loadPossible(base, configBytes, cur.tokens)
		if err != nil {
			return nil, err
		}
		if possible {
			if res, err := e.updateIncremental(cur, configBytes); res != nil || err != nil {
				return res, err
			}
		}
	}

	// A whole load. The loader's memory is reserved for what the last whole
	// load needed, scaled to this configuration (see loaderMemory): spawned
	// only now, so an incremental update reserves nothing.
	loader, err := e.spawnReserved(base, reservation{bytes: loaderReserve(e.lastLoad, base, len(configBytes), loadBytesPerConfigByte)})
	if err != nil {
		return nil, err
	}
	discard := func() { evaluatorSource{e}.retire(loader) }

	var result *loadResponse
	err = loaderStep(loader, func() (err error) {
		result, err = loadInstanceSince(e.ctx, loader, configBytes, nil)
		return err
	})
	if err != nil {
		discard()
		return nil, err
	}
	if !result.Success {
		// Rejected configuration: the current generation keeps serving, with
		// its host-side caches (pre-evaluated results, indices, flag-set
		// metadata) instead of the empty ones of a failed result.
		discard()
		return failedUpdate(result.Error), nil
	}
	// Validated before the image is copied: a rejected load copies none.
	if reject, err := e.strictCheck(configBytes, nil, false); err != nil || reject != nil {
		discard()
		return reject, err
	}
	update, binTable, hashes, err := result.caches()
	if err != nil {
		discard()
		return nil, err
	}

	// The loader is idle: its memory is the new generation's image.
	var img *image
	err = loaderStep(loader, func() (err error) {
		img, err = takeImage(loader, e.initialMem)
		return err
	})
	if err != nil {
		discard()
		return nil, err
	}
	loader.image = img

	update.ChangedFlags = changedFlags(cur.hashes, hashes)
	snap := buildCacheSnapshot(update)
	snap.generation = e.generation.Add(1)
	snap.binTable = binTable
	snap.hashes = hashes
	snap.image = img
	snap.recyclePages = img.pages
	snap.tokens = result.tokens()
	snap.wholePages = img.pages
	snap.wholeFlags = len(binTable)
	e.lastLoad.record(len(configBytes), img.pages)
	e.serve(snap, loader)
	e.releaseAfterLoad(len(configBytes), img.pages)
	return update.public(), nil
}

// serve makes snap, whose image loader holds, the current generation (the
// caller holds updateMu). The pool serves it from here: it only hands out
// instances of the current image and retires the others when they are
// returned (or now, if idle).
func (e *FlagEvaluator) serve(snap *cacheSnapshot, loader *wasmInstance) {
	e.cache.Store(snap)
	e.pool.retireStale()
	if e.pool.adopt(loader) {
		e.pool.put(loader)
	}
	_ = e.pool.fill() // a failed spawn is retried on demand
}

// updateIncremental loads only the flags that changed since cur (#330), in
// a copy of cur's image, which holds cur's flags, validates them in
// ValidationStrict and serves the result. It returns nil, nil, with cur
// serving, when it does not load: no tokens, the module refuses (a
// rejection: the whole load reports it), the copy's memory is over
// pageLimit, or anything failed. The caller then loads the whole
// configuration in the loader it asked loadPossible. A load that
// ValidationStrict rejects (or fails to validate) is not loaded whole: it
// returns the rejection (or the error), with cur serving.
func (e *FlagEvaluator) updateIncremental(cur *cacheSnapshot, configBytes []byte) (*UpdateStateResult, error) {
	if !cur.loaded || len(cur.tokens) == 0 || len(cur.tokens) != len(reuseToken{})*len(cur.binTable) {
		return nil, nil
	}
	loader, err := e.spawnFrom(cur.image)
	if err != nil {
		return nil, nil
	}
	discard := func() { evaluatorSource{e}.retire(loader) }
	var result *loadResponse
	loaded := false
	err = loaderStep(loader, func() (err error) {
		if result, err = loadInstanceSince(e.ctx, loader, configBytes, cur.tokens); err != nil || !result.Incremental || !result.Success {
			return err
		}
		// Checked before the image is copied.
		loaded = loader.module.Memory().Size()/wasmPageSize <= e.pageLimit(cur, result.Count)
		return nil
	})
	if err != nil || !loaded {
		discard()
		return nil, nil
	}
	// The changed flags only: the kept ones passed this validation when
	// they were loaded. Before the image is copied: a rejected load copies
	// none.
	if reject, err := e.strictCheck(configBytes, result.reduced, true); err != nil || reject != nil {
		discard()
		return reject, err
	}
	// The loader is idle: its memory is the new generation's image.
	var img *image
	err = loaderStep(loader, func() (err error) {
		img, err = takeImage(loader, e.initialMem)
		return err
	})
	if err != nil {
		discard()
		return nil, nil
	}
	loader.image = img
	snap, err := mergeLoad(cur, result)
	if err != nil {
		discard()
		return nil, nil
	}
	snap.generation = e.generation.Add(1)
	snap.image = img
	snap.recyclePages = img.pages
	snap.wholePages = cur.wholePages
	snap.wholeFlags = cur.wholeFlags
	changed := changedFlags(cur.hashes, snap.hashes)
	// What the update retires: the old image and the pool's instances of it
	// (each at least the image's size).
	retired := uint64(cur.image.pages) * wasmPageSize * uint64(1+e.pool.len())
	e.serve(snap, loader)
	e.collectRetired(retired)
	e.incrementalLoads.Add(1)
	return &UpdateStateResult{Success: true, ChangedFlags: changed}, nil
}

// releaseGrowth is the loader growth (memory above the loader image)
// from which a whole load returns its garbage to the OS (#345). A load's
// garbage on the Go heap is a few times its loader's growth: the memory
// itself (copied as it grew past a reservation), the image, the decoded
// response and, in stateful mode, the instances the update retired. An
// idle process would keep it resident until the forced GC two minutes
// later, as with the compiler's (releaseAfterCompile). Lowered in tests.
var releaseGrowth uint64 = 16 << 20

// releaseInterval is the least time between two load releases of an
// evaluator: a host loading large configurations back to back pays the
// full GC at most this often. Lowered in tests.
var releaseInterval = 10 * time.Second

// releaseAfterLoad marks a whole load's garbage for return to the OS
// (debug.FreeOSMemory, by releasePending) after it applied: a
// configuration of at least minEstimatedConfig bytes whose loader ended
// with pages of memory, at least releaseGrowth above the loader image,
// at most once per releaseInterval, unless WithoutMemoryRelease. The gate
// is the load itself, not the process's allocation meanwhile, so the
// host's own allocation never triggers it. Incremental updates leave
// little garbage (collectRetired covers what they retire); a rejected or
// failed load releases nothing, so a host retrying a bad configuration
// pays no GC. Called under updateMu (UpdateState, PrepareFlags).
func (e *FlagEvaluator) releaseAfterLoad(configLen int, pages uint32) {
	if e.noMemoryRelease || configLen < minEstimatedConfig {
		return
	}
	var base uint32
	if e.loader != nil {
		base = e.loader.pages
	}
	if pages <= base || uint64(pages-base)*wasmPageSize < releaseGrowth {
		return
	}
	if e.releases.wait() > 0 {
		return
	}
	e.releaseWanted = true
}

// releasePending runs the release releaseAfterLoad marked. UpdateState and
// PrepareFlags call it once the load's frames returned, so the GC also
// finds the decoded response and the load's other locals unreachable
// (released inside them, RSS stayed 15-30 MiB above a GC after the call).
// With ValidationPermissive, while a background validation is pending or
// running (the one UpdateState just posted), it leaves the release to it
// (#376): that validation of the same configuration leaves garbage of its
// own, so one release after it returns both, off the update path, instead
// of two full GCs within a second. Called under updateMu.
func (e *FlagEvaluator) releasePending() {
	if !e.releaseWanted {
		return
	}
	e.releaseWanted = false
	if e.validation != nil && e.validation.takeOverRelease() {
		return
	}
	if e.releases.take() > 0 {
		return
	}
	releaseMemory()
	e.loadReleases.Add(1)
	e.retiredSinceGC = 0 // what earlier updates retired is collected too
}

// releaseClock is when an evaluator last returned garbage to the OS:
// loads (releaseAfterLoad) and the background validation (releaseDue)
// share it, so together they release at most once per releaseInterval.
type releaseClock struct {
	mu   sync.Mutex
	last time.Time
}

// wait is the time until the next release may run (0: now).
func (c *releaseClock) wait() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waitLocked()
}

func (c *releaseClock) waitLocked() time.Duration {
	if c.last.IsZero() {
		return 0
	}
	return max(0, releaseInterval-time.Since(c.last))
}

// take records a release now and returns 0 if one may run, else the time
// until one may.
func (c *releaseClock) take() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.waitLocked(); w > 0 {
		return w
	}
	c.last = time.Now()
	return 0
}

// retiredGCShare is the share of the live heap (in percent) incremental
// updates may retire before one forces a GC cycle (collectRetired).
var retiredGCShare uint64 = 25

// collectRetired runs a GC (runtime.GC, without returning memory to the OS)
// once incremental updates (#330) have retired, since the last GC it
// forced, images and instances of retiredGCShare percent of the live heap,
// unless WithoutMemoryRelease. An incremental update takes milliseconds
// where a whole load took seconds: back-to-back, the runtime's own cycles
// fell mid-update, with two or three generations alive, and set the heap
// goal from that, so the process peak rose by half (20,000 flags, 7 syncs:
// 719 -> 946 MiB). A GC right after the old generation is retired finds
// it unreachable. Its cost grows with the live heap, and so does the
// memory retired before the next one: a host with a large heap of its own
// forces one only every many updates, so the GC work stays in proportion
// to what the updates retire. With 25%, a small process forces one about
// every update (20,000 flags, 7 syncs: peak 714 MiB, 720 before #330), a
// host with 2 GiB live forces one in 7 updates at 20,000 flags and none at
// 1,000, and its peak stays at or below what whole loads gave. Called
// under updateMu.
func (e *FlagEvaluator) collectRetired(retired uint64) {
	if e.noMemoryRelease {
		return
	}
	e.retiredSinceGC += retired
	if e.retiredSinceGC*100 < liveHeap()*retiredGCShare {
		return
	}
	runtime.GC()
	e.forcedGCs.Add(1)
	e.retiredSinceGC = 0
}

// liveHeap is the heap the last GC cycle marked live (read without
// stopping the world, unlike runtime.ReadMemStats).
func liveHeap() uint64 {
	sample := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return sample[0].Value.Uint64()
}

// pageLimit is the most pages an incremental load from cur to count flags
// may leave (0 when it must load whole). WASM memory never shrinks, so a
// load that removes flags keeps the copy's size: below 3/4 of the last
// whole load's flag count the update loads whole, and otherwise the limit
// is that load's image, scaled up above the loader image (which every
// load starts from) for flags added since. A generation so holds at most
// the image of a whole load of 4/3 of its flags.
func (e *FlagEvaluator) pageLimit(cur *cacheSnapshot, count int) uint32 {
	if 4*count < 3*cur.wholeFlags {
		return 0
	}
	var base uint32
	if e.loader != nil {
		base = e.loader.pages
	}
	if count <= cur.wholeFlags || cur.wholeFlags <= 0 || cur.wholePages <= base {
		return cur.wholePages
	}
	per := float64(cur.wholePages-base) / float64(cur.wholeFlags)
	return base + uint32(math.Ceil(per*float64(count)))
}

// mergeLoad builds the next generation's caches from cur and an
// incremental load: cur's flags not at the Stale indices, in their order,
// and the loaded flags at their At indices.
func mergeLoad(cur *cacheSnapshot, r *loadResponse) (*cacheSnapshot, error) {
	n, count := len(cur.binTable), r.Count
	tokens := r.records
	if len(r.At) != len(r.Flags) || len(tokens) != len(reuseToken{})*len(r.Flags) || count != n-len(r.Stale)+len(r.Flags) {
		return nil, fmt.Errorf("load_flags_since: inconsistent incremental response")
	}
	keys := make([]string, n)
	for k, i := range cur.flagIndex {
		keys[i] = k
	}
	snap := &cacheSnapshot{
		preEvaluated:   maps.Clone(cur.preEvaluated),
		requiredCtxKey: maps.Clone(cur.requiredCtxKey),
		flagIndex:      make(map[string]uint32, count),
		binTable:       make([]*binaryFlag, count),
		hashes:         maps.Clone(cur.hashes),
		tokens:         make([]byte, len(reuseToken{})*count),
		notFoundMeta:   cur.notFoundMeta,
		notFound:       cur.notFound,
		loaded:         true,
	}
	stale := make([]bool, n)
	for _, i := range r.Stale {
		if int(i) >= n || stale[i] {
			return nil, fmt.Errorf("load_flags_since: stale index %d of %d", i, n)
		}
		stale[i] = true
		delete(snap.preEvaluated, keys[i])
		delete(snap.requiredCtxKey, keys[i])
		delete(snap.hashes, keys[i])
	}
	const rec = len(reuseToken{})
	plans := planCache{}
	for j := range r.Flags {
		f := &r.Flags[j]
		i := r.At[j]
		if int(i) >= count || snap.binTable[i] != nil {
			return nil, fmt.Errorf("load_flags_since: index %d of %d", i, count)
		}
		bin, err := binaryFlagFromPairs(f.Variants, f.FlagMetadata)
		if err != nil {
			return nil, fmt.Errorf("flag %q: %w", f.Key, err)
		}
		snap.binTable[i] = bin
		copy(snap.tokens[int(i)*rec:], tokens[j*rec:(j+1)*rec])
		snap.flagIndex[f.Key] = i
		snap.hashes[f.Key] = f.Hash
		if f.PreEvaluated != nil {
			snap.preEvaluated[f.Key] = newSharedResult(&f.PreEvaluated.EvaluationResult)
		}
		if f.RequiredContextKeys != nil {
			snap.requiredCtxKey[f.Key] = plans.planFor(f.RequiredContextKeys)
		}
	}
	slot := 0
	for i := 0; i < n; i++ {
		if stale[i] {
			continue
		}
		for slot < count && snap.binTable[slot] != nil {
			slot++
		}
		if slot == count {
			return nil, fmt.Errorf("load_flags_since: more kept flags than indices")
		}
		snap.binTable[slot] = cur.binTable[i]
		copy(snap.tokens[slot*rec:], cur.tokens[i*rec:(i+1)*rec])
		snap.flagIndex[keys[i]] = uint32(slot)
		slot++
	}
	if len(snap.flagIndex) != count || len(snap.hashes) != count {
		return nil, fmt.Errorf("load_flags_since: inconsistent incremental response")
	}
	return snap, nil
}

// loaderImage returns the image UpdateState loaders (and large
// PrepareFlags calls) are spawned from (the caller holds updateMu): a
// set-up instance that has loaded an empty configuration, so a loader
// starts with the module's one-time set-up done. Made on the first call
// from the setup image; until a configuration is loaded that is the current
// generation's image. The evaluator module does not validate (#348): the
// schema is compiled in the validator image instead (validatorImage).
func (e *FlagEvaluator) loaderImage() (*image, error) {
	if e.loader != nil {
		return e.loader, nil
	}
	inst, err := e.spawnFrom(e.cache.Load().image)
	if err != nil {
		return nil, err
	}
	defer evaluatorSource{e}.retire(inst)
	var img *image
	err = loaderStep(inst, func() error {
		res, err := loadInstance(e.ctx, inst, []byte(`{"flags":{}}`))
		if err != nil {
			return err
		}
		if !res.Success {
			return fmt.Errorf("failed to prepare the loader image: %s", res.Error)
		}
		img, err = takeImage(inst, e.initialMem)
		return err
	})
	if err != nil {
		return nil, err
	}
	e.loader = img
	return img, nil
}

// changedFlags lists the flags added, removed or with a different definition
// hash from old to hashes, sorted; every flag when old is nil (the first
// configuration).
func changedFlags(old, hashes map[string]string) []string {
	changed := []string{}
	for k, h := range hashes {
		if prev, ok := old[k]; !ok || prev != h {
			changed = append(changed, k)
		}
	}
	for k := range old {
		if _, ok := hashes[k]; !ok {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	return changed
}

// loadInstance loads a whole configuration on a single WASM instance.
func loadInstance(ctx context.Context, inst *wasmInstance, configBytes []byte) (*loadResponse, error) {
	return loadInstanceSince(ctx, inst, configBytes, nil)
}

// loadInstanceSince calls load_flags_since on a single WASM instance with
// the reuse token records of the flags it holds (none: a whole load).
// loadPossible asks an instance spawned from img (and dropped) whether
// load_flags_since with known, in an instance holding their flags, would
// load rather than refuse at once (#330).
func (e *FlagEvaluator) loadPossible(img *image, configBytes, known []byte) (bool, error) {
	inst, err := e.spawnFrom(img)
	if err != nil {
		return false, err
	}
	defer evaluatorSource{e}.retire(inst)
	var possible bool
	err = loaderStep(inst, func() (err error) {
		possible, err = loadPossibleIn(e.ctx, inst, configBytes, known)
		return err
	})
	return possible, err
}

// loadPossibleIn asks inst whether load_flags_since with known would load.
func loadPossibleIn(ctx context.Context, inst *wasmInstance, configBytes, known []byte) (bool, error) {
	configPtr, configLen, err := inst.write(ctx, configBytes)
	if err != nil {
		return false, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	knownPtr, knownLen, err := inst.write(ctx, known)
	if err != nil {
		return false, fmt.Errorf("failed to write reuse tokens to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(knownPtr), uint64(knownLen))
	results, err := inst.possibleFn.Call(ctx, uint64(configPtr), uint64(configLen), uint64(knownPtr), uint64(knownLen))
	if err != nil {
		inst.trapped = true
		return false, fmt.Errorf("load_flags_since_possible call failed: %w", err)
	}
	return uint32(results[0]) == 1, nil
}

func loadInstanceSince(ctx context.Context, inst *wasmInstance, configBytes, known []byte) (*loadResponse, error) {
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

	results, err := inst.loadFlagsFn.Call(ctx, uint64(configPtr), uint64(configLen), uint64(knownPtr), uint64(knownLen))
	if err != nil {
		inst.trapped = true
		return nil, fmt.Errorf("load_flags call failed: %w", err)
	}

	resultPtr, resultLen := unpackPtrLen(results[0])
	resultBytes, err := readFromWasm(inst.module, resultPtr, resultLen)
	if err != nil {
		return nil, fmt.Errorf("failed to read load_flags result: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(resultPtr), uint64(resultLen))

	var result loadResponse
	if err := json.Unmarshal(resultBytes, &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal load_flags result: %w", err)
	}
	if err := result.resolveKeyRefs(); err != nil {
		return nil, err
	}
	// The reuse tokens and the reduced configuration come apart from the
	// response; taken (and freed in the instance) before the instance is
	// snapshotted, in every validation mode, so no image holds them.
	if result.Success {
		if result.records, err = takeOut(ctx, inst, inst.takeTokensFn, "take_load_tokens"); err != nil {
			return nil, err
		}
		if result.reduced, err = takeOut(ctx, inst, inst.takeReducedFn, "take_load_reduced"); err != nil {
			return nil, err
		}
	}
	return &result, nil
}

// takeOut calls fn, an export that hands over bytes the last load or
// prepare left (take_load_tokens, take_load_reduced) as a packed pointer
// and length, and returns a copy of them (nil when there are none), freed
// in the instance.
func takeOut(ctx context.Context, inst *wasmInstance, fn api.Function, name string) ([]byte, error) {
	results, err := fn.Call(ctx)
	if err != nil {
		inst.trapped = true
		return nil, fmt.Errorf("%s call failed: %w", name, err)
	}
	ptr, n := unpackPtrLen(results[0])
	if n == 0 {
		return nil, nil
	}
	b, err := readFromWasm(inst.module, ptr, n)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s result: %w", name, err)
	}
	inst.deallocFn.Call(ctx, uint64(ptr), uint64(n))
	return b, nil
}

// sharedResult describes what of a result belongs to the snapshot, shared by
// all evaluations and never handed out. For a static or disabled flag it is
// the cached result itself (res). For FLAG_NOT_FOUND (cacheSnapshot.notFound)
// res is unused: the result is built per call and only its FlagMetadata is
// the snapshot's.
type sharedResult struct {
	res       EvaluationResult
	copyValue bool // Value is an object or array
	deepMeta  bool // FlagMetadata has an object or array value
}

// own returns res as a result the caller may modify: a new result when res
// is the cached one, an object or array value deep-copied, and a copy of
// the metadata. Primitive values (the common case) need no copy.
func (s *sharedResult) own(res *EvaluationResult) *EvaluationResult {
	if res == &s.res {
		res = new(EvaluationResult)
		*res = s.res
	}
	if s.copyValue {
		res.Value = deepCopyJSON(res.Value)
	}
	res.FlagMetadata = copyMetadata(res.FlagMetadata, s.deepMeta)
	return res
}

// isContainer reports whether a JSON value is an object or array: one a
// caller could modify in place.
func isContainer(v interface{}) bool {
	switch v.(type) {
	case map[string]interface{}, []interface{}:
		return true
	}
	return false
}

// hasContainer reports whether a metadata map has an object or array value.
// Metadata values are primitives in a valid configuration; permissive
// validation lets nested ones through.
func hasContainer(md map[string]interface{}) bool {
	for _, v := range md {
		if isContainer(v) {
			return true
		}
	}
	return false
}

// copyMetadata returns a copy of a metadata map (nil for nil): shallow when
// its values are primitives, deep when it has nested ones (hasContainer).
func copyMetadata(md map[string]interface{}, deep bool) map[string]interface{} {
	if md == nil {
		return nil
	}
	if deep {
		return deepCopyJSON(md).(map[string]interface{})
	}
	return maps.Clone(md)
}

// newSharedResult is the shared form of a pre-evaluated result of the
// module's output (its reason made public); it takes r's value and metadata
// as copies.
func newSharedResult(r *EvaluationResult) *sharedResult {
	r.Reason = publicReason(r.Reason)
	p := &sharedResult{res: *r, copyValue: isContainer(r.Value), deepMeta: hasContainer(r.FlagMetadata)}
	if p.copyValue {
		p.res.Value = deepCopyJSON(r.Value)
	}
	p.res.FlagMetadata = copyMetadata(r.FlagMetadata, p.deepMeta)
	return p
}

// contextPlanFor is the context plan of a flag's required context keys as
// the module lists them: deduplicated, without $flagd (the module's own; it
// never lists it).
func contextPlanFor(keys []string) *contextPlan {
	forward := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if k == "$flagd" || seen[k] {
			continue
		}
		seen[k] = true
		forward = append(forward, k)
	}
	return newContextPlan(forward)
}

// buildCacheSnapshot constructs a cacheSnapshot from the module's update
// output (stateful or compile-cache mode).
func buildCacheSnapshot(result *updateResponse) *cacheSnapshot {
	snap := &cacheSnapshot{
		preEvaluated:   make(map[string]*sharedResult),
		requiredCtxKey: make(map[string]*contextPlan),
		flagIndex:      make(map[string]uint32),
		loaded:         true,
	}

	if result.PreEvaluated != nil {
		snap.preEvaluated = make(map[string]*sharedResult, len(result.PreEvaluated))
		for key, pr := range result.PreEvaluated {
			snap.preEvaluated[key] = newSharedResult(&pr.EvaluationResult)
		}
	}

	if result.RequiredContextKeys != nil {
		keyCache := make(map[string]*contextPlan, len(result.RequiredContextKeys))
		plans := planCache{}
		for flagKey, keys := range result.RequiredContextKeys {
			keyCache[flagKey] = plans.planFor(keys)
		}
		snap.requiredCtxKey = keyCache
	}

	if result.FlagIndices != nil {
		snap.flagIndex = maps.Clone(result.FlagIndices)
	}

	// The flag-set metadata without $ keys: what FlagSetMetadata returns,
	// and what FLAG_NOT_FOUND carries, as in the core (nil when empty).
	for k, v := range result.FlagSetMetadata {
		if len(k) > 0 && k[0] == '$' {
			continue
		}
		if snap.notFoundMeta == nil {
			snap.notFoundMeta = map[string]interface{}{}
		}
		snap.notFoundMeta[k] = v
	}
	if snap.notFoundMeta != nil {
		snap.notFound = &sharedResult{deepMeta: hasContainer(snap.notFoundMeta)}
	}

	return snap
}

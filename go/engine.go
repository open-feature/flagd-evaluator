package evaluator

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

// wasmEngine is a wazero runtime with the module compiled in it. With a
// compilation cache the machine code lives in the cache, shared with every
// engine on the same cache; the runtime holds the decoded modules (~4.5 MB
// for the evaluator module) and the instances created in it.
//
// Evaluators on the shared cache all use one engine, the shared engine
// (#326): never closed, so an evaluator closes only the instances it
// created (see ownedModules). Evaluators on a caller's cache, or without a
// cache, own their engine and close it with the evaluator.
type wasmEngine struct {
	rt       wazero.Runtime
	compiled wazero.CompiledModule
	state    *cacheState // the cache's state; nil without a cache
	// cache is the compilation cache the runtime uses (nil: none), and
	// valState its state for the validator module.
	cache    wazero.CompilationCache
	valState *cacheState
	// val is the validator module (#348), compiled in rt on first use.
	val validatorModule
	// callerCache is set for an engine on a WithCompilationCache cache: when
	// it stops working (closed by its owner), the evaluator moves to the
	// shared cache.
	callerCache bool
	// shared marks the shared engine (see sharedEngine): close leaves it
	// open.
	shared bool
}

// cacheState is what the package knows about one compilation cache.
type cacheState struct {
	// mu serializes compilations while the cache may be cold: wazero checks
	// the cache before compiling without a lock, so evaluators created at
	// once would each compile the module.
	mu sync.Mutex
	// refs counts the live engines holding a reference to the module in
	// the cache. wazero refcounts compiled modules: while refs > 0 the
	// module is in the cache and compiling it is a hit, so no lock is taken.
	refs atomic.Int64
	// cold counts compilations started with no live reference (tests).
	cold atomic.Int64
}

// cacheKey is one module in one compilation cache: the evaluator module or
// the validator module.
type cacheKey struct {
	cache     wazero.CompilationCache
	validator bool
}

var (
	cacheStatesMu sync.Mutex
	cacheStates   = map[cacheKey]*cacheState{}
)

// stateOf returns the state of the evaluator module in cache c. Entries are
// not removed: two small structs per distinct cache a process ever passes in.
func stateOf(c wazero.CompilationCache) *cacheState { return moduleState(cacheKey{cache: c}) }

// validatorStateOf returns the state of the validator module in cache c.
func validatorStateOf(c wazero.CompilationCache) *cacheState {
	return moduleState(cacheKey{cache: c, validator: true})
}

func moduleState(k cacheKey) *cacheState {
	cacheStatesMu.Lock()
	defer cacheStatesMu.Unlock()
	st, ok := cacheStates[k]
	if !ok {
		st = &cacheState{}
		cacheStates[k] = st
	}
	return st
}

// sharedCache is the process-wide in-memory compilation cache of evaluators
// without a cache option. It is never closed.
var sharedCache = sync.OnceValue(wazero.NewCompilationCache)

// The shared engine (#326): one runtime on the shared cache, with the
// evaluator module compiled in it once and the validator module on first
// use (see validatorModule). Every evaluator without a cache option creates
// its instances in it. It is kept for the life of the process, which also
// keeps the machine code (about 16 MB) in the cache. A failed compilation
// is not kept: the next caller tries again.
var (
	sharedEngineMu  sync.Mutex
	sharedEngineVal atomic.Pointer[wasmEngine]
	// sharedEngineInfo is the shared engine's compilation, handed to the
	// first sharedEngine caller (sharedEngineClaimed): its evaluator
	// releases the compilation's garbage.
	sharedEngineInfo    compileInfo
	sharedEngineClaimed atomic.Bool
)

// instanceSeq numbers module instances: names are unique in a runtime, and
// the shared engine's runtime holds the instances of every evaluator on it.
var instanceSeq atomic.Uint64

// compileInfo describes a compilation, for the release of its garbage.
type compileInfo struct {
	// cold: the module was not in the cache (or there is no cache), so
	// wazero compiled it, or read it from a caller's on-disk cache. Decided
	// under the cache's lock: a cache hit is never cold, whatever else the
	// process allocates meanwhile.
	cold bool
	// allocs is the bytes the process allocated on the Go heap during the
	// compilation, by every goroutine.
	allocs uint64
}

// garbage reports whether the compilation left enough garbage to return to
// the OS: a cold compilation that allocated more than releaseAfterCompile.
// The allocation check leaves out an on-disk cache hit (~15 MB).
func (c compileInfo) garbage() bool { return c.cold && c.allocs > releaseAfterCompile }

// newEngine compiles the module for an evaluator configured by cfg. A
// caller's cache that fails (I/O error, corrupt entry, closed) is skipped:
// the evaluator uses the shared cache instead, as the cache only saves time.
//
// With withValidator (ValidationStrict) the engine compiles the validator
// module too, on a goroutine started before the evaluator module's
// compilation, so the two compile at once; validatorModule waits for it.
func newEngine(ctx context.Context, cfg *evaluatorConfig, withValidator bool) (*wasmEngine, compileInfo, error) {
	if cfg.noCompilationCache {
		return compileEngine(ctx, nil, nil, withValidator)
	}
	if c := cfg.compilationCache; c != nil {
		en, info, err := compileEngine(ctx, c, stateOf(c), withValidator)
		if err == nil {
			en.callerCache = true
			return en, info, nil
		}
		en, info, sharedErr := sharedEngine(ctx, withValidator)
		if sharedErr != nil {
			return nil, compileInfo{}, fmt.Errorf("compilation cache: %v; shared cache: %w", err, sharedErr)
		}
		return en, info, nil
	}
	return sharedEngine(ctx, withValidator)
}

// sharedEngine returns the shared engine, compiling it on the first call.
// The compileInfo is the compilation's for the first caller (the zero value
// for the others), so its garbage is released once. With withValidator the
// validator module compiles at once (ValidationStrict, see newEngine).
func sharedEngine(_ context.Context, withValidator bool) (*wasmEngine, compileInfo, error) {
	en, err := loadSharedEngine()
	if err != nil {
		return nil, compileInfo{}, err
	}
	if withValidator {
		go en.compileValidatorOnce(context.Background())
	}
	var info compileInfo
	if sharedEngineClaimed.CompareAndSwap(false, true) {
		info = sharedEngineInfo
	}
	return en, info, nil
}

// loadSharedEngine returns the shared engine, compiling it on the first
// call; concurrent first callers wait for that compilation.
func loadSharedEngine() (*wasmEngine, error) {
	if en := sharedEngineVal.Load(); en != nil {
		return en, nil
	}
	sharedEngineMu.Lock()
	defer sharedEngineMu.Unlock()
	if en := sharedEngineVal.Load(); en != nil {
		return en, nil
	}
	// Not the caller's context: the engine outlives the caller.
	en, info, err := compileEngine(context.Background(), sharedCache(), stateOf(sharedCache()), false)
	if err != nil {
		return nil, err
	}
	en.shared = true
	sharedEngineInfo = info // before the Store: read after a Load
	sharedEngineVal.Store(en)
	return en, nil
}

// compileEngine creates a runtime on cache (nil: a private engine, freed
// with the runtime) and compiles the evaluator module in it, and with
// withValidator the validator module at the same time (see newEngine).
// While no live engine holds a module in the cache, compilations of it run
// one at a time, so the first compiles and the others hit the cache.
func compileEngine(ctx context.Context, cache wazero.CompilationCache, st *cacheState, withValidator bool) (*wasmEngine, compileInfo, error) {
	rc := wazero.NewRuntimeConfig()
	if cache != nil {
		rc = rc.WithCompilationCache(cache)
	}
	r := wazero.NewRuntimeWithConfig(ctx, rc)
	en := &wasmEngine{rt: r, state: st, cache: cache}
	if cache != nil {
		en.valState = validatorStateOf(cache)
	}
	if withValidator {
		go en.compileValidatorOnce(ctx)
	}
	before := heapAllocs()
	compiled, cold, err := compileLocked(ctx, r, st, wasmBytes)
	if err == nil {
		if err = requireExports(compiled, evaluatorExports); err != nil {
			compiled.Close(ctx)
			if st != nil {
				st.refs.Add(-1)
			}
		}
	}
	if err != nil {
		en.closeValidator(ctx)
		r.Close(ctx)
		return nil, compileInfo{}, fmt.Errorf("failed to compile flagd_evaluator.wasm: %w", err)
	}
	en.compiled = compiled
	return en, compileInfo{cold: cold, allocs: heapAllocs() - before}, nil
}

// evaluatorExports are the evaluator module's exports the package calls.
var evaluatorExports = []string{
	"alloc", "dealloc", "load_flags_since", "take_load_tokens", "take_load_reduced", "load_flags_since_possible",
	"evaluate_by_index_bin", "binary_result_message", "prepare_flags_since",
	"eval_cached_bin", "eval_compile_bin", "clear_cache", "forget_cached", "cache_len",
	"eval_cached_batch_bin", "evaluate_by_index_batch_bin",
}

// validatorExports are the validator module's exports the package calls.
var validatorExports = []string{"alloc", "dealloc", "validate_flags"}

// requireExports fails when compiled lacks one of the functions names, an
// exported memory, or imports anything (the package provides no host
// functions).
func requireExports(compiled wazero.CompiledModule, names []string) error {
	fns := compiled.ExportedFunctions()
	var missing []string
	for _, n := range names {
		if _, ok := fns[n]; !ok {
			missing = append(missing, n)
		}
	}
	if len(compiled.ExportedMemories()) == 0 {
		missing = append(missing, "memory")
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required exports: %s", strings.Join(missing, ", "))
	}
	if imports := compiled.ImportedFunctions(); len(imports) > 0 {
		names := make([]string, 0, len(imports))
		for _, f := range imports {
			mod, name, _ := f.Import()
			names = append(names, mod+"."+name)
		}
		return fmt.Errorf("unexpected imports: %s", strings.Join(names, ", "))
	}
	return nil
}

// validatorModule is an engine's validator module (#348): compiled once, on
// first use (ValidationPermissive: the background worker's first job) or
// at once (ValidationStrict: see newEngine); never in ValidationOff.
type validatorModule struct {
	// mu serializes compilations; done is set by the first that succeeds
	// (or by closeValidator). A failed compilation is not kept: the next
	// caller compiles again, as loadSharedEngine does, so one failure does
	// not break validation for the rest of the process on the shared
	// engine.
	mu       sync.Mutex
	done     bool
	compiled wazero.CompiledModule
	info     compileInfo
	err      error       // errEngineClosed after closeValidator
	claimed  atomic.Bool // info was handed out
}

// validatorModule returns the engine's validator module, compiling it on
// the first call; concurrent callers wait for that compilation. The
// compileInfo is the compilation's for the first caller only (the zero
// value for the others), so its garbage is released once.
func (en *wasmEngine) validatorModule(ctx context.Context) (wazero.CompiledModule, compileInfo, error) {
	compiled, err := en.compileValidatorOnce(ctx)
	var info compileInfo
	if err == nil && en.val.claimed.CompareAndSwap(false, true) {
		info = en.val.info
	}
	return compiled, info, err
}

// compileValidatorOnce compiles the validator module unless a compilation
// succeeded already.
func (en *wasmEngine) compileValidatorOnce(ctx context.Context) (wazero.CompiledModule, error) {
	v := &en.val
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.done {
		v.compiled, v.info, v.err = compileValidator(ctx, en.rt, en.valState)
		v.done = v.err == nil
	}
	return v.compiled, v.err
}

// compileValidator compiles the validator module in r, as compileLocked
// does with st, and checks its exports.
func compileValidator(ctx context.Context, r wazero.Runtime, st *cacheState) (wazero.CompiledModule, compileInfo, error) {
	before := heapAllocs()
	compiled, cold, err := compileLocked(ctx, r, st, validatorBytes)
	if err == nil {
		if err = requireExports(compiled, validatorExports); err != nil {
			compiled.Close(ctx)
			if st != nil {
				st.refs.Add(-1)
			}
		}
	}
	if err != nil {
		return nil, compileInfo{}, fmt.Errorf("failed to compile flagd_validator.wasm: %w", err)
	}
	return compiled, compileInfo{cold: cold, allocs: heapAllocs() - before}, nil
}

// closeValidator waits for a validator compilation in flight, prevents a
// later one, and gives back the engine's reference to the validator module.
func (en *wasmEngine) closeValidator(ctx context.Context) {
	v := &en.val
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.compiled != nil {
		v.compiled.Close(ctx)
		if en.valState != nil {
			en.valState.refs.Add(-1)
		}
	}
	v.done, v.compiled, v.err = true, nil, errEngineClosed
}

// releaseAfterCompile is the heap allocation above which a cold compilation
// returns its garbage to the OS (#324). Compiling the module allocates
// ~120 MB on the Go heap, of which ~5 MB stays live (the decoded module).
// The GC that last ran during the compilation leaves a heap goal of up to
// ~160 MB, so an idle process would keep the garbage resident until the
// forced GC two minutes later, and the scavenger returns it slowly after
// that.
const releaseAfterCompile = 32 << 20

// releaseMemory runs a GC of the whole process and returns its free heap to
// the OS (see WithoutMemoryRelease). Replaced in tests.
var releaseMemory = debug.FreeOSMemory

// heapAllocs is the bytes allocated on the Go heap since the process started,
// by every goroutine.
func heapAllocs() uint64 {
	s := [1]metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s[:])
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return s[0].Value.Uint64()
}

// compileLocked compiles the module, under st's lock while the cache may be
// cold, and counts the reference on success. cold reports a compilation
// with no live reference in the cache (or without a cache).
func compileLocked(ctx context.Context, r wazero.Runtime, st *cacheState, bin []byte) (compiled wazero.CompiledModule, cold bool, err error) {
	cold = st == nil // a private engine always compiles
	if st != nil && st.refs.Load() == 0 {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.refs.Load() == 0 {
			st.cold.Add(1)
			cold = true
		}
	}
	compiled, err = compileSafely(ctx, r, bin)
	if err == nil && st != nil {
		st.refs.Add(1) // before the deferred unlock: waiters then hit the cache
	}
	return compiled, cold, err
}

// compileSafely is Runtime.CompileModule with a panic turned into an error:
// wazero panics compiling into a cache its owner has closed.
func compileSafely(ctx context.Context, r wazero.Runtime, bin []byte) (compiled wazero.CompiledModule, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("compilation cache unusable (closed?): %v", p)
		}
	}()
	return r.CompileModule(ctx, bin)
}

// instantiate creates an evaluator module instance named name, owned by
// owner, with a panic turned into an error.
func (en *wasmEngine) instantiate(ctx context.Context, owner *ownedModules, name string) (api.Module, error) {
	return en.instantiateCompiled(ctx, owner, en.compiled, name)
}

// instantiateCompiled creates an instance of compiled named name, owned by
// owner (see ownedModules), with a panic turned into an error. It fails
// with errEngineClosed once owner is closed.
func (en *wasmEngine) instantiateCompiled(ctx context.Context, owner *ownedModules, compiled wazero.CompiledModule, name string) (mod api.Module, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("WASM panic: %v", p)
		}
	}()
	o := &ownedModule{owner: owner}
	ctx = experimental.WithCloseNotifier(ctx, o)
	mod, err = en.rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName(name))
	if err != nil {
		return nil, err
	}
	if !owner.add(o, mod) {
		mod.Close(ctx)
		return nil, errEngineClosed
	}
	return mod, nil
}

// ownedModules are the module instances one evaluator created and has not
// closed yet (#326): on the shared engine, Close closes these, not the
// runtime, which holds the instances of other evaluators too. Every
// instance registers a close notifier, so whoever closes it (the pool,
// a failed spawn, Close) takes it out of the set.
type ownedModules struct {
	mu     sync.Mutex
	closed bool
	set    map[*ownedModule]api.Module
}

// ownedModule is one entry of ownedModules, and the instance's close
// notifier.
type ownedModule struct{ owner *ownedModules }

// CloseNotify takes the closed instance out of its owner's set.
func (o *ownedModule) CloseNotify(context.Context, uint32) {
	o.owner.mu.Lock()
	delete(o.owner.set, o)
	o.owner.mu.Unlock()
}

// add registers an instance; false once the set is closed (the caller then
// closes the instance).
func (m *ownedModules) add(o *ownedModule, mod api.Module) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return false
	}
	if m.set == nil {
		m.set = map[*ownedModule]api.Module{}
	}
	m.set[o] = mod
	return true
}

// closeAll closes the set and every instance in it. An evaluation running
// on one fails as it did when Close closed the runtime: Runtime.Close
// closes each instance the same way.
func (m *ownedModules) closeAll(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	mods := m.set
	m.set = nil
	m.mu.Unlock()
	// Outside the lock: each Close calls CloseNotify.
	for _, mod := range mods {
		mod.Close(ctx)
	}
}

// isClosed reports whether closeAll ran (tests).
func (m *ownedModules) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// len is the number of instances in the set (tests).
func (m *ownedModules) len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.set)
}

// close closes the runtime with its instances and gives back the engine's
// reference to the module in the cache: wazero drops the module from the
// cache with its last reference. The shared engine stays open: it is the
// cache's pin, used by every evaluator on the shared cache.
func (en *wasmEngine) close(ctx context.Context) error {
	if en.shared {
		return nil
	}
	en.closeValidator(ctx)
	err := en.rt.Close(ctx)
	if cerr := en.compiled.Close(ctx); err == nil {
		err = cerr
	}
	if en.state != nil {
		en.state.refs.Add(-1)
	}
	return err
}

// errEngineClosed is returned by replaceEngine after Close.
var errEngineClosed = errors.New(errClosedMessage)

// replaceEngine moves the evaluator from old, an engine on a caller's cache
// that stopped working, to the shared cache. Instances of old keep running;
// old is closed with the evaluator. It returns the current engine if
// another caller replaced old already.
func (e *FlagEvaluator) replaceEngine(old *wasmEngine) (*wasmEngine, error) {
	e.engineMu.Lock()
	defer e.engineMu.Unlock()
	if e.enginesClosed {
		return nil, errEngineClosed
	}
	if cur := e.engine.Load(); cur != old {
		return cur, nil
	}
	// The new engine compiles the validator module on first use.
	en, compiled, err := sharedEngine(e.ctx, false)
	if err != nil {
		return nil, err
	}
	if compiled.garbage() && !e.noMemoryRelease {
		releaseMemory() // evaluations don't take engineMu
	}
	e.engine.Store(en)
	e.oldEngines = append(e.oldEngines, old)
	return en, nil
}

// closeEngines closes the current and replaced engines (Close).
func (e *FlagEvaluator) closeEngines() error {
	e.engineMu.Lock()
	defer e.engineMu.Unlock()
	e.enginesClosed = true
	e.modules.closeAll(e.ctx)
	err := e.engine.Load().close(e.ctx)
	for _, old := range e.oldEngines {
		old.close(e.ctx)
	}
	e.oldEngines = nil
	return err
}

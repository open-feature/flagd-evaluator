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
)

// wasmEngine is a wazero runtime with the module compiled in it. With a
// compilation cache the machine code lives in the cache, shared with every
// engine on the same cache; the runtime holds only its module instances.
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

// pinShared compiles the module into the shared cache once and keeps that
// engine for the life of the process: its reference keeps the machine code
// (about 16 MB) in the cache after the last evaluator is closed, so every
// later evaluator is a cache hit. Concurrent first callers wait for the one
// compilation.
var pinShared = sync.OnceValues(func() (compileInfo, error) {
	_, info, err := compileEngine(context.Background(), sharedCache(), stateOf(sharedCache()), false)
	return info, err
})

// pinSharedValidator is pinShared for the validator module (#348): its
// first caller compiles it into the shared cache, in a runtime kept for the
// life of the process, so every later engine on the shared cache hits it.
var pinSharedValidator = sync.OnceValues(func() (compileInfo, error) {
	ctx := context.Background()
	r := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(sharedCache()))
	_, info, err := compileValidator(ctx, r, validatorStateOf(sharedCache()))
	if err != nil {
		r.Close(ctx)
	}
	return info, err
})

// validatorPinClaimed is pinClaimed for pinSharedValidator.
var validatorPinClaimed atomic.Bool

// pinClaimed is set by the first sharedEngine caller after the pin's
// compilation: that caller's evaluator answers for the pin's garbage (see
// compileInfo), so a cold pin is reported once.
var pinClaimed atomic.Bool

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

// sharedEngine compiles the module through the shared cache. Its compileInfo
// is the pin's for the first caller after a cold pin, so that caller
// releases the pin's garbage.
func sharedEngine(ctx context.Context, withValidator bool) (*wasmEngine, compileInfo, error) {
	if withValidator {
		// The validator's pin compiles while the evaluator's does.
		go pinSharedValidator()
	}
	// A failed pin is not fatal: the compilation below runs under the
	// cache's lock and reports the error again if it persists.
	pin, pinErr := pinShared()
	en, info, err := compileEngine(ctx, sharedCache(), stateOf(sharedCache()), withValidator)
	if err == nil && pinErr == nil && pin.cold && pinClaimed.CompareAndSwap(false, true) {
		info.cold = true
		info.allocs += pin.allocs
	}
	return en, info, err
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
	"alloc", "dealloc", "load_flags_since", "take_load_tokens", "load_flags_since_possible",
	"evaluate_by_index_bin", "binary_result_message", "prepare_flags_since",
	"eval_cached_bin", "eval_compile_bin", "clear_cache", "forget_cached", "cache_len",
	"eval_cached_batch_bin", "evaluate_by_index_batch_bin",
}

// validatorExports are the validator module's exports the package calls.
var validatorExports = []string{"alloc", "dealloc", "validate_flags", "validate_flags_since"}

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
	once     sync.Once
	started  atomic.Bool // the compilation started (tests)
	compiled wazero.CompiledModule
	info     compileInfo
	err      error
	claimed  atomic.Bool // info was handed out
}

// validatorModule returns the engine's validator module, compiling it on
// the first call; concurrent callers wait for that compilation. The
// compileInfo is the compilation's for the first caller only (the zero
// value for the others), so its garbage is released once.
func (en *wasmEngine) validatorModule(ctx context.Context) (wazero.CompiledModule, compileInfo, error) {
	en.compileValidatorOnce(ctx)
	v := &en.val
	var info compileInfo
	if v.err == nil && v.claimed.CompareAndSwap(false, true) {
		info = v.info
	}
	return v.compiled, info, v.err
}

// compileValidatorOnce compiles the validator module on its first call.
func (en *wasmEngine) compileValidatorOnce(ctx context.Context) {
	v := &en.val
	v.once.Do(func() {
		v.started.Store(true)
		var pin compileInfo
		var pinErr error = errors.New("no pin")
		if en.cache != nil && en.cache == sharedCache() {
			// A failed pin is not fatal, as in sharedEngine.
			pin, pinErr = pinSharedValidator()
		}
		v.compiled, v.info, v.err = compileValidator(ctx, en.rt, en.valState)
		if v.err == nil && pinErr == nil && pin.cold && validatorPinClaimed.CompareAndSwap(false, true) {
			v.info.cold = true
			v.info.allocs += pin.allocs
		}
	})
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
	en.val.once.Do(func() { en.val.err = errEngineClosed })
	if en.val.compiled != nil {
		en.val.compiled.Close(ctx)
		if en.valState != nil {
			en.valState.refs.Add(-1)
		}
	}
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

// instantiate creates an evaluator module instance named name, with a panic
// turned into an error.
func (en *wasmEngine) instantiate(ctx context.Context, name string) (api.Module, error) {
	return en.instantiateCompiled(ctx, en.compiled, name)
}

// instantiateCompiled creates an instance of compiled named name, with a
// panic turned into an error.
func (en *wasmEngine) instantiateCompiled(ctx context.Context, compiled wazero.CompiledModule, name string) (mod api.Module, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("WASM panic: %v", p)
		}
	}()
	return en.rt.InstantiateModule(ctx, compiled, wazero.NewModuleConfig().WithName(name))
}

// close closes the runtime with its instances and gives back the engine's
// reference to the module in the cache: wazero drops the module from the
// cache with its last reference (the shared cache keeps one, see pinShared).
func (en *wasmEngine) close(ctx context.Context) error {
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
	err := e.engine.Load().close(e.ctx)
	for _, old := range e.oldEngines {
		old.close(e.ctx)
	}
	e.oldEngines = nil
	return err
}

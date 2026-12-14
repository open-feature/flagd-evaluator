package evaluator

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"runtime/metrics"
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

var (
	cacheStatesMu sync.Mutex
	cacheStates   = map[wazero.CompilationCache]*cacheState{}
)

// stateOf returns the state of cache c. Entries are not removed: one small
// struct per distinct cache a process ever passes in.
func stateOf(c wazero.CompilationCache) *cacheState {
	cacheStatesMu.Lock()
	defer cacheStatesMu.Unlock()
	st, ok := cacheStates[c]
	if !ok {
		st = &cacheState{}
		cacheStates[c] = st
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
var pinShared = sync.OnceValue(func() error {
	_, err := compileEngine(context.Background(), sharedCache(), stateOf(sharedCache()))
	return err
})

// newEngine compiles the module for an evaluator configured by cfg. A
// caller's cache that fails (I/O error, corrupt entry, closed) is skipped:
// the evaluator uses the shared cache instead, as the cache only saves time.
func newEngine(ctx context.Context, cfg *evaluatorConfig) (*wasmEngine, error) {
	if cfg.noCompilationCache {
		return compileEngine(ctx, nil, nil)
	}
	if c := cfg.compilationCache; c != nil {
		en, err := compileEngine(ctx, c, stateOf(c))
		if err == nil {
			en.callerCache = true
			return en, nil
		}
		en, sharedErr := sharedEngine(ctx)
		if sharedErr != nil {
			return nil, fmt.Errorf("compilation cache: %v; shared cache: %w", err, sharedErr)
		}
		return en, nil
	}
	return sharedEngine(ctx)
}

// sharedEngine compiles the module through the shared cache.
func sharedEngine(ctx context.Context) (*wasmEngine, error) {
	// A failed pin is not fatal: the compilation below runs under the
	// cache's lock and reports the error again if it persists.
	_ = pinShared()
	return compileEngine(ctx, sharedCache(), stateOf(sharedCache()))
}

// compileEngine creates a runtime on cache (nil: a private engine, freed
// with the runtime) and compiles the module in it. While no live engine
// holds the module in the cache, compilations into it run one at a time, so
// the first compiles and the others hit the cache.
func compileEngine(ctx context.Context, cache wazero.CompilationCache, st *cacheState) (*wasmEngine, error) {
	rc := wazero.NewRuntimeConfig()
	if cache != nil {
		rc = rc.WithCompilationCache(cache)
	}
	r := wazero.NewRuntimeWithConfig(ctx, rc)
	before := heapAllocs()
	compiled, err := compileLocked(ctx, r, st)
	if err != nil {
		r.Close(ctx)
		return nil, fmt.Errorf("failed to compile WASM module: %w", err)
	}
	if heapAllocs()-before > releaseAfterCompile {
		releaseMemory()
	}
	return &wasmEngine{rt: r, compiled: compiled, state: st}, nil
}

// releaseAfterCompile is the heap allocation above which a compilation
// returns its garbage to the OS right away (#324). Compiling the module
// allocates ~120 MB on the Go heap, of which ~5 MB stays live (the decoded
// module); a cache hit allocates ~5 MB. The GC that last ran during the
// compilation leaves a heap goal of up to ~160 MB, so an idle process would
// keep the garbage resident until the forced GC two minutes later, and the
// scavenger returns it slowly after that.
const releaseAfterCompile = 32 << 20

// releaseMemory runs a GC and returns the free heap to the OS: once per cold
// compilation, a few milliseconds on a compilation of about a second.
// Replaced in tests.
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
// cold, and counts the reference on success.
func compileLocked(ctx context.Context, r wazero.Runtime, st *cacheState) (wazero.CompiledModule, error) {
	if st != nil && st.refs.Load() == 0 {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.refs.Load() == 0 {
			st.cold.Add(1)
		}
	}
	compiled, err := compileSafely(ctx, r)
	if err == nil && st != nil {
		st.refs.Add(1) // before the deferred unlock: waiters then hit the cache
	}
	return compiled, err
}

// compileSafely is Runtime.CompileModule with a panic turned into an error:
// wazero panics compiling into a cache its owner has closed.
func compileSafely(ctx context.Context, r wazero.Runtime) (compiled wazero.CompiledModule, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("compilation cache unusable (closed?): %v", p)
		}
	}()
	return r.CompileModule(ctx, wasmBytes)
}

// instantiate creates a module instance named name, with a panic turned
// into an error.
func (en *wasmEngine) instantiate(ctx context.Context, name string) (mod api.Module, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("WASM panic: %v", p)
		}
	}()
	return en.rt.InstantiateModule(ctx, en.compiled, wazero.NewModuleConfig().WithName(name))
}

// close closes the runtime with its instances and gives back the engine's
// reference to the module in the cache: wazero drops the module from the
// cache with its last reference (the shared cache keeps one, see pinShared).
func (en *wasmEngine) close(ctx context.Context) error {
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
	en, err := sharedEngine(e.ctx)
	if err != nil {
		return nil, err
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

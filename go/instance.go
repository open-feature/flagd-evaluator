package evaluator

import (
	"context"
	"errors"
	"fmt"

	"github.com/tetratelabs/wazero/api"
)

// wasmPageSize is the WebAssembly page size in bytes.
const wasmPageSize = 65536

// recycleFactor: an instance returned with more than recycleFactor times the
// generation's recycle reference (cacheSnapshot.recyclePages) in memory pages
// is retired instead of pooled (WASM memory never shrinks; retiring is the
// only way to give it back).
const recycleFactor = 2

// validationAllowance is the memory an instance may grow by, on top of the
// recycle reference, for a small PrepareFlags' peak (on a pool instance, see
// maxPooledPrepare). It was sized for the flag schema the evaluator module
// compiled before #348 (~27 pages at its peak); the evaluator module no
// longer validates, so it is now slack that keeps such an instance pooled.
const validationAllowance = 2 << 20

// compiledFlagAllowance is the memory an instance may grow by per prepared
// flag (PrepareFlags) in its compile cache before it is recycled. Prepared
// flags are not in the generation's recycle reference (UpdateState's flags
// are: in compile-cache mode it is at least what prepare_flags needed), so
// an instance holding many of them would otherwise be retired, and its
// cache lost, on every return. A compiled flag takes ~1.5 KiB (1,000 simple
// targeting flags grow an instance by ~22 pages); the allowance leaves room
// for larger rules. After a Forget the cache shrinks but the memory does
// not: the instance is then recycled, which gives the memory back.
const compiledFlagAllowance = 4 << 10

// image is the memory snapshot instances of a generation are spawned from:
// the linear memory of an idle instance right after a successful
// load_flags (stateful mode) or after setup (compile-cache mode, and
// stateful mode before the first configuration). UpdateState's loaders are
// spawned from a third kind, the loader image (loaderImage). Validator
// module instances are spawned from the validator image (validatorImage).
//
// It is all the state an instance has between calls. The module's only
// mutable global is __stack_pointer, which is back at its initial value
// whenever no call is running (TestSnapshotGlobals checks both); tables are
// never written.
type image struct {
	mem            []byte // memory up to its last non-zero byte (at least the initial memory)
	pages          uint32 // memory size in pages
	contextBufPtr  uint32 // the instance's pre-allocated context buffer
	contextBufSize uint32
}

// takeImage snapshots an idle instance's memory.
func takeImage(inst *wasmInstance, initialBytes uint32) (*image, error) {
	mem := inst.module.Memory()
	size := mem.Size()
	view, ok := mem.Read(0, size)
	if !ok {
		return nil, fmt.Errorf("failed to read instance memory (%d bytes)", size)
	}
	// A fresh instance's memory is zero past its data segments, which lie
	// in the initial memory: the trailing zeros need no copy.
	n := len(view)
	for n > int(initialBytes) && view[n-1] == 0 {
		n--
	}
	return &image{
		mem:            append([]byte(nil), view[:n]...),
		pages:          size / wasmPageSize,
		contextBufPtr:  inst.contextBufPtr,
		contextBufSize: inst.contextBufSize,
	}, nil
}

// instantiate creates a module instance and binds its exports.
func (e *FlagEvaluator) instantiate() (*wasmInstance, error) {
	return e.instantiateReserved(reservation{})
}

// instantiateReserved is instantiate with memory reserved for the instance
// (see loaderMemory; none: wazero's own growth).
func (e *FlagEvaluator) instantiateReserved(reserve reservation) (*wasmInstance, error) {
	name := fmt.Sprintf("flagd_evaluator_%d", instanceSeq.Add(1))
	ctx := withLoaderMemory(e.ctx, reserve, e.loaderStats)
	en := e.engine.Load()
	mod, err := en.instantiate(ctx, e.modules, name)
	if err != nil && en.callerCache {
		// The caller's cache stopped working (its owner closed it): move to
		// the shared cache, so updates and pool growth keep working.
		if cur, rerr := e.replaceEngine(en); rerr == nil {
			mod, err = cur.instantiate(ctx, e.modules, name)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate module %q: %w", name, err)
	}
	inst := &wasmInstance{
		module:           mod,
		allocFn:          mod.ExportedFunction("alloc"),
		deallocFn:        mod.ExportedFunction("dealloc"),
		loadFlagsFn:      mod.ExportedFunction("load_flags_since"),
		takeTokensFn:     mod.ExportedFunction("take_load_tokens"),
		takeReducedFn:    mod.ExportedFunction("take_load_reduced"),
		possibleFn:       mod.ExportedFunction("load_flags_since_possible"),
		evalByIndexBinFn: mod.ExportedFunction("evaluate_by_index_bin"),
		binMessageFn:     mod.ExportedFunction("binary_result_message"),
		// The compile cache: UpdateState in compile-cache mode, and prepared
		// flags (PrepareFlags) in both modes.
		prepareFn:        mod.ExportedFunction("prepare_flags_since"),
		evalCachedBinFn:  mod.ExportedFunction("eval_cached_bin"),
		evalCompileBinFn: mod.ExportedFunction("eval_compile_bin"),
		clearCacheFn:     mod.ExportedFunction("clear_cache"),
		forgetCachedFn:   mod.ExportedFunction("forget_cached"),
		cacheLenFn:       mod.ExportedFunction("cache_len"),
		// Batch evaluation (EvaluateAll, EvaluatePreparedFlags).
		evalCachedBatchFn: mod.ExportedFunction("eval_cached_batch_bin"),
		evalIndexBatchFn:  mod.ExportedFunction("evaluate_by_index_batch_bin"),
		// Its cache is empty: nothing of the forget log applies to it.
		forgotEpoch: e.forgets.epoch.Load(),
	}
	// cache_bytes (#344) only with a byte budget: a module built before it
	// still works without one.
	if e.compileCacheBytes > 0 {
		if inst.cacheBytesFn = mod.ExportedFunction("cache_bytes"); inst.cacheBytesFn == nil {
			mod.Close(e.ctx)
			return nil, errNoCacheBytes
		}
	}
	return inst, nil
}

// setupInstance creates the first instance: it allocates the context
// buffer. Every later instance is spawned from its image.
func (e *FlagEvaluator) setupInstance() (*wasmInstance, error) {
	inst, err := e.instantiate()
	if err != nil {
		return nil, err
	}
	results, err := inst.allocFn.Call(e.ctx, contextBufSize)
	if err != nil {
		inst.module.Close(e.ctx)
		return nil, fmt.Errorf("failed to allocate context buffer: %w", err)
	}
	inst.contextBufPtr, inst.contextBufSize = uint32(results[0]), contextBufSize
	return inst, nil
}

// instantiateValidator creates a validator module instance (#348),
// compiling the module on the engine's first call (see validatorModule)
// and releasing that compilation's garbage. Its fields other than the
// validator exports are unused.
func (e *FlagEvaluator) instantiateValidator() (*wasmInstance, error) {
	return e.instantiateValidatorReserved(0)
}

// instantiateValidatorReserved is instantiateValidator with reserve bytes
// of memory reserved for the instance (see loaderMemory; 0: wazero's own
// growth).
func (e *FlagEvaluator) instantiateValidatorReserved(reserve uint64) (*wasmInstance, error) {
	name := fmt.Sprintf("flagd_validator_%d", instanceSeq.Add(1))
	ctx := withLoaderMemory(e.ctx, reservation{bytes: reserve}, e.validatorStats)
	en := e.engine.Load()
	mod, err := e.instantiateValidatorOn(ctx, en, name)
	if err != nil && en.callerCache && !errors.Is(err, errEngineClosed) {
		// As in instantiate: the caller's cache stopped working.
		if cur, rerr := e.replaceEngine(en); rerr == nil {
			mod, err = e.instantiateValidatorOn(ctx, cur, name)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate the validator module %q: %w", name, err)
	}
	return &wasmInstance{
		module:     mod,
		allocFn:    mod.ExportedFunction("alloc"),
		deallocFn:  mod.ExportedFunction("dealloc"),
		validateFn: mod.ExportedFunction("validate_flags"),
	}, nil
}

func (e *FlagEvaluator) instantiateValidatorOn(ctx context.Context, en *wasmEngine, name string) (api.Module, error) {
	e.validatorWanted.Store(true)
	compiled, info, err := en.validatorModule(e.ctx)
	if err != nil {
		return nil, err
	}
	if info.garbage() && !e.noMemoryRelease {
		releaseMemory()
	}
	return en.instantiateCompiled(ctx, e.modules, compiled, name)
}

// spawnFrom creates an instance at img's generation: instantiate, grow the
// memory to the image's size and copy the image in. No parsing, no
// validation.
func (e *FlagEvaluator) spawnFrom(img *image) (*wasmInstance, error) {
	return e.spawnReserved(img, reservation{})
}

// spawnReserved is spawnFrom with memory reserved for the instance: a
// loader, whose memory grows with the configuration it loads (see
// loaderMemory; none: wazero's own growth).
func (e *FlagEvaluator) spawnReserved(img *image, reserve reservation) (*wasmInstance, error) {
	inst, err := e.instantiateReserved(reserve)
	if err != nil {
		return nil, err
	}
	return e.copyImage(inst, img)
}

// spawnValidator is spawnFrom for the validator module: an instance of the
// validator image (see validatorImage).
func (e *FlagEvaluator) spawnValidator(img *image) (*wasmInstance, error) {
	return e.spawnValidatorReserved(img, 0)
}

// spawnValidatorReserved is spawnValidator with reserve bytes of memory
// reserved (see spawnReserved).
func (e *FlagEvaluator) spawnValidatorReserved(img *image, reserve uint64) (*wasmInstance, error) {
	inst, err := e.instantiateValidatorReserved(reserve)
	if err != nil {
		return nil, err
	}
	return e.copyImage(inst, img)
}

// copyImage grows inst's memory to img's size and copies img in; on a
// failure it closes inst.
func (e *FlagEvaluator) copyImage(inst *wasmInstance, img *image) (*wasmInstance, error) {
	mem := inst.module.Memory()
	if have := mem.Size() / wasmPageSize; have < img.pages {
		if _, ok := mem.Grow(img.pages - have); !ok {
			inst.module.Close(e.ctx)
			return nil, fmt.Errorf("failed to grow instance memory to %d pages", img.pages)
		}
	}
	if !mem.Write(0, img.mem) {
		inst.module.Close(e.ctx)
		return nil, fmt.Errorf("failed to write the memory snapshot (%d bytes)", len(img.mem))
	}
	inst.image = img
	inst.contextBufPtr, inst.contextBufSize = img.contextBufPtr, img.contextBufSize
	return inst, nil
}

// closeInstance closes an instance's module.
func (e *FlagEvaluator) closeInstance(inst *wasmInstance) {
	if inst.module != nil {
		inst.module.Close(e.ctx)
	}
}

// evaluatorSource is the evaluator's instanceSource.
type evaluatorSource struct{ e *FlagEvaluator }

func (s evaluatorSource) spawn() (*wasmInstance, error) {
	return s.e.spawnFrom(s.e.cache.Load().image)
}

func (s evaluatorSource) retire(inst *wasmInstance) {
	s.e.retired.Add(1)
	s.e.closeInstance(inst)
}

func (s evaluatorSource) current(inst *wasmInstance) bool {
	return inst.image == s.e.cache.Load().image
}

func (s evaluatorSource) reusable(inst *wasmInstance) bool {
	snap := s.e.cache.Load()
	if inst.trapped || inst.image != snap.image {
		return false
	}
	limit := recycleFactor*wasmPageSize*uint64(snap.recyclePages) + validationAllowance + compiledFlagAllowance*uint64(max(0, inst.preparedLen))
	return uint64(inst.module.Memory().Size()) <= limit
}

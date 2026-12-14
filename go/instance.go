package evaluator

import (
	"context"
	"fmt"
	"slices"
	"strings"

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
// recycle reference, for the compiled flag schema: the first
// prepare_flags or load_flags on an instance compiles it (~1 MiB live,
// ~27 pages at its peak). Without it, an instance running a small
// PrepareFlags (on a pool instance, see maxPooledPrepare) would be retired
// each time and the next one would compile the schema again.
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
// spawned from a third kind, the validator image (validatorImage).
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
	return e.instantiateReserved(0)
}

// instantiateReserved is instantiate with reserve bytes of memory reserved
// for the instance (see loaderMemory; 0: wazero's own growth).
func (e *FlagEvaluator) instantiateReserved(reserve uint64) (*wasmInstance, error) {
	name := fmt.Sprintf("flagd_evaluator_%d", e.instanceSeq.Add(1))
	ctx := withLoaderMemory(e.ctx, reserve, &e.loaderRegrows)
	en := e.engine.Load()
	mod, err := en.instantiate(ctx, name)
	if err != nil && en.callerCache {
		// The caller's cache stopped working (its owner closed it): move to
		// the shared cache, so updates and pool growth keep working.
		if cur, rerr := e.replaceEngine(en); rerr == nil {
			mod, err = cur.instantiate(ctx, name)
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
		possibleFn:       mod.ExportedFunction("load_flags_since_possible"),
		evalByIndexBinFn: mod.ExportedFunction("evaluate_by_index_bin"),
		binMessageFn:     mod.ExportedFunction("binary_result_message"),
		setValidationFn:  mod.ExportedFunction("set_validation_mode"),
		validateFn:       mod.ExportedFunction("validate_flags"),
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
	if err := inst.checkExports(e.validationMode); err != nil {
		mod.Close(e.ctx)
		return nil, err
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

// checkExports fails when inst lacks an export the evaluator calls in mode:
// validate_flags is required only in ValidationPermissive, whose background
// validation calls it.
func (inst *wasmInstance) checkExports(mode ValidationMode) error {
	required := map[string]api.Function{
		"alloc": inst.allocFn, "dealloc": inst.deallocFn, "load_flags_since": inst.loadFlagsFn,
		"take_load_tokens": inst.takeTokensFn, "load_flags_since_possible": inst.possibleFn,
		"evaluate_by_index_bin": inst.evalByIndexBinFn, "binary_result_message": inst.binMessageFn,
		"set_validation_mode": inst.setValidationFn, "prepare_flags_since": inst.prepareFn,
		"eval_cached_bin": inst.evalCachedBinFn, "eval_compile_bin": inst.evalCompileBinFn,
		"clear_cache": inst.clearCacheFn, "forget_cached": inst.forgetCachedFn,
		"eval_cached_batch_bin": inst.evalCachedBatchFn, "evaluate_by_index_batch_bin": inst.evalIndexBatchFn,
	}
	if mode == ValidationPermissive {
		required["validate_flags"] = inst.validateFn
	}
	var missing []string
	for name, fn := range required {
		if fn == nil {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("WASM module missing required exports for validation mode %v: %s", mode, strings.Join(missing, ", "))
	}
	return nil
}

// setupInstance creates the first instance: it allocates the context buffer
// and sets the validation mode. Every later instance is spawned from its
// image.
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

	// The export takes the mode's value: 0 strict, 1 permissive, 2 off.
	if err := setValidationMode(e.ctx, inst.setValidationFn, uint64(e.validationMode)); err != nil {
		inst.module.Close(e.ctx)
		return nil, err
	}
	return inst, nil
}

// setValidationMode calls the set_validation_mode export, which returns a
// status: 0 when the mode is set, 1 when the mode is invalid.
func setValidationMode(ctx context.Context, fn api.Function, mode uint64) error {
	results, err := fn.Call(ctx, mode)
	if err != nil {
		return fmt.Errorf("failed to set validation mode: %w", err)
	}
	if len(results) == 0 || results[0] != 0 {
		return fmt.Errorf("failed to set validation mode %d: invalid mode", mode)
	}
	return nil
}

// spawnFrom creates an instance at img's generation: instantiate, grow the
// memory to the image's size and copy the image in. No parsing, no
// validation.
func (e *FlagEvaluator) spawnFrom(img *image) (*wasmInstance, error) {
	return e.spawnReserved(img, 0)
}

// spawnReserved is spawnFrom with reserve bytes of memory reserved for the
// instance: a loader, whose memory grows with the configuration it loads
// (see loaderMemory; 0: wazero's own growth).
func (e *FlagEvaluator) spawnReserved(img *image, reserve uint64) (*wasmInstance, error) {
	inst, err := e.instantiateReserved(reserve)
	if err != nil {
		return nil, err
	}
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

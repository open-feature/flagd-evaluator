package evaluator

import (
	"encoding/json"
	"fmt"
)

// Test helpers. Call them only while no evaluation is running.

// CompileCacheLen reports the summed cache sizes of the idle instances,
// UpdateState's and prepared flags' entries alike (test helper).
func (e *FlagEvaluator) CompileCacheLen() int {
	total := 0
	for _, inst := range e.pool.takeIdle() {
		if inst.cacheLenFn != nil {
			if r, err := inst.cacheLenFn.Call(e.ctx); err == nil {
				total += int(r[0])
			}
		}
		e.pool.put(inst)
	}
	return total
}

// CompileCacheBytes reports the summed estimated compiled bytes of the idle
// instances' caches (test helper).
func (e *FlagEvaluator) CompileCacheBytes() int64 {
	var total int64
	for _, inst := range e.pool.takeIdle() {
		if fn := inst.module.ExportedFunction("cache_bytes"); fn != nil {
			if r, err := fn.Call(e.ctx); err == nil {
				total += int64(uint32(r[0]))
			}
		}
		e.pool.put(inst)
	}
	return total
}

// EvaluateOnEveryInstance evaluates each flag once on every idle pool
// instance (test helper: worst-case compile-cache fill).
func (e *FlagEvaluator) EvaluateOnEveryInstance(flagKeys []string, ctx map[string]interface{}) error {
	insts := e.pool.takeIdle()
	defer func() {
		for _, inst := range insts {
			e.pool.put(inst)
		}
	}()
	snap := e.cache.Load()
	for _, inst := range insts {
		for _, k := range flagKeys {
			entry, ok := snap.cacheFlags[k]
			if !ok {
				continue
			}
			b, err := json.Marshal(ctx)
			if err != nil {
				return err
			}
			if err := e.evaluateCached(e.ctx, inst, snap, k, entry, b, new(EvaluationResult)); err != nil {
				return err
			}
		}
	}
	return nil
}

// footprint is the memory of one instance (test helper, see footprint_test.go).
type footprint struct {
	Pages        uint32 // linear memory size in 64 KiB pages
	ImageBytes   int    // bytes an instance spawned from the image gets written
	NonZeroPages int    // 4 KiB pages of the image (or memory) that aren't all zero
}

func nonZeroPages(b []byte) int {
	n := 0
	for off := 0; off < len(b); off += 4096 {
		end := min(off+4096, len(b))
		for _, c := range b[off:end] {
			if c != 0 {
				n++
				break
			}
		}
	}
	return n
}

// ImageFootprint reports the current generation's image.
func (e *FlagEvaluator) ImageFootprint() footprint {
	img := e.cache.Load().image
	return footprint{Pages: img.pages, ImageBytes: len(img.mem), NonZeroPages: nonZeroPages(img.mem)}
}

// RecyclePages reports the generation's recycle reference (compile-cache
// mode: what prepare_flags needed).
func (e *FlagEvaluator) RecyclePages() uint32 { return e.cache.Load().recyclePages }

// IdleFootprints reports the memory of every idle instance.
func (e *FlagEvaluator) IdleFootprints() []footprint {
	var out []footprint
	for _, inst := range e.pool.takeIdle() {
		mem := inst.module.Memory()
		view, _ := mem.Read(0, mem.Size())
		out = append(out, footprint{Pages: mem.Size() / wasmPageSize, ImageBytes: len(view), NonZeroPages: nonZeroPages(view)})
		e.pool.put(inst)
	}
	return out
}

// SpawnFromImage spawns n instances from the current image and returns a
// function that closes them (test helper: resident memory per instance).
func (e *FlagEvaluator) SpawnFromImage(n int) (func(), error) {
	img := e.cache.Load().image
	var insts []*wasmInstance
	closeAll := func() {
		for _, inst := range insts {
			e.closeInstance(inst)
		}
	}
	for i := 0; i < n; i++ {
		inst, err := e.spawnFrom(img)
		if err != nil {
			closeAll()
			return nil, err
		}
		insts = append(insts, inst)
	}
	return closeAll, nil
}

// MaxInstanceMemoryBytes is the largest linear memory of the idle pool
// instances (test helper: bounded memory after a load).
func (e *FlagEvaluator) MaxInstanceMemoryBytes() uint32 {
	var max uint32
	for _, inst := range e.pool.takeIdle() {
		if size := inst.module.Memory().Size(); size > max {
			max = size
		}
		e.pool.put(inst)
	}
	return max
}

// allocStats is what the alloc_stats export of a module built with the
// alloc-stats feature reports (footprint harness, #309).
type allocStats struct {
	Live, Peak, Allocs, Blocks, Pages int
	Phases                            []struct {
		Name                      string
		Live, Peak, Blocks, Pages int
	}
}

// callJSON calls an export that returns packed JSON and decodes it into out.
func callJSON(e *FlagEvaluator, inst *wasmInstance, name string, out any, params ...uint64) error {
	fn := inst.module.ExportedFunction(name)
	if fn == nil {
		return fmt.Errorf("no export %q: load a module built with --features alloc-stats (FLAGD_WASM)", name)
	}
	r, err := fn.Call(e.ctx, params...)
	if err != nil {
		return err
	}
	ptr, n := unpackPtrLen(r[0])
	b, err := readFromWasm(inst.module, ptr, n)
	if err != nil {
		return err
	}
	inst.deallocFn.Call(e.ctx, uint64(ptr), uint64(n))
	return json.Unmarshal(b, out)
}

// LoaderStats repeats what a load does on a fresh loader spawned from the
// validator image, as UpdateState does (stateful: load_flags;
// compile-cache: prepare_flags), and reports its allocation statistics and
// memory size in pages. The evaluator's state is left alone.
func (e *FlagEvaluator) LoaderStats(config string) (*allocStats, uint32, error) {
	e.updateMu.Lock()
	validator, err := e.validatorImage()
	e.updateMu.Unlock()
	if err != nil {
		return nil, 0, err
	}
	inst, err := e.spawnFrom(validator)
	if err != nil {
		return nil, 0, err
	}
	defer e.closeInstance(inst)
	reset := inst.module.ExportedFunction("alloc_stats_reset")
	if reset == nil {
		return nil, 0, fmt.Errorf("no export alloc_stats_reset: load a module built with --features alloc-stats (FLAGD_WASM)")
	}
	if _, err := reset.Call(e.ctx); err != nil {
		return nil, 0, err
	}
	if e.compileCache {
		if _, err := prepareInstance(e.ctx, inst, []byte(config), nil); err != nil {
			return nil, 0, err
		}
	} else {
		if _, err := loadInstance(e.ctx, inst, []byte(config)); err != nil {
			return nil, 0, err
		}
	}
	var st allocStats
	if err := callJSON(e, inst, "alloc_stats", &st); err != nil {
		return nil, 0, err
	}
	return &st, inst.module.Memory().Size() / wasmPageSize, nil
}

// FootprintBreakdown reports the retained bytes of config by component
// (the footprint_breakdown export), on an instance spawned from the
// current image.
func (e *FlagEvaluator) FootprintBreakdown(config string) (map[string]int, error) {
	inst, err := e.spawnFrom(e.cache.Load().image)
	if err != nil {
		return nil, err
	}
	defer e.closeInstance(inst)
	ptr, n, err := inst.write(e.ctx, []byte(config))
	if err != nil {
		return nil, err
	}
	out := map[string]int{}
	err = callJSON(e, inst, "footprint_breakdown", &out, uint64(ptr), uint64(n))
	return out, err
}

// ValidatorPages is the size of the validator image in pages (0 before the
// first update).
func (e *FlagEvaluator) ValidatorPages() uint32 {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()
	if e.validator == nil {
		return 0
	}
	return e.validator.pages
}

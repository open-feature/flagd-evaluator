package evaluator

import "encoding/json"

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
			if err := e.evaluateCached(e.ctx, inst, snap, entry, b, new(EvaluationResult)); err != nil {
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

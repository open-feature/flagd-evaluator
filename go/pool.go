package evaluator

import (
	"sync"
	"sync/atomic"
)

// instancePool hands out WASM instances, each to one goroutine at a time.
//
// It prefers the instance last returned on the caller's P (sync.Pool keeps
// per-P lists), so an evaluation usually runs on an instance whose linear
// memory and scratch buffers are still in the current core's cache, and
// uncontended get/put touch no shared lock. (A plain channel of instances
// hands out the least recently used one, typically warm in another core's
// cache, and serializes every goroutine on the channel lock.)
//
// The pool owns its instances in all; an instance's idle flag decides who
// takes it, so the sync.Pool entries are only hints: a stale entry fails the
// compare-and-swap, and an entry the GC drops is found again by scan.
//
// When every instance is busy, get blocks on handoff. While any getter is
// blocked, put sends instances to handoff instead of marking them idle, so
// blocked getters are served in arrival order (the channel's FIFO), and a
// caller that needs every instance (UpdateState) is not starved by goroutines
// that keep returning and re-taking instances.
type instancePool struct {
	all     []*wasmInstance
	local   sync.Pool          // idle instances, per P; hints, may be stale
	next    atomic.Uint32      // scan start, spreads scans over the instances
	waiting atomic.Int32       // getters in the blocking path
	handoff chan *wasmInstance // instances for blocked getters
}

func newInstancePool(insts []*wasmInstance) *instancePool {
	p := &instancePool{
		all:     insts,
		handoff: make(chan *wasmInstance, len(insts)),
	}
	for _, inst := range insts {
		inst.idle.Store(true)
	}
	return p
}

// claim takes inst if it is idle.
func claim(inst *wasmInstance) bool {
	return inst.idle.Load() && inst.idle.CompareAndSwap(true, false)
}

// scan claims any idle instance.
func (p *instancePool) scan() *wasmInstance {
	n := uint32(len(p.all))
	start := p.next.Add(1)
	for k := uint32(0); k < n; k++ {
		if inst := p.all[(start+k)%n]; claim(inst) {
			return inst
		}
	}
	return nil
}

// get returns an instance, blocking until one is free.
func (p *instancePool) get() *wasmInstance {
	if inst, _ := p.local.Get().(*wasmInstance); inst != nil && claim(inst) {
		return inst
	}
	if inst := p.tryGet(); inst != nil {
		return inst
	}
	// Announce the wait before the last scan: an instance that becomes idle
	// after that scan is seen by its put, which then sends it to handoff.
	p.waiting.Add(1)
	defer p.waiting.Add(-1)
	if inst := p.scan(); inst != nil {
		return inst
	}
	return <-p.handoff
}

// tryGet returns a free instance, or nil when all are busy. It also takes
// instances left in handoff by a put whose getter was served by a scan.
func (p *instancePool) tryGet() *wasmInstance {
	if inst := p.scan(); inst != nil {
		return inst
	}
	select {
	case inst := <-p.handoff:
		return inst
	default:
		return nil
	}
}

// put returns an instance taken with get or tryGet.
func (p *instancePool) put(inst *wasmInstance) {
	if p.waiting.Load() > 0 {
		p.handoff <- inst // never blocks: capacity is the instance count
		return
	}
	inst.idle.Store(true)
	// A getter may have announced its wait after the check above and missed
	// the store in its scan: hand the instance over if it is still idle.
	if p.waiting.Load() > 0 && claim(inst) {
		p.handoff <- inst
		return
	}
	p.local.Put(inst)
}

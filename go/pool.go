package evaluator

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Pool defaults (see WithPoolMin, WithPoolMax, WithIdleTimeout). The default
// maximum is defaultPoolMax.
const (
	defaultPoolMin     = 2
	defaultIdleTimeout = 60 * time.Second

	// growAfter is the grow rule: a getter that has waited this long for an
	// instance while the pool is below its maximum spawns one. A single
	// collision waits about one evaluation (under a microsecond), so only
	// sustained contention reaches it; a spawn costs a snapshot copy.
	growAfter = 50 * time.Microsecond
)

// defaultPoolMax is the default pool maximum: GOMAXPROCS, the number of
// goroutines that can run at once, so saturated concurrency gets one instance
// per usable CPU. GOMAXPROCS respects container CPU limits, can be set by the
// user, and is read when NewFlagEvaluator runs rather than fixed at process
// start. NewFlagEvaluator raises it to the minimum when it is smaller.
func defaultPoolMax() int { return runtime.GOMAXPROCS(0) }

// instanceSource creates and drops the pool's instances.
type instanceSource interface {
	// spawn creates an instance at the current generation.
	spawn() (*wasmInstance, error)
	// retire closes an instance; it is no longer in the pool.
	retire(inst *wasmInstance)
	// current reports whether inst belongs to the current generation.
	current(inst *wasmInstance) bool
	// reusable reports whether an instance being returned may serve again:
	// current, not trapped, and its memory not grown past the recycle limit.
	reusable(inst *wasmInstance) bool
}

// instancePool hands out WASM instances, each to one goroutine at a time.
// Its size varies between min and max; every change is a spawn or a retire:
//
//   - initial: min instances, created by the caller of newInstancePool;
//   - grow: a getter that waited growAfter while size < max spawns one;
//   - shrink: on put, at most every idleTimeout/2, instances idle longer
//     than idleTimeout are retired, down to min;
//   - recovery, recycle, update: put retires an instance the source does not
//     find reusable (trapped, oversized, or of an old generation), and get
//     retires an idle one that is no longer current;
//   - update: an available instance (idle, or waiting in handoff) of an old
//     generation is retired by the updater (retireStale) or by the goroutine
//     that made it available (release). The updater publishes the generation
//     and then looks at the pool; release makes the instance available and
//     then looks at the generation: whatever the interleaving, one of them
//     sees the other. So once an update has returned and no get or put is
//     running, every instance of the pool is of the current generation;
//   - refill: the goroutine that retires an instance spawns replacements, at
//     the current generation, while size < min (after an update, the updater
//     does); a slot is reserved before each spawn, so concurrent retires
//     never pass min;
//   - lazy replacement: a getter that finds no idle instance while size < min
//     (a replacement failed to spawn) spawns one without waiting.
//
// So size stays between min and max, except while a replacement is being
// spawned and after a replacement failed to spawn.
//
// The pool prefers the instance last returned on the caller's P (sync.Pool
// keeps per-P lists), so an evaluation usually runs on an instance whose
// linear memory and scratch buffers are still in the current core's cache,
// and uncontended get/put touch no shared lock. The instances are listed in
// all; an instance's idle flag decides who takes it, so the sync.Pool entries
// are only hints: a stale entry (taken, or retired: a retired instance is
// never idle again) fails the compare-and-swap, and an entry the GC drops is
// found again by scan.
//
// When every instance is busy, get blocks on handoff. While any getter is
// blocked, put sends instances to handoff instead of marking them idle, so
// blocked getters are served in arrival order (the channel's FIFO).
type instancePool struct {
	src         instanceSource
	min, max    int
	idleTimeout int64        // nanoseconds
	now         func() int64 // monotonic nanoseconds; injectable for tests

	mu      sync.Mutex                      // serializes changes to all
	all     atomic.Pointer[[]*wasmInstance] // live instances, copy on write
	size    atomic.Int32                    // live instances plus spawns in progress
	local   sync.Pool                       // idle instances, per P; hints, may be stale
	next    atomic.Uint32                   // scan start, spreads scans over the instances
	waiting atomic.Int32                    // getters in the blocking path
	handoff chan *wasmInstance              // instances for blocked getters
	done    chan struct{}                   // closed by close: blocked getters give up
	closing sync.Once

	lastSweep atomic.Int64 // last idle sweep, in now() nanoseconds
}

type poolConfig struct {
	min, max    int
	idleTimeout time.Duration
	now         func() int64
}

func newInstancePool(src instanceSource, cfg poolConfig, initial []*wasmInstance) *instancePool {
	if cfg.now == nil {
		start := time.Now()
		cfg.now = func() int64 { return int64(time.Since(start)) }
	}
	p := &instancePool{
		src:         src,
		min:         cfg.min,
		max:         cfg.max,
		idleTimeout: max(int64(cfg.idleTimeout), 0),
		now:         cfg.now,
		handoff:     make(chan *wasmInstance, cfg.max),
		done:        make(chan struct{}),
	}
	list := append([]*wasmInstance(nil), initial...)
	p.all.Store(&list)
	p.size.Store(int32(len(list)))
	t := p.now()
	p.lastSweep.Store(t)
	for _, inst := range list {
		inst.lastUsed = t
		inst.idle.Store(true)
	}
	return p
}

// claim takes inst if it is idle.
func claim(inst *wasmInstance) bool {
	return inst.idle.Load() && inst.idle.CompareAndSwap(true, false)
}

// instances is the current list of live instances (read only).
func (p *instancePool) instances() []*wasmInstance { return *p.all.Load() }

// len is the number of live instances.
func (p *instancePool) len() int { return len(p.instances()) }

// scan claims any idle instance.
func (p *instancePool) scan() *wasmInstance {
	list := p.instances()
	n := uint32(len(list))
	if n == 0 {
		return nil
	}
	start := p.next.Add(1)
	for k := uint32(0); k < n; k++ {
		if inst := list[(start+k)%n]; claim(inst) {
			return inst
		}
	}
	return nil
}

// get returns an instance of the current generation, blocking until one is
// free. It fails only when an instance is needed and spawning fails.
func (p *instancePool) get() (*wasmInstance, error) {
	for {
		inst, err := p.take()
		if err != nil {
			return nil, err
		}
		if p.src.current(inst) {
			return inst, nil
		}
		p.drop(inst) // idle instance of an old generation
	}
}

// take is get without the generation check.
func (p *instancePool) take() (*wasmInstance, error) {
	if inst, _ := p.local.Get().(*wasmInstance); inst != nil && claim(inst) {
		return inst, nil
	}
	if inst := p.tryTake(); inst != nil {
		return inst, nil
	}
	// Below min (after a trap, an update or a shrink race): spawn now.
	if p.reserve(p.min) {
		return p.spawn()
	}
	// Announce the wait before the last scan: an instance that becomes idle
	// after that scan is seen by its put, which then sends it to handoff; a
	// retire after it sees the waiter and spawns a replacement.
	p.waiting.Add(1)
	defer p.waiting.Add(-1)
	if inst := p.scan(); inst != nil {
		return inst, nil
	}
	for {
		if int(p.size.Load()) >= p.max {
			select {
			case inst := <-p.handoff:
				return inst, nil
			case <-p.done:
				return nil, errPoolClosed
			}
		}
		t := time.NewTimer(growAfter)
		select {
		case inst := <-p.handoff:
			t.Stop()
			return inst, nil
		case <-p.done:
			t.Stop()
			return nil, errPoolClosed
		case <-t.C:
		}
		// Sustained contention: grow, unless another getter took the last
		// slot meanwhile.
		if p.reserve(p.max) {
			if inst, err := p.spawn(); err == nil {
				return inst, nil
			}
			// Keep waiting for an instance of the pool.
		}
	}
}

// tryGet returns a free instance of the current generation, or nil when all
// are busy. It never spawns.
func (p *instancePool) tryGet() *wasmInstance {
	for {
		inst := p.tryTake()
		if inst == nil || p.src.current(inst) {
			return inst
		}
		p.drop(inst)
	}
}

// tryTake takes instances left in handoff by a put whose getter was served
// otherwise, then any idle instance.
func (p *instancePool) tryTake() *wasmInstance {
	select {
	case inst := <-p.handoff:
		return inst
	default:
	}
	return p.scan()
}

// reserve counts a spawn in size if size is below limit.
func (p *instancePool) reserve(limit int) bool {
	for {
		n := p.size.Load()
		if int(n) >= limit {
			return false
		}
		if p.size.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// spawn creates an instance for a slot taken with reserve and lists it,
// checked out to the caller.
func (p *instancePool) spawn() (*wasmInstance, error) {
	inst, err := p.src.spawn()
	if err != nil {
		p.size.Add(-1)
		return nil, err
	}
	p.mu.Lock()
	list := append(append(make([]*wasmInstance, 0, len(p.instances())+1), p.instances()...), inst)
	p.all.Store(&list)
	p.mu.Unlock()
	return inst, nil
}

// adopt adds an instance created outside the pool (UpdateState's loader),
// checked out to the caller, if the pool is below max; else it retires it.
// The caller returns it with put.
func (p *instancePool) adopt(inst *wasmInstance) bool {
	if !p.reserve(p.max) {
		p.src.retire(inst)
		return false
	}
	p.mu.Lock()
	list := append(append(make([]*wasmInstance, 0, len(p.instances())+1), p.instances()...), inst)
	p.all.Store(&list)
	p.mu.Unlock()
	return true
}

// drop retires a checked-out instance (see discard) and refills the pool to
// min.
func (p *instancePool) drop(inst *wasmInstance) {
	p.discard(inst)
	_ = p.fill() // a failed spawn is left to the next get below min
}

// discard retires a checked-out instance. If getters are blocked, it spawns
// a replacement for them: they may be waiting for exactly this instance.
func (p *instancePool) discard(inst *wasmInstance) {
	p.mu.Lock()
	cur := p.instances()
	list := make([]*wasmInstance, 0, len(cur))
	for _, i := range cur {
		if i != inst {
			list = append(list, i)
		}
	}
	p.all.Store(&list)
	p.mu.Unlock()
	p.size.Add(-1)
	p.src.retire(inst)
	if p.waiting.Load() > 0 && p.reserve(p.max) {
		if repl, err := p.spawn(); err == nil {
			p.release(repl)
		}
	}
}

// put returns an instance taken with get or tryGet. An instance that is no
// longer reusable is retired instead.
func (p *instancePool) put(inst *wasmInstance) {
	if !p.src.reusable(inst) {
		p.drop(inst)
		return
	}
	t := p.now()
	inst.lastUsed = t
	p.release(inst)
	if p.idleTimeout > 0 && t-p.lastSweep.Load() >= p.idleTimeout/2 {
		p.sweep(t)
	}
}

// release makes a checked-out instance available: to a blocked getter, or
// idle in the pool. It checks the generation after that, not before: an
// update that started in between has already looked at the pool, and would
// leave an old-generation instance in it.
func (p *instancePool) release(inst *wasmInstance) {
	if p.waiting.Load() > 0 {
		p.toHandoff(inst)
		return
	}
	inst.idle.Store(true)
	if !p.src.current(inst) {
		// Whoever claims it retires it: this goroutine, a getter or the
		// updater.
		if claim(inst) {
			p.drop(inst)
		}
		return
	}
	// A getter may have announced its wait after the check above and missed
	// the store in its scan: hand the instance over if it is still idle.
	if p.waiting.Load() > 0 && claim(inst) {
		p.toHandoff(inst)
		return
	}
	p.local.Put(inst)
}

// toHandoff sends a checked-out instance to the blocked getters. A getter
// retires an old-generation instance it receives, but the getters may all be
// served otherwise and leave it in handoff, so the sender checks.
func (p *instancePool) toHandoff(inst *wasmInstance) {
	p.handoff <- inst // never blocks: capacity is max
	if !p.src.current(inst) {
		p.purgeHandoff((*instancePool).drop)
	}
}

// purgeHandoff retires the old-generation instances waiting in handoff, with
// retire (drop or discard). It takes the instances out with receives, which
// synchronize with the sends (len(p.handoff) would not), so a sender and an
// updater cannot miss each other. The instances of the current generation
// are released again, first: a blocked getter may see one leave handoff and
// come back, or get the replacement that discard spawns while getters are
// blocked. An instance sent after the receives was sent after the update was
// published: its sender sees the new generation.
func (p *instancePool) purgeHandoff(retire func(*instancePool, *wasmInstance)) {
	var taken []*wasmInstance
	for len(taken) < cap(p.handoff) { // bounded: senders may keep sending
		select {
		case inst := <-p.handoff:
			taken = append(taken, inst)
			continue
		default:
		}
		break
	}
	var stale []*wasmInstance
	for _, inst := range taken {
		if p.src.current(inst) {
			p.release(inst)
		} else {
			stale = append(stale, inst)
		}
	}
	for _, inst := range stale {
		retire(p, inst)
	}
}

// sweep retires instances idle since before t-idleTimeout, down to min.
// One goroutine sweeps at a time; the others skip.
func (p *instancePool) sweep(t int64) {
	last := p.lastSweep.Load()
	if t-last < p.idleTimeout/2 || !p.lastSweep.CompareAndSwap(last, t) {
		return
	}
	for _, inst := range p.instances() {
		if int(p.size.Load()) <= p.min {
			return
		}
		if !claim(inst) {
			continue
		}
		if t-inst.lastUsed > p.idleTimeout {
			p.drop(inst)
		} else {
			p.release(inst)
		}
	}
}

// retireStale retires the available instances of old generations: the idle
// ones and those waiting in handoff. Busy ones are retired when they are
// returned. It does not refill to min: the updater adopts its loader and then
// calls fill.
func (p *instancePool) retireStale() {
	p.purgeHandoff((*instancePool).discard)
	for _, inst := range p.instances() {
		if claim(inst) {
			if p.src.current(inst) {
				p.release(inst)
			} else {
				p.discard(inst)
			}
		}
	}
}

// fill spawns instances up to min. A spawn that raced with an update comes
// out stale: put retires it, and its own refill spawns at the new generation.
func (p *instancePool) fill() error {
	for p.reserve(p.min) {
		inst, err := p.spawn()
		if err != nil {
			return err
		}
		p.put(inst)
	}
	return nil
}

// errPoolClosed is get's error after close.
var errPoolClosed = errors.New("evaluator is closed")

// close wakes the getters blocked waiting for an instance: they fail with
// errPoolClosed instead of waiting for an instance that may never come back.
// Idempotent.
func (p *instancePool) close() {
	p.closing.Do(func() { close(p.done) })
}

// takeIdle checks out every idle instance (diagnostics and Close).
func (p *instancePool) takeIdle() []*wasmInstance {
	var insts []*wasmInstance
	for inst := p.tryTake(); inst != nil; inst = p.tryTake() {
		insts = append(insts, inst)
	}
	return insts
}

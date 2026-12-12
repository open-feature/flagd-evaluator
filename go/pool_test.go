package evaluator

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tetratelabs/wazero/api"
)

// fakeSource spawns instances without WASM. An instance's image pointer
// stands for its generation.
type fakeSource struct {
	img       atomic.Pointer[image]
	spawned   atomic.Int32
	retired   atomic.Int32
	oversized sync.Map // *wasmInstance -> true

	// Optional hooks, run once: after spawn created an instance, and after
	// reusable checked one. They place an update inside those windows.
	afterSpawn, afterReusable func()
}

// once runs and clears a hook.
func once(hook *func()) {
	if f := *hook; f != nil {
		*hook = nil
		f()
	}
}

func newFakeSource() *fakeSource {
	s := &fakeSource{}
	s.img.Store(&image{})
	return s
}

func (s *fakeSource) spawn() (*wasmInstance, error) {
	s.spawned.Add(1)
	inst := &wasmInstance{image: s.img.Load()}
	once(&s.afterSpawn)
	return inst, nil
}

func (s *fakeSource) retire(*wasmInstance) { s.retired.Add(1) }

func (s *fakeSource) current(inst *wasmInstance) bool { return inst.image == s.img.Load() }

func (s *fakeSource) reusable(inst *wasmInstance) bool {
	_, big := s.oversized.Load(inst)
	ok := !inst.trapped && !big && s.current(inst)
	once(&s.afterReusable)
	return ok
}

// newFakePool returns a pool of min instances that may grow to max.
func newFakePool(min, max int, idle time.Duration, now func() int64) (*instancePool, *fakeSource) {
	s := newFakeSource()
	insts := make([]*wasmInstance, min)
	for i := range insts {
		insts[i], _ = s.spawn()
	}
	return newInstancePool(s, poolConfig{min: min, max: max, idleTimeout: idle, now: now}, insts), s
}

func mustGet(t testing.TB, p *instancePool) *wasmInstance {
	t.Helper()
	inst, err := p.get()
	if err != nil {
		t.Fatal(err)
	}
	return inst
}

// withClock sets the pool clock (monotonic nanoseconds).
func withClock(now func() int64) Option {
	return func(c *evaluatorConfig) { c.clock = now }
}

// retireAll retires every instance: the next evaluation runs on an instance
// spawned from the snapshot. No evaluation may be running.
func retireAll(t testing.TB, e *FlagEvaluator) {
	t.Helper()
	for _, inst := range e.pool.takeIdle() {
		e.pool.discard(inst)
	}
	if n := e.pool.len(); n != 0 {
		t.Fatalf("%d instances left after retiring all", n)
	}
}

// A goroutine that keeps evaluating keeps getting the instance it returned
// (the per-P hint), instead of cycling through the pool.
func TestPoolPrefersInstanceReturnedLast(t *testing.T) {
	p, _ := newFakePool(8, 8, time.Minute, nil)
	last := mustGet(t, p)
	p.put(last)
	same := 0
	const n = 1000
	for k := 0; k < n; k++ {
		inst := mustGet(t, p)
		if inst == last {
			same++
		}
		last = inst
		p.put(inst)
	}
	// sync.Pool drops a share of Puts under -race, and the goroutine may move
	// to another P; a cycling pool would give 1/8.
	if same < n/2 {
		t.Fatalf("same instance in %d of %d gets", same, n)
	}
}

func TestPoolTryGet(t *testing.T) {
	p, _ := newFakePool(2, 2, time.Minute, nil)
	a, b := p.tryGet(), p.tryGet()
	if a == nil || b == nil || a == b {
		t.Fatalf("tryGet on a full pool: %p %p", a, b)
	}
	if c := p.tryGet(); c != nil {
		t.Fatalf("tryGet on an empty pool returned %p", c)
	}
	p.put(a)
	if c := p.tryGet(); c != a {
		t.Fatalf("tryGet after put: got %p, want %p", c, a)
	}
}

// get blocks while every instance is checked out and the pool is at its
// maximum, and wakes on put.
func TestPoolGetBlocksUntilPut(t *testing.T) {
	p, _ := newFakePool(1, 1, time.Minute, nil)
	a := mustGet(t, p)
	got := make(chan *wasmInstance)
	go func() { got <- mustGet(t, p) }()
	select {
	case <-got:
		t.Fatal("get returned while the pool was empty")
	case <-time.After(50 * time.Millisecond):
	}
	p.put(a)
	select {
	case g := <-got:
		if g != a {
			t.Fatalf("got %p, want %p", g, a)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked getter was not woken by put")
	}
}

// A getter that drains the pool is served before goroutines that keep
// returning and re-taking instances.
func TestPoolBlockedGetterIsNotStarved(t *testing.T) {
	const size, workers = 4, 16
	p, _ := newFakePool(size, size, time.Minute, nil)
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				p.put(mustGet(t, p))
			}
		}()
	}
	defer func() { stop.Store(true); wg.Wait() }()

	for round := 0; round < 20; round++ {
		done := make(chan []*wasmInstance)
		go func() {
			all := make([]*wasmInstance, size)
			for i := range all {
				all[i] = mustGet(t, p)
			}
			done <- all
		}()
		select {
		case all := <-done:
			seen := map[*wasmInstance]bool{}
			for _, i := range all {
				if seen[i] {
					t.Fatalf("instance %p handed out twice", i)
				}
				seen[i] = true
			}
			for _, i := range all {
				p.put(i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: draining the pool starved under load", round)
		}
	}
}

// No instance is ever held by two goroutines, none is lost, and the pool
// never exceeds its maximum, while it grows from min under contention.
func TestPoolExclusiveUse(t *testing.T) {
	const min, max, workers, iters = 1, 4, 16, 2000
	p, src := newFakePool(min, max, time.Minute, nil)
	var inUse sync.Map // *wasmInstance -> *atomic.Int32
	var wg sync.WaitGroup
	var errs atomic.Int32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				i := mustGet(t, p)
				c, _ := inUse.LoadOrStore(i, new(atomic.Int32))
				if c.(*atomic.Int32).Add(1) != 1 {
					errs.Add(1)
				}
				if int(src.spawned.Load()-src.retired.Load()) > max {
					errs.Add(1)
				}
				c.(*atomic.Int32).Add(-1)
				p.put(i)
			}
		}()
	}
	wg.Wait()
	if errs.Load() != 0 {
		t.Fatalf("%d double checkouts or overgrowths", errs.Load())
	}
	n := p.len()
	if n < min || n > max {
		t.Fatalf("pool size %d outside [%d, %d]", n, min, max)
	}
	if got := len(p.takeIdle()); got != n {
		t.Fatalf("%d of %d instances idle: an instance was lost", got, n)
	}
}

// Sustained contention (getters waiting while every instance is held) grows
// the pool to its maximum, and never beyond.
func TestPoolGrowsToMaxUnderContention(t *testing.T) {
	const min, max = 1, 3
	p, src := newFakePool(min, max, time.Minute, nil)
	held := []*wasmInstance{mustGet(t, p)}
	// Each get waits growAfter, then spawns.
	for len(held) < max {
		held = append(held, mustGet(t, p))
	}
	if n := p.len(); n != max {
		t.Fatalf("pool size %d, want %d", n, max)
	}
	// At the maximum, a getter waits for a put instead of growing.
	got := make(chan *wasmInstance)
	go func() { got <- mustGet(t, p) }()
	select {
	case <-got:
		t.Fatal("get grew the pool past its maximum")
	case <-time.After(50 * time.Millisecond):
	}
	p.put(held[0])
	if g := <-got; g != held[0] {
		t.Fatalf("got %p, want the returned %p", g, held[0])
	}
	held[0] = nil
	if n, s := p.len(), src.spawned.Load(); n != max || s != max {
		t.Fatalf("pool size %d, %d spawned, want %d", n, s, max)
	}
}

// Instances idle longer than the idle timeout are retired on a later put,
// down to min; recently used ones stay.
func TestPoolShrinksToMinAfterIdle(t *testing.T) {
	var clock atomic.Int64
	const min, max = 2, 4
	p, src := newFakePool(min, max, time.Minute, clock.Load)
	held := make([]*wasmInstance, 0, max)
	for len(held) < max {
		held = append(held, mustGet(t, p))
	}
	for _, inst := range held {
		p.put(inst)
	}
	if n := p.len(); n != max {
		t.Fatalf("pool size %d, want %d", n, max)
	}
	clock.Add(int64(30 * time.Second))
	p.put(mustGet(t, p))
	if n := p.len(); n != max {
		t.Fatalf("shrank before the idle timeout: size %d", n)
	}
	clock.Add(int64(61 * time.Second))
	used := mustGet(t, p)
	p.put(used)
	if n := p.len(); n != min {
		t.Fatalf("pool size %d after idle timeout, want %d", n, min)
	}
	if r := src.retired.Load(); r != max-min {
		t.Fatalf("%d retired, want %d", r, max-min)
	}
	kept := false
	for _, inst := range p.instances() {
		kept = kept || inst == used
	}
	if !kept {
		t.Fatal("the instance just used was retired")
	}
}

// An instance whose memory grew past the recycle limit is retired on return,
// and the returning goroutine spawns its replacement.
func TestPoolRecyclesOversizedInstance(t *testing.T) {
	p, src := newFakePool(1, 1, time.Minute, nil)
	inst := mustGet(t, p)
	src.oversized.Store(inst, true)
	p.put(inst)
	if src.retired.Load() != 1 || p.len() != 1 || src.spawned.Load() != 2 {
		t.Fatalf("oversized instance not replaced: %d retired, %d spawned, size %d",
			src.retired.Load(), src.spawned.Load(), p.len())
	}
	if next := mustGet(t, p); next == inst {
		t.Fatal("got the retired instance back")
	}
	if s := src.spawned.Load(); s != 2 {
		t.Fatalf("%d spawned, want 2: the get spawned again", s)
	}
}

// assertFull checks that the pool holds exactly n idle instances, all of the
// current generation.
func assertFull(t *testing.T, p *instancePool, src instanceSource, n int) {
	t.Helper()
	list := p.instances()
	if len(list) != n || int(p.size.Load()) != n {
		t.Fatalf("pool size %d (counted %d), want %d", len(list), p.size.Load(), n)
	}
	for _, i := range list {
		if !i.idle.Load() || !src.current(i) {
			t.Fatalf("instance %p: idle %v, current %v", i, i.idle.Load(), src.current(i))
		}
	}
}

// Instances checked out across an update are retired when they come back,
// and the pool is back at min without another get.
func TestPoolRefillsToMinAfterUpdate(t *testing.T) {
	p, src := newFakePool(2, 4, time.Minute, nil)
	busy := []*wasmInstance{mustGet(t, p), mustGet(t, p)}
	// An update: new generation, the loader adopted, the pool filled.
	src.img.Store(&image{})
	p.retireStale()
	loader, _ := src.spawn()
	if p.adopt(loader) {
		p.put(loader)
	}
	if err := p.fill(); err != nil {
		t.Fatal(err)
	}
	if n := p.len(); n != 3 {
		t.Fatalf("pool size %d, want 3 (two old ones checked out)", n)
	}
	for _, inst := range busy {
		p.put(inst)
	}
	assertFull(t, p, src, 2)
	if r := src.retired.Load(); r != 2 {
		t.Fatalf("%d retired, want 2", r)
	}
}

// A trapped instance is replaced by the goroutine that returns it.
func TestPoolRefillsToMinAfterTrap(t *testing.T) {
	p, src := newFakePool(2, 4, time.Minute, nil)
	inst := mustGet(t, p)
	inst.trapped = true
	p.put(inst)
	assertFull(t, p, src, 2)
	if s := src.spawned.Load(); s != 3 {
		t.Fatalf("%d spawned, want 3", s)
	}
}

// sizeAtSpawn records the pool's size (including the spawn's own slot) at
// every spawn.
type sizeAtSpawn struct {
	*fakeSource
	pool atomic.Pointer[instancePool]
	max  atomic.Int32
}

func (s *sizeAtSpawn) spawn() (*wasmInstance, error) {
	if p := s.pool.Load(); p != nil {
		n := p.size.Load()
		for m := s.max.Load(); n > m && !s.max.CompareAndSwap(m, n); m = s.max.Load() {
		}
	}
	return s.fakeSource.spawn()
}

// Many instances retired at once (old generation and traps) refill the pool
// to min, and the replacements never take it past min, let alone max.
func TestPoolConcurrentRetiresStayWithinBounds(t *testing.T) {
	const min, max = 2, 4
	for round := 0; round < 50; round++ {
		src := &sizeAtSpawn{fakeSource: newFakeSource()}
		insts := make([]*wasmInstance, max)
		for i := range insts {
			insts[i], _ = src.spawn()
		}
		// Start full, every instance checked out.
		p := newInstancePool(src, poolConfig{min: min, max: max, idleTimeout: time.Minute}, insts)
		for range insts {
			if p.tryGet() == nil {
				t.Fatal("tryGet found no idle instance")
			}
		}
		src.pool.Store(p)
		src.img.Store(&image{})
		var start, done sync.WaitGroup
		start.Add(1)
		for i, inst := range insts {
			inst.trapped = i%2 == 0
			done.Add(1)
			go func() {
				defer done.Done()
				start.Wait()
				p.put(inst)
			}()
		}
		start.Done()
		done.Wait()
		if m := src.max.Load(); m > min {
			t.Fatalf("round %d: a replacement spawned at size %d, above min %d", round, m, min)
		}
		assertFull(t, p, src, min)
		if r := src.retired.Load(); r != max {
			t.Fatalf("round %d: %d retired, want %d", round, r, max)
		}
	}
}

// Evaluator: instances held across UpdateState are replaced when they are
// returned, so the pool is back at min without another evaluation (stateful
// mode: in compile-cache mode instances are kept across updates).
func TestPoolEvaluatorRefillsAfterUpdate(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(4), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if r := e.UpdateState(flagConfig("A")); !r.Success {
		t.Fatalf("UpdateState: %+v %v", r, r.Error)
	}
	held := make([]*wasmInstance, 4) // grows to max
	for i := range held {
		held[i] = mustGet(t, e.pool)
	}
	if r := e.UpdateState(flagConfig("B")); !r.Success {
		t.Fatalf("UpdateState: %+v %v", r, r.Error)
	}
	for _, inst := range held {
		e.pool.put(inst)
		if n := e.pool.len(); n < 2 || n > 4 {
			t.Fatalf("pool size %d outside [2, 4]", n)
		}
	}
	gen := e.cache.Load().image
	list := e.pool.instances()
	if len(list) != 2 {
		t.Fatalf("pool size %d after the returns, want 2", len(list))
	}
	for _, i := range list {
		if i.image != gen || !i.idle.Load() {
			t.Fatal("a pooled instance is busy or of an old generation")
		}
	}
	if v := resolveString(e, "f", map[string]interface{}{"tier": "premium"}, "default"); v != "B" {
		t.Fatalf("got %q, want B", v)
	}
}

// A trapped instance is retired on return, and a getter blocked on it gets a
// replacement.
func TestPoolRetiresTrappedInstanceAndWakesGetter(t *testing.T) {
	p, src := newFakePool(1, 1, time.Minute, nil)
	inst := mustGet(t, p)
	got := make(chan *wasmInstance)
	go func() { got <- mustGet(t, p) }()
	time.Sleep(20 * time.Millisecond)
	inst.trapped = true
	p.put(inst)
	select {
	case g := <-got:
		if g == inst {
			t.Fatal("blocked getter got the trapped instance")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked getter not served after a retire")
	}
	if src.retired.Load() != 1 {
		t.Fatalf("%d retired, want 1", src.retired.Load())
	}
}

// After a generation change, idle old instances are retired when found and
// busy ones when returned; get only hands out current instances.
func TestPoolRetiresOldGeneration(t *testing.T) {
	p, src := newFakePool(2, 2, time.Minute, nil)
	busy := mustGet(t, p)
	src.img.Store(&image{})
	inst := mustGet(t, p) // the idle old one is retired, a new one spawned
	if !src.current(inst) {
		t.Fatal("get returned an old-generation instance")
	}
	p.put(busy)
	if r := src.retired.Load(); r != 2 {
		t.Fatalf("%d retired, want 2", r)
	}
	for _, i := range p.instances() {
		if !src.current(i) {
			t.Fatal("an old-generation instance is still pooled")
		}
	}
}

// update is what UpdateState does to the pool, without the loader: publish a
// new generation, retire the available instances of the old one, refill.
func (s *fakeSource) update(t testing.TB, p *instancePool) {
	t.Helper()
	s.img.Store(&image{})
	p.retireStale()
	if err := p.fill(); err != nil {
		t.Fatal(err)
	}
}

// assertCurrent checks a quiet pool: min instances, all available and all of
// the current generation, the ones waiting in handoff included.
func assertCurrent(t *testing.T, p *instancePool, s *fakeSource) {
	t.Helper()
	idle := p.takeIdle()
	if len(idle) != p.min || p.len() != p.min || int(p.size.Load()) != p.min {
		t.Fatalf("%d available, %d listed, size %d; want %d", len(idle), p.len(), p.size.Load(), p.min)
	}
	for _, inst := range idle {
		if !s.current(inst) {
			t.Fatal("an old-generation instance is still pooled")
		}
		p.put(inst)
	}
}

// An update that lands between put's generation check and the release finds
// the instance busy and leaves it to put, which must not pool it. With a
// getter in the blocking path, the instance goes to handoff instead of idle.
func TestPoolPutRacingUpdateRetiresInstance(t *testing.T) {
	for name, waiting := range map[string]int32{"idle": 0, "handoff": 1} {
		t.Run(name, func(t *testing.T) {
			p, s := newFakePool(2, 4, time.Hour, nil)
			inst := mustGet(t, p)
			s.afterReusable = func() { s.update(t, p) }
			p.waiting.Add(waiting) // a getter that ends up served otherwise
			p.put(inst)
			p.waiting.Add(-waiting)
			assertCurrent(t, p, s)
		})
	}
}

// The replacement that discard spawns for blocked getters may be spawned from
// the image of a generation that an update replaces meanwhile.
func TestPoolReplacementRacingUpdateIsNotPooled(t *testing.T) {
	for name, stillWaiting := range map[string]bool{"idle": false, "handoff": true} {
		t.Run(name, func(t *testing.T) {
			p, s := newFakePool(2, 4, time.Hour, nil)
			inst := mustGet(t, p)
			inst.trapped = true
			p.waiting.Add(1)
			s.afterSpawn = func() {
				s.update(t, p)
				if !stillWaiting {
					p.waiting.Add(-1)
				}
			}
			p.put(inst)
			if stillWaiting {
				p.waiting.Add(-1)
			}
			assertCurrent(t, p, s)
		})
	}
}

// An instance left in handoff (its getter was served otherwise) is not idle;
// an update retires it all the same.
func TestPoolUpdateRetiresInstanceLeftInHandoff(t *testing.T) {
	p, s := newFakePool(2, 4, time.Hour, nil)
	inst := mustGet(t, p)
	p.waiting.Add(1)
	p.put(inst)
	p.waiting.Add(-1)
	if len(p.handoff) != 1 {
		t.Fatalf("%d instances in handoff, want 1", len(p.handoff))
	}
	s.update(t, p)
	assertCurrent(t, p, s)
}

func flagConfig(v string) string {
	return fmt.Sprintf(`{"flags":{"f":{"state":"ENABLED","defaultVariant":"off",
		"variants":{"on":%q,"off":"off"},
		"targeting":{"if":[{"==":[{"var":"tier"},"premium"]},"on",null]}}}}`, v)
}

// Evaluations from more goroutines than instances, while UpdateState swaps
// configurations: every result belongs to one of the configurations (no
// instance mixes generations), and the pool stays within its bounds.
func TestPoolEvaluateDuringUpdateState(t *testing.T) {
	for _, opts := range [][]Option{{WithPermissiveValidation(), WithCompileCache(false)}, {WithPermissiveValidation(), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Close() })
		if upd := e.UpdateState(flagConfig("A")); !upd.Success {
			t.Fatal(upd.Error)
		}
		var stop atomic.Bool
		var wg sync.WaitGroup
		var bad atomic.Value
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx := map[string]interface{}{"tier": "premium"}
				for !stop.Load() {
					if v := resolveString(e, "f", ctx, "default"); v != "A" && v != "B" {
						bad.Store(v)
					}
				}
			}()
		}
		for i := 0; i < 50; i++ {
			v := "A"
			if i%2 == 1 {
				v = "B"
			}
			done := make(chan *UpdateStateResult, 1)
			go func() { done <- e.UpdateState(flagConfig(v)) }()
			select {
			case res := <-done:
				if !res.Success {
					t.Fatal(res.Error)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("UpdateState starved under evaluation load")
			}
			if n := e.pool.len(); n > e.pool.max {
				t.Fatalf("pool size %d above its maximum", n)
			}
		}
		stop.Store(true)
		wg.Wait()
		if v := bad.Load(); v != nil {
			t.Fatalf("unexpected value %v", v)
		}
		// Once quiet, only the current generation is pooled.
		for _, inst := range e.pool.takeIdle() {
			if inst.image != e.cache.Load().image {
				t.Fatal("an old-generation instance is still pooled")
			}
			e.pool.put(inst)
		}
	}
}

// A rejected configuration is a result with Success false in both modes, and
// leaves the current generation serving, on the same instances.
func TestPoolFailedUpdateKeepsGeneration(t *testing.T) {
	for name, opts := range map[string][]Option{"stateful": {WithCompileCache(false)}, "compile-cache": nil} {
		t.Run(name, func(t *testing.T) { testFailedUpdateKeepsGeneration(t, opts) })
	}
}

func testFailedUpdateKeepsGeneration(t *testing.T, opts []Option) {
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if r := e.UpdateState(flagConfig("A")); !r.Success {
		t.Fatalf("UpdateState: %+v %v", r, r.Error)
	}
	before := e.cache.Load()
	instances := append([]*wasmInstance(nil), e.pool.instances()...)
	premium := map[string]interface{}{"tier": "premium"}

	for _, config := range []string{
		`{"flags":{"f":{"state":"BOGUS"}}}`, // rejected by validation (strict)
		`not json`,
	} {
		r := e.UpdateState(config)
		if r.Success || r.Error == "" {
			t.Fatalf("%s: %+v %v, want a rejected result", config, r, r.Error)
		}
		if e.cache.Load() != before {
			t.Fatalf("%s: the generation changed", config)
		}
		if v := resolveString(e, "f", premium, "default"); v != "A" {
			t.Fatalf("%s: got %q after a failed update, want A", config, v)
		}
	}
	for i, inst := range e.pool.instances() {
		if inst != instances[i] {
			t.Fatal("a failed update replaced pool instances")
		}
	}
}

// trapFn calls the real evaluation export with a context pointer outside
// linear memory, so the guest traps (out of bounds memory access) without a
// change to the core.
type trapFn struct{ api.Function }

func (f trapFn) CallWithStack(ctx context.Context, stack []uint64) error {
	// evaluate_by_index_bin and eval_cached_bin: (index|hash, context_ptr,
	// context_len, timestamp).
	stack[1], stack[2] = 0xFFFF_FF00, 0x1000
	return f.Function.CallWithStack(ctx, stack)
}

// A call that traps returns an error for that call (GENERAL in the flagd-api
// methods); the instance is retired, never pooled, and the next evaluation
// succeeds on a fresh instance.
func TestPoolTrapRetiresInstance(t *testing.T) {
	modes := map[string][]Option{
		"stateful":      {WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)},
		"compile-cache": {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)},
	}
	for name, opts := range modes {
		t.Run(name, func(t *testing.T) {
			e, err := NewFlagEvaluator(opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { e.Close() })
			if r := e.UpdateState(flagConfig("A")); !r.Success {
				t.Fatalf("UpdateState: %+v %v", r, r.Error)
			}
			premium := map[string]interface{}{"tier": "premium"}
			// Warm the compile cache, so the trap hits eval_cached_bin.
			if v := resolveString(e, "f", premium, "default"); v != "A" {
				t.Fatalf("got %q, want A", v)
			}

			inst := mustGet(t, e.pool)
			inst.evalByIndexBinFn = trapFn{inst.evalByIndexBinFn}
			if inst.evalCachedBinFn != nil {
				inst.evalCachedBinFn = trapFn{inst.evalCachedBinFn}
			}
			e.pool.put(inst)
			retired := e.retired.Load()

			res := e.EvaluateFlag("f", premium)
			if res.ErrorCode != ErrorGeneral || res.Reason != ReasonError || !strings.Contains(res.ErrorMessage, "out of bounds") {
				t.Fatalf("trapping call: %+v, want a GENERAL result for an out of bounds trap", res)
			}
			if e.retired.Load() != retired+1 {
				t.Fatal("the trapped instance was not retired")
			}
			// Replaced by the evaluation that trapped, before any other.
			if list := e.pool.instances(); len(list) != 1 || list[0] == inst || !list[0].idle.Load() {
				t.Fatal("the trapped instance was not replaced at once")
			}
			_, _, reason, _, apiErr := e.ResolveStringValue(context.Background(), "f", premium)
			if apiErr != nil || reason != ReasonTargetingMatch {
				t.Fatalf("next evaluation: reason %q, err %v", reason, apiErr)
			}
			if v := resolveString(e, "f", premium, "default"); v != "A" {
				t.Fatalf("next evaluation: got %q, want A", v)
			}
			next := e.pool.instances()
			if len(next) != 1 || next[0] == inst {
				t.Fatal("no fresh instance after the trap")
			}
		})
	}
}

// A trap reported through the flagd-api methods is a GENERAL error (stateful
// mode: the trap is injected into evaluate_by_index_bin).
func TestPoolTrapIsGeneralError(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if upd := e.UpdateState(flagConfig("A")); !upd.Success {
		t.Fatal(upd.Error)
	}
	inst := mustGet(t, e.pool)
	inst.evalByIndexBinFn = trapFn{inst.evalByIndexBinFn}
	e.pool.put(inst)
	_, _, reason, _, err := e.ResolveStringValue(context.Background(), "f", map[string]interface{}{"tier": "premium"})
	var rerr *ResolutionError
	if reason != ReasonError || !errors.As(err, &rerr) || rerr.code != ErrorGeneral {
		t.Fatalf("reason %q, err %v; want ERROR and a GENERAL error", reason, err)
	}
}

// Spawned instances evaluate like the loading instance, and the evaluator
// shrinks to its minimum when idle (stateful mode: every instance holds the
// flag state and evaluates by index).
func TestPoolEvaluatorGrowsAndShrinks(t *testing.T) {
	var clock atomic.Int64
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(3), WithIdleTimeout(time.Second), withClock(clock.Load), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if upd := e.UpdateState(flagConfig("A")); !upd.Success {
		t.Fatal(upd.Error)
	}
	held := []*wasmInstance{mustGet(t, e.pool), mustGet(t, e.pool), mustGet(t, e.pool)}
	for _, inst := range held {
		e.pool.put(inst)
	}
	if n := e.pool.len(); n != 3 {
		t.Fatalf("pool size %d, want 3", n)
	}
	// Every instance, spawned or not, evaluates the current generation.
	premium := map[string]interface{}{"tier": "premium"}
	for _, inst := range e.pool.takeIdle() {
		res := new(EvaluationResult)
		snap := e.cache.Load()
		ctx, _ := appendFullContext(nil, premium)
		idx := snap.flagIndex["f"]
		if err := evaluateByIndexBin(e.ctx, inst, idx, snap.binTable[idx], ctx, res); err != nil || res.Value != "A" {
			t.Fatalf("instance %p: %+v %v", inst, res, err)
		}
		e.pool.put(inst)
	}
	clock.Add(int64(2 * time.Second))
	e.pool.put(mustGet(t, e.pool))
	if n := e.pool.len(); n != 1 {
		t.Fatalf("pool size %d after idle, want 1", n)
	}
}

// Compile-cache mode: the recycle reference is the larger of the setup
// snapshot and the memory prepare_flags needed, so an instance holding a
// large configuration's compile cache is kept, and only one above twice that
// reference (plus validationAllowance) is retired.
func TestPoolCompileCacheRecycleReference(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(true))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	setup := e.cache.Load().recyclePages

	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < 2000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":"on-%d","off":"off"},"targeting":{"if":[{"==":[{"var":"tier"},"premium-%d"]},"on",null]}}`, i, i, i)
	}
	b.WriteString(`}}`)
	if r := e.UpdateState(b.String()); !r.Success {
		t.Fatalf("UpdateState: %v", r.Error)
	}
	ref := e.cache.Load().recyclePages
	t.Logf("setup %d pages, prepare_flags %d pages", setup, ref)
	if ref <= setup {
		t.Fatalf("recycle reference %d pages, want more than the setup's %d", ref, setup)
	}

	// putAt grows the pool's instance to pages and returns it; it reports
	// whether the pool kept it.
	putAt := func(pages uint32) bool {
		t.Helper()
		inst := mustGet(t, e.pool)
		mem := inst.module.Memory()
		if have := mem.Size() / wasmPageSize; have < pages {
			if _, ok := mem.Grow(pages - have); !ok {
				t.Fatalf("grow to %d pages failed", pages)
			}
		}
		retired := e.retired.Load()
		e.pool.put(inst)
		return e.retired.Load() == retired
	}
	if !putAt(setup * 3 / 2) {
		t.Fatal("an instance at 1.5x the setup size was recycled")
	}
	if !putAt(2*setup + 1) {
		t.Fatal("an instance above 2x the setup size but within 2x the prepare_flags size was recycled")
	}
	if putAt(2*ref + validationAllowance/wasmPageSize + 1) {
		t.Fatal("an instance above 2x the recycle reference plus the validation allowance was kept")
	}
	if v := resolveString(e, "flag-7", map[string]interface{}{"tier": "premium-7"}, "default"); v != "on-7" {
		t.Fatalf("after the recycle: got %q", v)
	}
}

// Close does not wait for instances that are checked out.
func TestPoolCloseWithInstanceInUse(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2))
	if err != nil {
		t.Fatal(err)
	}
	held := mustGet(t, e.pool)
	done := make(chan error, 1)
	go func() { done <- e.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked on a checked-out instance")
	}
	_ = held
}

func TestPoolDefaultMax(t *testing.T) {
	want := max(runtime.GOMAXPROCS(0), defaultPoolMin)
	e, err := NewFlagEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.pool.min != defaultPoolMin || e.pool.max != want {
		t.Fatalf("default pool bounds %d..%d, want %d..%d", e.pool.min, e.pool.max, defaultPoolMin, want)
	}
}

func TestPoolDefaultMaxFollowsGOMAXPROCS(t *testing.T) {
	prev := runtime.GOMAXPROCS(3)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	e, err := NewFlagEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.pool.max != 3 {
		t.Fatalf("default pool max %d with GOMAXPROCS 3, want 3", e.pool.max)
	}
}

package evaluator

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fakeInstances(n int) []*wasmInstance {
	insts := make([]*wasmInstance, n)
	for i := range insts {
		insts[i] = &wasmInstance{}
	}
	return insts
}

// A goroutine that keeps evaluating keeps getting the instance it returned
// (the per-P hint), instead of cycling through the pool.
func TestPoolPrefersInstanceReturnedLast(t *testing.T) {
	p := newInstancePool(fakeInstances(8))
	last := p.get()
	p.put(last)
	same := 0
	const n = 1000
	for k := 0; k < n; k++ {
		inst := p.get()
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
	p := newInstancePool(fakeInstances(2))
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

// get blocks while every instance is checked out and wakes on put.
func TestPoolGetBlocksUntilPut(t *testing.T) {
	p := newInstancePool(fakeInstances(1))
	a := p.get()
	got := make(chan *wasmInstance)
	go func() { got <- p.get() }()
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

// A blocked getter (UpdateState draining the pool) is served before
// goroutines that keep returning and re-taking instances.
func TestPoolBlockedGetterIsNotStarved(t *testing.T) {
	const size, workers = 4, 16
	p := newInstancePool(fakeInstances(size))
	var stop atomic.Bool
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				p.put(p.get())
			}
		}()
	}
	defer func() { stop.Store(true); wg.Wait() }()

	for round := 0; round < 20; round++ {
		done := make(chan []*wasmInstance)
		go func() {
			all := make([]*wasmInstance, size)
			for i := range all {
				all[i] = p.get()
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

// No instance is ever held by two goroutines, and none is lost.
func TestPoolExclusiveUse(t *testing.T) {
	const size, workers, iters = 4, 16, 2000
	insts := fakeInstances(size)
	p := newInstancePool(insts)
	inUse := make(map[*wasmInstance]*atomic.Int32, size)
	for _, i := range insts {
		inUse[i] = new(atomic.Int32)
	}
	var wg sync.WaitGroup
	var errs atomic.Int32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < iters; n++ {
				i := p.get()
				if inUse[i].Add(1) != 1 {
					errs.Add(1)
				}
				inUse[i].Add(-1)
				p.put(i)
			}
		}()
	}
	wg.Wait()
	if errs.Load() != 0 {
		t.Fatalf("%d concurrent double checkouts", errs.Load())
	}
	for range insts {
		if p.tryGet() == nil {
			t.Fatal("an instance was lost")
		}
	}
}

// Evaluations from more goroutines than instances, while UpdateState swaps
// configurations: every result belongs to one of the configurations, and
// UpdateState (which drains the whole pool) is not starved.
func TestPoolEvaluateDuringUpdateState(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolSize(4))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	config := func(v string) string {
		return fmt.Sprintf(`{"flags":{"f":{"state":"ENABLED","defaultVariant":"off",
			"variants":{"on":%q,"off":"off"},
			"targeting":{"if":[{"==":[{"var":"tier"},"premium"]},"on",null]}}}}`, v)
	}
	if _, err := e.UpdateState(config("A")); err != nil {
		t.Fatal(err)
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
				if v := e.EvaluateString("f", ctx, "default"); v != "A" && v != "B" {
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
		done := make(chan error, 1)
		go func() { _, err := e.UpdateState(config(v)); done <- err }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("UpdateState starved under evaluation load")
		}
	}
	stop.Store(true)
	wg.Wait()
	if v := bad.Load(); v != nil {
		t.Fatalf("unexpected value %v", v)
	}
}

// Close does not wait for instances that are checked out.
func TestPoolCloseWithInstanceInUse(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolSize(2))
	if err != nil {
		t.Fatal(err)
	}
	held := e.pool.get()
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

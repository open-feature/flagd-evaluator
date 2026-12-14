package evaluator

import (
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// wholeOnly makes the next update load the whole configuration (test
// helper): the current generation keeps no reuse tokens.
func (e *FlagEvaluator) wholeOnly() {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()
	e.cache.Load().tokens = nil
}

// A stateful evaluator updated incrementally (#330) reports the changed
// flags a whole load reports and answers every flag as a fresh evaluator
// loaded with the same configuration; a rejected update keeps the
// generation serving.
func TestStatefulIncrementalMatchesWhole(t *testing.T) {
	for _, permissive := range []bool{false, true} {
		opts := []Option{WithPoolMin(2), WithPoolMax(2), WithCompileCache(false)}
		if permissive {
			opts = append(opts, WithPermissiveValidation())
		}
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		whole, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		r := rand.New(rand.NewSource(330))
		f := newIncFlags(60)
		for step := 0; step < 24; step++ {
			if step > 0 {
				f.mutate(r)
			}
			cfg := f.config()
			if step%7 == 6 {
				// A rejected configuration in both modes (an unknown
				// default variant).
				bad := `{"flags":{"x":{"state":"ENABLED","defaultVariant":"nope","variants":{"a":1}}}}`
				gen := e.cache.Load().generation
				if res := e.UpdateState(bad); res.Success {
					t.Fatalf("step %d: a bad configuration loaded", step)
				}
				if e.cache.Load().generation != gen {
					t.Fatalf("step %d: a rejection changed the generation", step)
				}
			}
			whole.wholeOnly()
			got, want := e.UpdateState(cfg), whole.UpdateState(cfg)
			if !got.Success || !want.Success {
				t.Fatalf("step %d: update failed: %q / %q", step, got.Error, want.Error)
			}
			if !reflect.DeepEqual(got.ChangedFlags, want.ChangedFlags) {
				t.Fatalf("step %d: changed flags %v, whole load %v", step, got.ChangedFlags, want.ChangedFlags)
			}
			fresh, err := NewFlagEvaluator(append(opts[:len(opts):len(opts)], WithPoolMin(1), WithPoolMax(1))...)
			if err != nil {
				t.Fatal(err)
			}
			if res := fresh.UpdateState(cfg); !res.Success {
				t.Fatal(res.Error)
			}
			for _, ctx := range incContexts {
				for _, k := range f.keys() {
					if a, b := e.EvaluateFlag(k, ctx), fresh.EvaluateFlag(k, ctx); !reflect.DeepEqual(a, b) {
						t.Fatalf("step %d, flag %s, context %v:\n incremental %+v\n fresh       %+v", step, k, ctx, a, b)
					}
				}
				if a, b := e.EvaluateAll(ctx), fresh.EvaluateAll(ctx); !reflect.DeepEqual(a, b) {
					t.Fatalf("step %d: EvaluateAll differs", step)
				}
			}
			if a, b := e.FlagSetMetadata(), fresh.FlagSetMetadata(); !reflect.DeepEqual(a, b) {
				t.Fatalf("step %d: flag-set metadata %v, fresh %v", step, a, b)
			}
			fresh.Close()
		}
		if n := e.incrementalLoads.Load(); n < 10 {
			t.Fatalf("only %d of 24 updates were incremental", n)
		}
		if n := whole.incrementalLoads.Load(); n != 0 {
			t.Fatalf("%d updates of the whole-load evaluator were incremental", n)
		}
		e.Close()
		whole.Close()
	}
}

// An incremental load whose image would be larger than the last whole
// load's is dropped: the update loads the whole configuration, so a
// generation never holds more than a whole load does.
func TestStatefulIncrementalPageGuard(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := newIncFlags(50)
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	whole := e.cache.Load().wholePages
	f.ver[7]++
	if res := e.UpdateState(f.config()); !res.Success || len(res.ChangedFlags) != 1 {
		t.Fatalf("%+v", res)
	}
	if e.incrementalLoads.Load() != 1 || e.cache.Load().image.pages > whole {
		t.Fatalf("incremental loads %d, pages %d of %d", e.incrementalLoads.Load(), e.cache.Load().image.pages, whole)
	}
	// Pretend the last whole load was smaller than any image.
	e.updateMu.Lock()
	e.cache.Load().wholePages = 1
	e.updateMu.Unlock()
	f.ver[8]++
	if res := e.UpdateState(f.config()); !res.Success || !reflect.DeepEqual(res.ChangedFlags, []string{"flag-8"}) {
		t.Fatalf("%+v", res)
	}
	if n := e.incrementalLoads.Load(); n != 1 {
		t.Fatalf("the guard kept an incremental load (%d)", n)
	}
	if snap := e.cache.Load(); snap.wholePages != snap.image.pages {
		t.Fatalf("whole load: wholePages %d, image %d", snap.wholePages, snap.image.pages)
	}
}

// A sync that removes most flags is loaded whole: WASM memory never
// shrinks, so an incremental copy would keep the larger set's size. The
// generation then takes what a whole load of the remaining flags takes.
func TestStatefulIncrementalShrinkingSet(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := newIncFlags(3000)
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	big := e.cache.Load().image.pages
	// A few removals stay incremental.
	for i := 0; i < 30; i++ {
		f.removed[i] = true
	}
	if res := e.UpdateState(f.config()); !res.Success || len(res.ChangedFlags) != 30 {
		t.Fatalf("%+v", res)
	}
	if n := e.incrementalLoads.Load(); n != 1 {
		t.Fatalf("incremental loads %d, want 1", n)
	}
	// Then 90% go: below 3/4 of the whole load's count, loaded whole.
	for i := 300; i < 3000; i++ {
		f.removed[i] = true
	}
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	fresh, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if res := fresh.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	got, want := e.cache.Load().image.pages, fresh.cache.Load().image.pages
	t.Logf("3,000 flags: %d pages; 270 left: %d pages, a whole load of them %d", big, got, want)
	if got > want || got >= big {
		t.Fatalf("after the shrink: %d pages, a whole load %d (before %d)", got, want, big)
	}
	for _, ctx := range incContexts {
		if a, b := e.EvaluateAll(ctx), fresh.EvaluateAll(ctx); !reflect.DeepEqual(a, b) {
			t.Fatal("EvaluateAll differs after the shrink")
		}
	}
}

// Evaluations running during incremental syncs (EvaluateFlag in four
// goroutines, EvaluateAll in two) see one generation or the other: every
// result is that of a configuration that was served, none is an error, and
// EvaluateAll always has every flag.
func TestStatefulIncrementalConcurrent(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(2), WithPoolMax(4), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	// flag-0 (static) carries the version: each sync changes it and a few
	// targeting flags.
	f := newIncFlags(200)
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	var evals atomic.Int64
	errs := make(chan string, 8)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ctx := incContexts[g%len(incContexts)]
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, k := range []string{"flag-0", "flag-1", "flag-3", "flag-7", "flag-199"} {
					r := e.EvaluateFlag(k, ctx)
					if r.Reason == "ERROR" {
						select {
						case errs <- k + ": " + r.ErrorMessage:
						default:
						}
						return
					}
					evals.Add(1)
				}
			}
		}(g)
	}
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			ctx := incContexts[g%len(incContexts)]
			for {
				select {
				case <-stop:
					return
				default:
				}
				all := e.EvaluateAll(ctx)
				if len(all) != 200 {
					select {
					case errs <- fmt.Sprintf("EvaluateAll: %d flags", len(all)):
					default:
					}
					return
				}
				for k, r := range all {
					if r.Reason == "ERROR" {
						select {
						case errs <- "EvaluateAll " + k + ": " + r.ErrorMessage:
						default:
						}
						return
					}
				}
				evals.Add(int64(len(all)))
			}
		}(g)
	}
	r := rand.New(rand.NewSource(7))
	for step := 0; step < 40; step++ {
		f.ver[0]++
		for n := 0; n < 3; n++ {
			f.ver[1+r.Intn(199)]++
		}
		if res := e.UpdateState(f.config()); !res.Success {
			t.Fatal(res.Error)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	if n := e.incrementalLoads.Load(); n < 35 {
		t.Fatalf("only %d of 40 syncs were incremental", n)
	}
	if v := e.EvaluateFlag("flag-0", nil).Value; v != float64(41) && v != int64(41) && v != 41 {
		t.Fatalf("flag-0 = %v after 40 syncs", v)
	}
	t.Logf("%d evaluations during 40 syncs", evals.Load())
}

// collectRetired forces a GC once incremental updates retired the share of
// the live heap since the last one it forced; WithoutMemoryRelease turns it
// off.
func TestCollectRetired(t *testing.T) {
	defer func(old uint64) { retiredGCShare = old }(retiredGCShare)
	retiredGCShare = 50 // the test's share: half the live heap
	runtime.GC()
	half := liveHeap() / 2
	if half == 0 {
		t.Skip("no live heap reported")
	}
	e := &FlagEvaluator{}
	e.collectRetired(half / 3)
	e.collectRetired(half / 3)
	if n := e.forcedGCs.Load(); n != 0 {
		t.Fatalf("forced %d GCs below the share", n)
	}
	e.collectRetired(half/3 + half/10)
	if n := e.forcedGCs.Load(); n != 1 {
		t.Fatalf("forced %d GCs at the share, want 1", n)
	}
	if e.retiredSinceGC != 0 {
		t.Fatalf("count not reset: %d", e.retiredSinceGC)
	}
	off := &FlagEvaluator{noMemoryRelease: true}
	off.collectRetired(1 << 40)
	if n := off.forcedGCs.Load(); n != 0 {
		t.Fatalf("WithoutMemoryRelease: forced %d GCs", n)
	}
}

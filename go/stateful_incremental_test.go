package evaluator

import (
	"math/rand"
	"reflect"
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

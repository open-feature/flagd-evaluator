package evaluator

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// incFlags is a flag set for the incremental update tests (#274): flag i
// exists unless removed, and its definition depends on ver[i].
type incFlags struct {
	ver       []int
	removed   map[int]bool
	evaluator string // the $evaluators rule's value
	set       string // flag-set metadata
}

func newIncFlags(n int) *incFlags {
	return &incFlags{ver: make([]int, n), removed: map[int]bool{}, evaluator: "admin", set: "s1"}
}

func (f *incFlags) config() string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"$evaluators":{"isAdmin":{"==":[{"var":"role"},%q]}},"flags":{`, f.evaluator)
	first := true
	for i, v := range f.ver {
		if f.removed[i] {
			continue
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		switch i % 6 {
		case 0:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":%d,"off":0}}`, i, v+1)
		case 1:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"in":[{"var":"email"},["a%d@x.io","b@x.io"]]},"on","off"]},"metadata":{"v":%d}}`, i, v, v)
		case 2:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",%d],["green",50]]}}`, i, 10+v)
		case 3:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"no","variants":{"yes":"Y","no":"N"},"targeting":{"if":[{"$ref":"isAdmin"},"yes",{"sem_ver":[{"var":"version"},">=","1.%d.0"]},"yes",null]}}`, i, v)
		case 4:
			fmt.Fprintf(&b, `"flag-%d":{"state":"DISABLED","defaultVariant":"off","variants":{"on":%d,"off":0}}`, i, v+1)
		case 5:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"a","variants":{"a":"A","b":"B"},"targeting":{"if":[{"==":[%d,%d]},"b","a"]}}`, i, v%2, 0)
		}
	}
	fmt.Fprintf(&b, `},"metadata":{"flagSetId":%q}}`, f.set)
	return b.String()
}

func (f *incFlags) keys() []string {
	keys := []string{"missing"}
	for i := range f.ver {
		keys = append(keys, fmt.Sprintf("flag-%d", i))
	}
	return keys
}

// mutate changes the flag set the way a sync does: some definitions, a
// removed or restored flag, now and then the $evaluators or the metadata.
func (f *incFlags) mutate(r *rand.Rand) {
	for n := r.Intn(4); n >= 0; n-- {
		f.ver[r.Intn(len(f.ver))]++
	}
	if r.Intn(3) == 0 {
		i := r.Intn(len(f.ver))
		f.removed[i] = !f.removed[i]
	}
	switch r.Intn(8) {
	case 0:
		f.evaluator += "x"
	case 1:
		f.set += "x"
	}
}

var incContexts = []map[string]interface{}{
	{},
	{"targetingKey": "u-1", "role": "admin", "email": "a3@x.io", "version": "1.4.0"},
	{"targetingKey": "u-2", "email": "b@x.io", "version": "1.0.1"},
}

// An evaluator updated incrementally answers every flag as a fresh one
// loaded with the same configuration, and reports the changed flags the
// stateful mode reports.
func TestIncrementalUpdateMatchesFresh(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(2), WithPoolMax(2))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	stateful, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()

	r := rand.New(rand.NewSource(274))
	f := newIncFlags(40)
	for step := 0; step < 14; step++ {
		if step > 0 {
			f.mutate(r)
		}
		cfg := f.config()
		got := e.UpdateState(cfg)
		want := stateful.UpdateState(cfg)
		if !got.Success || !want.Success {
			t.Fatalf("step %d: update failed: %q / %q", step, got.Error, want.Error)
		}
		if !reflect.DeepEqual(got.ChangedFlags, want.ChangedFlags) {
			t.Fatalf("step %d: changed flags %v, stateful mode %v", step, got.ChangedFlags, want.ChangedFlags)
		}
		fresh, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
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
}

// instanceCalls returns the WASM calls made so far on each idle instance
// (test helper).
func (e *FlagEvaluator) instanceCalls() []uint64 {
	var calls []uint64
	for _, inst := range e.pool.takeIdle() {
		calls = append(calls, inst.calls)
		e.pool.put(inst)
	}
	return calls
}

// After an update that changes one flag, the instances keep the compiled
// flags that did not change: evaluating them compiles nothing.
func TestIncrementalUpdateKeepsCompiledFlags(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := newIncFlags(60)
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	keys := f.keys()
	ctx := incContexts[1]
	evalAll := func() uint64 {
		before := e.instanceCalls()[0]
		for _, k := range keys {
			e.EvaluateFlag(k, ctx)
		}
		return e.instanceCalls()[0] - before
	}
	evalAll() // compiles every targeting flag
	hits := evalAll()
	cached := e.CompileCacheLen()

	f.ver[1]++ // a targeting flag
	res := e.UpdateState(f.config())
	if !res.Success || !reflect.DeepEqual(res.ChangedFlags, []string{"flag-1"}) {
		t.Fatalf("update: %+v", res)
	}
	// One flag compiled again: more calls than all hits, but only by one
	// compile (the forget_cached call and the compile's own calls).
	if got := evalAll(); got <= hits || got > hits+5 {
		t.Fatalf("after the update: %d calls, %d when all are cached", got, hits)
	}
	if got := evalAll(); got != hits {
		t.Fatalf("second pass: %d calls, want %d", got, hits)
	}
	if got := e.CompileCacheLen(); got != cached {
		t.Fatalf("cache holds %d flags, want %d", got, cached)
	}

	// A removed flag is forgotten.
	f.removed[1] = true
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	evalAll()
	if got := e.CompileCacheLen(); got != cached-1 {
		t.Fatalf("cache holds %d flags after a removal, want %d", got, cached-1)
	}
}

// PrepareFlagsFrom returns the previous value of every unchanged flag, new
// values for changed and added flags, and no value for removed ones; the
// values evaluate as PrepareFlags' do.
func TestPrepareFlagsFrom(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(2))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := newIncFlags(30)
	prev, err := e.PrepareFlagsFrom(nil, f.config())
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(7))
	for step := 0; step < 10; step++ {
		f.mutate(r)
		cfg := f.config()
		got, err := e.PrepareFlagsFrom(prev, cfg)
		if err != nil {
			t.Fatal(err)
		}
		want, err := e.PrepareFlags(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("step %d: %d values, want %d", step, len(got), len(want))
		}
		for k, w := range want {
			g, ok := got[k]
			if !ok || !g.Same(w) || g.Key() != k {
				t.Fatalf("step %d: flag %s not the same as PrepareFlags'", step, k)
			}
			for _, ctx := range incContexts {
				if a, b := e.EvaluatePrepared(g, ctx), e.EvaluatePrepared(w, ctx); !reflect.DeepEqual(a, b) {
					t.Fatalf("step %d, flag %s: %+v, want %+v", step, k, a, b)
				}
			}
		}
		prev = got
	}

	// One changed flag of an otherwise unchanged set: every other value is
	// the previous one.
	f.ver[3]++
	got, err := e.PrepareFlagsFrom(prev, f.config())
	if err != nil {
		t.Fatal(err)
	}
	var fresh []string
	for k, g := range got {
		if p := prev[k]; p.pre != g.pre || p.entry.bin != g.entry.bin {
			fresh = append(fresh, k)
		}
	}
	sort.Strings(fresh)
	if !reflect.DeepEqual(fresh, []string{"flag-3"}) {
		t.Fatalf("prepared again: %v, want [flag-3]", fresh)
	}
}

// Evaluations during incremental updates see one generation or the other
// (never an error), and leave no compiled flag of an old generation behind.
func TestIncrementalUpdateConcurrent(t *testing.T) {
	const pool = 4
	e, err := NewFlagEvaluator(WithPoolMin(pool), WithPoolMax(pool))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	f := newIncFlags(60)
	if res := e.UpdateState(f.config()); !res.Success {
		t.Fatal(res.Error)
	}
	keys := f.keys()

	var stop atomic.Bool
	var failures atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				ctx := incContexts[i%len(incContexts)]
				if g%2 == 0 {
					for _, res := range e.EvaluateAll(ctx) {
						if res.ErrorCode != "" && res.ErrorCode != ErrorFlagNotFound {
							failures.Add(1)
						}
					}
					continue
				}
				res := e.EvaluateFlag(keys[i%len(keys)], ctx)
				if res.ErrorCode != "" && res.ErrorCode != ErrorFlagNotFound {
					failures.Add(1)
				}
			}
		}(g)
	}
	r := rand.New(rand.NewSource(1))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mutate(r)
		if res := e.UpdateState(f.config()); !res.Success {
			t.Fatal(res.Error)
		}
	}
	stop.Store(true)
	wg.Wait()
	if n := failures.Load(); n > 0 {
		t.Fatalf("%d evaluations failed during updates", n)
	}

	// Every instance compiles every current flag once more: what its cache
	// then holds is exactly the current flags.
	if err := e.EvaluateOnEveryInstance(keys, incContexts[1]); err != nil {
		t.Fatal(err)
	}
	snap := e.cache.Load()
	insts := len(e.instanceCalls())
	if got, want := e.CompileCacheLen(), insts*len(snap.cacheFlags); got != want {
		t.Fatalf("instances hold %d compiled flags, want %d (%d instances × %d flags)", got, want, insts, len(snap.cacheFlags))
	}
}

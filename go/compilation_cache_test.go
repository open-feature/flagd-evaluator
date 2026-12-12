package evaluator

import (
	"context"
	"os"
	"sync"
	"testing"

	"github.com/tetratelabs/wazero"
)

// compilationCacheConfig has one targeting flag: it is evaluated in WASM, so it
// exercises the compiled module (static flags are answered on the host).
const compilationCacheConfig = `{
	"flags": {
		"color": {
			"state": "ENABLED",
			"defaultVariant": "red",
			"variants": {"red": "red", "blue": "blue"},
			"targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "blue", "red"]}
		}
	}
}`

// newCacheTestEvaluator creates an evaluator with opts and the targeting
// configuration loaded, closed with the test.
func newCacheTestEvaluator(t *testing.T, opts ...Option) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatalf("NewFlagEvaluator: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	if res := e.UpdateState(compilationCacheConfig); !res.Success {
		t.Fatalf("UpdateState: %s", res.Error)
	}
	return e
}

// assertTargeting checks that e evaluates the targeting flag in WASM.
func assertTargeting(t *testing.T, e *FlagEvaluator) {
	t.Helper()
	gold := e.EvaluateFlag("color", map[string]interface{}{"tier": "gold"})
	if gold.Value != "blue" || gold.Reason != ReasonTargetingMatch {
		t.Fatalf("gold: got %v (%s, %s)", gold.Value, gold.Reason, gold.ErrorMessage)
	}
	other := e.EvaluateFlag("color", map[string]interface{}{"tier": "silver"})
	if other.Value != "red" {
		t.Fatalf("silver: got %v (%s, %s)", other.Value, other.Reason, other.ErrorMessage)
	}
}

func TestSharedCompilationCacheSurvivesClose(t *testing.T) {
	first, err := NewFlagEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	second := newCacheTestEvaluator(t)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// The second evaluator's runtime still runs the shared code, also in
	// instances spawned after the first evaluator closed.
	assertTargeting(t, second)
	if res := second.UpdateState(compilationCacheConfig); !res.Success {
		t.Fatalf("UpdateState after the other evaluator closed: %s", res.Error)
	}
	assertTargeting(t, second)
	// A new evaluator still compiles from the cache.
	assertTargeting(t, newCacheTestEvaluator(t))
}

func TestConcurrentConstructionSharesCache(t *testing.T) {
	const n = 8
	evaluators := make([]*FlagEvaluator, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evaluators[i], errs[i] = NewFlagEvaluator()
		}()
	}
	wg.Wait()
	for i, e := range evaluators {
		if errs[i] != nil {
			t.Fatalf("evaluator %d: %v", i, errs[i])
		}
		t.Cleanup(func() { e.Close() })
	}
	var eg sync.WaitGroup
	for _, e := range evaluators {
		eg.Add(1)
		go func() {
			defer eg.Done()
			if res := e.UpdateState(compilationCacheConfig); !res.Success {
				t.Errorf("UpdateState: %s", res.Error)
				return
			}
			for range 50 {
				r := e.EvaluateFlag("color", map[string]interface{}{"tier": "gold"})
				if r.Value != "blue" {
					t.Errorf("got %v (%s)", r.Value, r.ErrorMessage)
					return
				}
			}
		}()
	}
	eg.Wait()
}

func TestCompilationCacheWithDir(t *testing.T) {
	dir := t.TempDir()
	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	e := newCacheTestEvaluator(t, WithCompilationCache(cache))
	assertTargeting(t, e)
	e.Close()
	if err := cache.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := countFiles(t, dir); n == 0 {
		t.Fatal("the on-disk cache holds no files")
	}

	// A new cache over the same directory, as in the next process.
	again, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close(context.Background()) })
	assertTargeting(t, newCacheTestEvaluator(t, WithCompilationCache(again)))
}

func TestWithoutCompilationCache(t *testing.T) {
	assertTargeting(t, newCacheTestEvaluator(t, WithoutCompilationCache()))
}

func TestCompilationCacheOptionsLastWins(t *testing.T) {
	cache := wazero.NewCompilationCache()
	var cfg evaluatorConfig
	WithCompilationCache(cache)(&cfg)
	WithoutCompilationCache()(&cfg)
	if cfg.compilationCache != nil || !cfg.noCompilationCache {
		t.Fatalf("WithoutCompilationCache after WithCompilationCache: %+v", cfg)
	}
	WithCompilationCache(cache)(&cfg)
	if cfg.compilationCache != cache || cfg.noCompilationCache {
		t.Fatalf("WithCompilationCache after WithoutCompilationCache: %+v", cfg)
	}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			n += countFiles(t, dir+"/"+entry.Name())
		} else {
			n++
		}
	}
	return n
}

// BenchmarkNewFlagEvaluator measures construction with the shared cache warm:
// the cost of every evaluator after the first in a process.
func BenchmarkNewFlagEvaluator(b *testing.B) {
	warm, err := NewFlagEvaluator()
	if err != nil {
		b.Fatal(err)
	}
	warm.Close()
	b.ResetTimer()
	for b.Loop() {
		e, err := NewFlagEvaluator()
		if err != nil {
			b.Fatal(err)
		}
		e.Close()
	}
}

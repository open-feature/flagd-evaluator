package evaluator

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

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

func TestConcurrentConstructionCompilesOnce(t *testing.T) {
	// A fresh cache: the constructions start cold, and the lock lets only
	// the first one compile.
	cache := wazero.NewCompilationCache()
	t.Cleanup(func() { cache.Close(context.Background()) })
	const n = 8
	evaluators := make([]*FlagEvaluator, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evaluators[i], errs[i] = NewFlagEvaluator(WithCompilationCache(cache))
		}()
	}
	wg.Wait()
	for i, e := range evaluators {
		if errs[i] != nil {
			t.Fatalf("evaluator %d: %v", i, errs[i])
		}
		t.Cleanup(func() { e.Close() })
		if en := e.engine.Load(); !en.callerCache {
			t.Fatalf("evaluator %d fell back to the shared cache", i)
		}
	}
	if cold := stateOf(cache).cold.Load(); cold != 1 {
		t.Fatalf("%d cold compilations, want 1", cold)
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
	// The last evaluator closed gives back the last reference.
	for _, e := range evaluators {
		e.Close()
	}
	if refs := stateOf(cache).refs.Load(); refs != 0 {
		t.Fatalf("%d references left after Close", refs)
	}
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
	entries := cacheEntries(t, dir)
	if len(entries) == 0 {
		t.Fatal("the on-disk cache holds no entries")
	}

	// A new cache over the same directory, as in the next process: the
	// module is read from disk, not compiled and written again.
	again, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close(context.Background()) })
	e2 := newCacheTestEvaluator(t, WithCompilationCache(again))
	assertTargeting(t, e2)
	if !e2.engine.Load().callerCache {
		t.Fatal("fell back to the shared cache")
	}
	after := cacheEntries(t, dir)
	if len(after) != len(entries) {
		t.Fatalf("entries: %d before, %d after", len(entries), len(after))
	}
	for path, mod := range entries {
		if !after[path].Equal(mod) {
			t.Fatalf("%s was written again: not a cache hit", path)
		}
	}
}

func TestCompilationCacheClosedEarly(t *testing.T) {
	cache := wazero.NewCompilationCache()
	e := newCacheTestEvaluator(t, WithCompilationCache(cache))
	if err := cache.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Existing instances keep evaluating; an update needs a new instance
	// and moves the evaluator to the shared cache.
	assertTargeting(t, e)
	if res := e.UpdateState(compilationCacheConfig); !res.Success {
		t.Fatalf("UpdateState after the cache was closed: %s", res.Error)
	}
	if e.engine.Load().callerCache {
		t.Fatal("still on the closed cache")
	}
	assertTargeting(t, e)
	if res := e.UpdateState(compilationCacheConfig); !res.Success {
		t.Fatalf("second UpdateState: %s", res.Error)
	}

	// A new evaluator on the closed cache: no panic, the shared cache.
	e2 := newCacheTestEvaluator(t, WithCompilationCache(cache))
	if e2.engine.Load().callerCache {
		t.Fatal("new evaluator uses the closed cache")
	}
	assertTargeting(t, e2)
}

func TestCompilationCacheCorruptEntry(t *testing.T) {
	dir := t.TempDir()
	cache, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewFlagEvaluator(WithCompilationCache(cache))
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	cache.Close(context.Background())
	for path := range cacheEntries(t, dir) {
		if err := os.WriteFile(path, []byte("garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	again, err := wazero.NewCompilationCacheWithDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close(context.Background()) })
	e2 := newCacheTestEvaluator(t, WithCompilationCache(again))
	if e2.engine.Load().callerCache {
		t.Fatal("the corrupt entry did not fail: the fallback is untested")
	}
	assertTargeting(t, e2)
}

func TestCompilationCacheReadOnlyDir(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	dir := t.TempDir()
	cache, err := wazero.NewCompilationCacheWithDir(dir) // creates the version directory
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cache.Close(context.Background()) })
	subdirs, err := os.ReadDir(dir)
	if err != nil || len(subdirs) != 1 {
		t.Fatalf("version directory: %v %v", subdirs, err)
	}
	versionDir := filepath.Join(dir, subdirs[0].Name())
	if err := os.Chmod(versionDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(versionDir, 0o700) })
	e := newCacheTestEvaluator(t, WithCompilationCache(cache))
	if e.engine.Load().callerCache {
		t.Fatal("the write did not fail: the fallback is untested")
	}
	assertTargeting(t, e)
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

// cacheEntries returns the files under dir with their modification times.
func cacheEntries(t *testing.T, dir string) map[string]time.Time {
	t.Helper()
	entries := map[string]time.Time{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entries[path] = info.ModTime()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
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

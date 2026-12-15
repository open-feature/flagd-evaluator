package evaluator

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tetratelabs/wazero"
)

// stubRelease counts releaseMemory calls for the rest of the test. The shared
// cache is warm and the pin's garbage claimed by an evaluator first, so every
// later evaluator on the shared cache is a cache hit.
func stubRelease(t *testing.T) *atomic.Int32 {
	t.Helper()
	if _, err := loadSharedEngine(); err != nil {
		t.Fatal(err)
	}
	warm, err := NewFlagEvaluator() // claims a cold pin, if it was this process's first
	if err != nil {
		t.Fatal(err)
	}
	warm.Close()
	calls := new(atomic.Int32)
	orig := releaseMemory
	releaseMemory = func() { calls.Add(1) }
	t.Cleanup(func() { releaseMemory = orig })
	return calls
}

// TestReleaseAfterCompile checks that a cold compilation returns its garbage
// to the OS once, that a cache hit does not, and that WithoutMemoryRelease
// turns the release off (#324).
func TestReleaseAfterCompile(t *testing.T) {
	calls := stubRelease(t)
	create := func(opts ...Option) {
		t.Helper()
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		e.Close()
	}

	create()
	if n := calls.Load(); n != 0 {
		t.Fatalf("a cache hit released memory %d times, want 0", n)
	}
	create(WithoutCompilationCache())
	if n := calls.Load(); n != 1 {
		t.Fatalf("a cold compilation released memory %d times, want 1", n)
	}
	create(WithoutCompilationCache(), WithoutMemoryRelease())
	if n := calls.Load(); n != 1 {
		t.Fatalf("WithoutMemoryRelease: released memory %d times in all, want still 1", n)
	}
}

// TestReleaseNotOnBusyCacheHit checks that a cache hit does not release
// memory while another goroutine allocates far more than
// releaseAfterCompile meanwhile: coldness is the cache's state, not the
// process's allocation (#324 review). On a caller's cache: on the shared
// cache a hit compiles nothing (one shared engine, #326).
func TestReleaseNotOnBusyCacheHit(t *testing.T) {
	cache := wazero.NewCompilationCache()
	t.Cleanup(func() { cache.Close(context.Background()) })
	warm, err := NewFlagEvaluator(WithCompilationCache(cache)) // keeps the module in the cache
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { warm.Close() })
	calls := stubRelease(t)

	var sink atomic.Pointer[[]byte]
	for attempt := 0; ; attempt++ {
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		started := make(chan struct{})
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				b := make([]byte, 4<<20)
				b[len(b)-1] = 1
				sink.Store(&b)
				if i == 16 {
					close(started) // 64 MiB allocated: busy
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		<-started
		before := heapAllocs()
		e, err := NewFlagEvaluator(WithCompilationCache(cache))
		allocs := heapAllocs() - before
		close(stop)
		wg.Wait()
		if err != nil {
			t.Fatal(err)
		}
		e.Close()
		if n := calls.Load(); n != 0 {
			t.Fatalf("a cache hit released memory %d times while the process allocated %d MiB, want 0", n, allocs>>20)
		}
		if allocs > 2*releaseAfterCompile {
			return // the hit ran while the process allocated well past the threshold
		}
		if attempt == 4 {
			t.Fatalf("the allocating goroutine reached only %d MiB during NewFlagEvaluator", allocs>>20)
		}
	}
}

// TestCompileInfoGarbage checks the release rule: cold and over the
// threshold.
func TestCompileInfoGarbage(t *testing.T) {
	for _, c := range []struct {
		info compileInfo
		want bool
	}{
		{compileInfo{cold: true, allocs: 120 << 20}, true},   // compiled
		{compileInfo{cold: true, allocs: 15 << 20}, false},   // on-disk cache hit
		{compileInfo{cold: false, allocs: 500 << 20}, false}, // in-memory hit, busy process
		{compileInfo{cold: true, allocs: releaseAfterCompile}, false},
	} {
		if got := c.info.garbage(); got != c.want {
			t.Errorf("%+v: garbage() = %v, want %v", c.info, got, c.want)
		}
	}
}

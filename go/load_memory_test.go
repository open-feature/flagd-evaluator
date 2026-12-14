package evaluator

import (
	"errors"
	"strings"
	"testing"
	"unsafe"
)

// TestLoaderMemory checks the reserved linear memory: it grows within the
// reservation without moving, by half past it, never past the maximum,
// and Free drops the buffer (#345).
func TestLoaderMemory(t *testing.T) {
	m := &loaderMemory{reserve: 10 * wasmPageSize, max: 100 * wasmPageSize}
	buf := m.Reallocate(2 * wasmPageSize)
	if len(buf) != 2*wasmPageSize || cap(buf) != 10*wasmPageSize {
		t.Fatalf("first allocation: len %d cap %d", len(buf), cap(buf))
	}
	buf[0], buf[len(buf)-1] = 1, 2
	base := unsafe.SliceData(buf)
	buf = m.Reallocate(10 * wasmPageSize)
	if unsafe.SliceData(buf) != base || len(buf) != 10*wasmPageSize {
		t.Fatalf("growth within the reservation moved the memory or has len %d", len(buf))
	}
	for i := 2 * wasmPageSize; i < len(buf); i++ {
		if buf[i] != 0 {
			t.Fatalf("grown byte %d is %d, want 0", i, buf[i])
		}
	}
	buf = m.Reallocate(11 * wasmPageSize)
	if len(buf) != 11*wasmPageSize || cap(buf) != 15*wasmPageSize {
		t.Fatalf("growth past the reservation: len %d cap %d, want cap %d", len(buf), cap(buf), 15*wasmPageSize)
	}
	if buf[0] != 1 || buf[2*wasmPageSize-1] != 2 {
		t.Fatal("growth past the reservation lost the contents")
	}
	if buf = m.Reallocate(90 * wasmPageSize); cap(buf) != 90*wasmPageSize {
		t.Fatalf("a grow past half the capacity: cap %d, want the size", cap(buf))
	}
	if buf = m.Reallocate(95 * wasmPageSize); cap(buf) != 100*wasmPageSize {
		t.Fatalf("capacity %d past the maximum %d", cap(buf), 100*wasmPageSize)
	}
	if m.Reallocate(101*wasmPageSize) != nil {
		t.Fatal("grew past the maximum")
	}
	m.Free()
	if m.buf != nil {
		t.Fatal("Free kept the buffer")
	}
}

// TestLoaderReserve checks the reservation: none for a small
// configuration, the default ratio without a measured load, and the last
// load scaled to the configuration otherwise.
func TestLoaderReserve(t *testing.T) {
	base := &image{pages: 100}
	baseBytes := uint64(100 * wasmPageSize)
	if r := loaderReserve(loadEstimate{}, base, minEstimatedConfig-1, 4); r != 0 {
		t.Fatalf("small configuration: reserve %d", r)
	}
	if r := loaderReserve(loadEstimate{}, base, 2<<20, 4); r != baseBytes+8<<20 {
		t.Fatalf("default ratio: reserve %d, want %d", r, baseBytes+8<<20)
	}
	last := loadEstimate{configLen: 4 << 20, pages: 100 + 160} // 10 MiB above the base
	want := baseBytes + 5<<20 + (5<<20)/16                     // half the configuration
	if r := loaderReserve(last, base, 2<<20, 4); r != want {
		t.Fatalf("scaled: reserve %d, want %d", r, want)
	}
	if r := loaderReserve(last, nil, 2<<20, 4); r != (260*wasmPageSize/2)+(260*wasmPageSize/2)/16 {
		t.Fatalf("no base image: reserve %d", r)
	}
}

// TestReleaseAfterLoad checks that a large load returns its garbage to the
// OS once, a small one does not, and WithoutMemoryRelease turns it off,
// in both modes (#345).
func TestReleaseAfterLoad(t *testing.T) {
	calls := stubRelease(t)
	large := footprintConfig(20000)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{"cache", nil},
		{"stateful", []Option{WithCompileCache(false)}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			load := func(cfg string, opts ...Option) (int32, uint64) {
				t.Helper()
				e, err := NewFlagEvaluator(append([]Option{WithPoolMin(1), WithPoolMax(1)}, append(mode.opts, opts...)...)...)
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close()
				before := calls.Load()
				if r := e.UpdateState(cfg); !r.Success {
					t.Fatal(r.Error)
				}
				return calls.Load() - before, e.loadReleases.Load()
			}
			if n, _ := load(generateFlagConfig(10)); n != 0 {
				t.Fatalf("a small load released memory %d times", n)
			}
			if n, count := load(large); n != 1 || count != 1 {
				t.Fatalf("a large load released memory %d times (counted %d), want 1", n, count)
			}
			if n, _ := load(large, WithoutMemoryRelease()); n != 0 {
				t.Fatalf("WithoutMemoryRelease: a large load released memory %d times", n)
			}
		})
	}
}

// TestLoaderReservedForNextLoad checks that a whole load records what it
// needed and that the next whole load of a configuration of that size
// runs within the reservation: its loader's memory is never reallocated
// (#345). In compile-cache mode an update after the first sends reuse
// tokens and reserves nothing; PrepareFlags prepares whole.
func TestLoaderReservedForNextLoad(t *testing.T) {
	cfg := footprintConfig(20000)
	// Changed flag-set metadata: the configuration loads whole.
	next := strings.Replace(cfg, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)
	for _, mode := range []struct {
		name   string
		opts   []Option
		last   func(e *FlagEvaluator) loadEstimate
		reload func(e *FlagEvaluator) error
	}{
		{"cache", nil, func(e *FlagEvaluator) loadEstimate { return e.lastPrepare }, func(e *FlagEvaluator) error {
			_, err := e.PrepareFlags(next)
			return err
		}},
		{"stateful", []Option{WithCompileCache(false)}, func(e *FlagEvaluator) loadEstimate { return e.lastLoad }, func(e *FlagEvaluator) error {
			if r := e.UpdateState(next); !r.Success {
				return errors.New(r.Error)
			}
			return nil
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(append([]Option{WithPoolMin(1), WithPoolMax(1), WithoutMemoryRelease()}, mode.opts...)...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if r := e.UpdateState(cfg); !r.Success {
				t.Fatal(r.Error)
			}
			last := mode.last(e)
			if last.configLen != len(cfg) || last.pages <= e.validator.pages {
				t.Fatalf("recorded %+v for %d bytes above %d pages", last, len(cfg), e.validator.pages)
			}
			regrows := e.loaderRegrows.Load()
			if err := mode.reload(e); err != nil {
				t.Fatal(err)
			}
			if n := e.loaderRegrows.Load() - regrows; n != 0 {
				t.Fatalf("the loader's memory grew past its reservation %d times", n)
			}
			if got := mode.last(e); got.configLen != len(next) {
				t.Fatalf("the second load was not recorded: %+v", got)
			}
		})
	}
}

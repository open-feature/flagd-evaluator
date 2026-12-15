package evaluator

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

// TestLoaderMemory checks the reserved linear memory: it grows within the
// reservation without moving, by half past it, never past the maximum,
// and Free drops the buffer (#345).
func TestLoaderMemory(t *testing.T) {
	m := &loaderMemory{reserve: reservation{bytes: 10 * wasmPageSize}, max: 100 * wasmPageSize}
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

// TestLazyLoaderMemory checks a lazy reservation (#360): the memory grows
// by half up to from without it, and the first growth past from takes it
// in one copy; growth past the reservation counts as a regrow.
func TestLazyLoaderMemory(t *testing.T) {
	stats := new(loaderStats)
	m := &loaderMemory{reserve: reservation{bytes: 40 * wasmPageSize, from: 8 * wasmPageSize}, max: 100 * wasmPageSize, stats: stats}
	buf := m.Reallocate(2 * wasmPageSize)
	if cap(buf) != 2*wasmPageSize || stats.reserved.Load() != 0 {
		t.Fatalf("first allocation below from: cap %d, reserved %d", cap(buf), stats.reserved.Load())
	}
	buf[0] = 1
	if buf = m.Reallocate(3 * wasmPageSize); cap(buf) != 3*wasmPageSize {
		t.Fatalf("growth below from: cap %d, want the size", cap(buf))
	}
	if buf = m.Reallocate(8 * wasmPageSize); cap(buf) != 8*wasmPageSize || stats.reserved.Load() != 0 {
		t.Fatalf("growth to from: cap %d, reserved %d", cap(buf), stats.reserved.Load())
	}
	if buf = m.Reallocate(9 * wasmPageSize); cap(buf) != 40*wasmPageSize || stats.reserved.Load() != 1 || buf[0] != 1 {
		t.Fatalf("growth past from: cap %d, reserved %d, contents %d", cap(buf), stats.reserved.Load(), buf[0])
	}
	if stats.regrows.Load() != 0 {
		t.Fatalf("growths before the reservation counted as regrows: %d", stats.regrows.Load())
	}
	if buf = m.Reallocate(41 * wasmPageSize); cap(buf) != 60*wasmPageSize || stats.regrows.Load() != 1 {
		t.Fatalf("growth past the reservation: cap %d, regrows %d", cap(buf), stats.regrows.Load())
	}
	// Past from at once: reserved at once.
	m = &loaderMemory{reserve: reservation{bytes: 40 * wasmPageSize, from: 8 * wasmPageSize}, max: 100 * wasmPageSize, stats: stats}
	if buf = m.Reallocate(9 * wasmPageSize); cap(buf) != 40*wasmPageSize || stats.reserved.Load() != 2 {
		t.Fatalf("first allocation past from: cap %d, reserved %d", cap(buf), stats.reserved.Load())
	}
}

// TestLoaderReserve checks the reservation: none for a small
// configuration or with the reservation off, the default ratio without a
// measured load, the last load's ratio otherwise, clamped to half to twice
// the default.
func TestLoaderReserve(t *testing.T) {
	base := &image{pages: 100}
	baseBytes := uint64(100 * wasmPageSize)
	if r := loaderReserve(loadEstimate{}, base, minEstimatedConfig-1, 4); r != 0 {
		t.Fatalf("small configuration: reserve %d", r)
	}
	if r := loaderReserve(loadEstimate{}, base, 2<<20, 4); r != baseBytes+8<<20 {
		t.Fatalf("default ratio: reserve %d, want %d", r, baseBytes+8<<20)
	}
	last := loadEstimate{configLen: 4 << 20, pages: 100 + 320} // 20 MiB above the base: 5 bytes a byte
	want := baseBytes + 10<<20 + (10<<20)/16
	if r := loaderReserve(last, base, 2<<20, 4); r != want {
		t.Fatalf("scaled: reserve %d, want %d", r, want)
	}
	// A small configuration's fixed part, scaled as cost per byte: 192 KiB
	// for 10 KB is 19.7 bytes a byte, clamped to twice the default (#355
	// review: a 60 MiB load reserved 1.2 GiB).
	odd := loadEstimate{configLen: 10_000, pages: 100 + 3}
	capped := baseBytes + uint64(8.5*float64(60<<20))
	if r := loaderReserve(odd, base, 60<<20, 4); r != capped {
		t.Fatalf("clamped high: reserve %d, want %d", r, capped)
	}
	low := loadEstimate{configLen: 1 << 30, pages: 100 + 1}
	if r := loaderReserve(low, base, 2<<20, 4); r != baseBytes+uint64(2.125*float64(2<<20)) {
		t.Fatalf("clamped low: reserve %d", r)
	}
	defer func(v bool) { reserveLoaderMemory = v }(reserveLoaderMemory)
	reserveLoaderMemory = false
	if r := loaderReserve(last, base, 2<<20, 4); r != 0 {
		t.Fatalf("reservation off: reserve %d", r)
	}
}

// TestLoadEstimateRecord checks that a load below minEstimatedConfig is
// not recorded: its memory is mostly the fixed part of a load.
func TestLoadEstimateRecord(t *testing.T) {
	var l loadEstimate
	l.record(minEstimatedConfig-1, 500)
	if l != (loadEstimate{}) {
		t.Fatalf("recorded a small load: %+v", l)
	}
	l.record(minEstimatedConfig, 500)
	if l.configLen != minEstimatedConfig || l.pages != 500 {
		t.Fatalf("not recorded: %+v", l)
	}
	l.record(10, 1)
	if l.configLen != minEstimatedConfig {
		t.Fatalf("a small load replaced the estimate: %+v", l)
	}
}

// TestSmallThenLargeLoad loads a small configuration, then a large one: the
// small one records no estimate, so the large one reserves the default
// per byte, not the small one's fixed part scaled up (#355 review).
func TestSmallThenLargeLoad(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false), WithoutMemoryRelease())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if r := e.UpdateState(generateFlagConfig(10)); !r.Success {
		t.Fatal(r.Error)
	}
	if e.lastLoad != (loadEstimate{}) {
		t.Fatalf("a small load recorded %+v", e.lastLoad)
	}
	large := footprintConfig(20000)
	want := uint64(e.loader.pages)*wasmPageSize + uint64(loadBytesPerConfigByte*float64(len(large)))
	if r := loaderReserve(e.lastLoad, e.loader, len(large), loadBytesPerConfigByte); r != want {
		t.Fatalf("reserve %d after a small load, want the default %d", r, want)
	}
	if r := e.UpdateState(large); !r.Success {
		t.Fatal(r.Error)
	}
	if e.lastLoad.configLen != len(large) {
		t.Fatalf("the large load was not recorded: %+v", e.lastLoad)
	}
	if res := e.EvaluateFlag("flag-19999", map[string]interface{}{}); res.ErrorCode != "" {
		t.Fatalf("flag-19999: %+v", res)
	}
}

// TestShortReservationLoads loads with a reservation far short of what the
// load needs (the low clamp): the memory grows past it, and the load and
// its evaluations are those of an unreserved one.
func TestShortReservationLoads(t *testing.T) {
	cfg := footprintConfig(20000)
	next := strings.Replace(cfg, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false), WithoutMemoryRelease())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if r := e.UpdateState(cfg); !r.Success {
		t.Fatal(r.Error)
	}
	want := e.EvaluateFlag("flag-3", map[string]interface{}{"version": "2.2.0"})
	e.lastLoad = loadEstimate{configLen: 1 << 30, pages: e.loader.pages + 1} // clamped to half the default
	regrows := e.loaderStats.regrows.Load()
	if r := e.UpdateState(next); !r.Success {
		t.Fatal(r.Error)
	}
	if e.loaderStats.regrows.Load() == regrows {
		t.Fatal("the load fit a reservation of half the default per byte; pick a larger configuration")
	}
	got := e.EvaluateFlag("flag-3", map[string]interface{}{"version": "2.2.0"})
	if !reflect.DeepEqual(got.Value, want.Value) || got.Variant != want.Variant || got.Reason != want.Reason {
		t.Fatalf("after a regrown load: %+v, before: %+v", got, want)
	}
}

// TestPermissiveValidationReserves checks that the background validation
// records what it needed, for the next one's reservation.
func TestPermissiveValidationReserves(t *testing.T) {
	cfg := footprintConfig(20000)
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithValidationMode(ValidationPermissive), WithoutMemoryRelease())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if r := e.UpdateState(cfg); !r.Success {
		t.Fatal(r.Error)
	}
	e.waitValidation()
	if l := e.validation.last; l.configLen != len(cfg) || l.pages <= e.validator.pages {
		t.Fatalf("the validation recorded %+v for %d bytes above %d pages", l, len(cfg), e.validator.pages)
	}
}

// TestReleaseAfterLoad checks when a load returns its garbage to the OS
// (#345): after a large whole load, in both modes, and a large
// PrepareFlags; not after a small or rejected load, not twice within
// releaseInterval, not with WithoutMemoryRelease, and not because other
// goroutines allocated during a small update.
func TestReleaseAfterLoad(t *testing.T) {
	calls := stubRelease(t)
	defer func(g uint64) { releaseGrowth = g }(releaseGrowth)
	releaseGrowth = 4 << 20 // 20,000 small flags grow a stateful loader by ~13 MiB
	large := footprintConfig(20000)
	rejected := strings.Replace(large, `"state":"DISABLED"`, `"state":"BROKEN"`, 1)
	for _, mode := range []struct {
		name string
		opts []Option
	}{
		{"cache", nil},
		{"stateful", []Option{WithCompileCache(false)}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			newEval := func(opts ...Option) *FlagEvaluator {
				t.Helper()
				e, err := NewFlagEvaluator(append([]Option{WithPoolMin(1), WithPoolMax(1)}, append(mode.opts, opts...)...)...)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { e.Close() })
				return e
			}
			released := func(e *FlagEvaluator, cfg string, ok bool) int32 {
				t.Helper()
				before := calls.Load()
				if r := e.UpdateState(cfg); r.Success != ok {
					t.Fatalf("success %v, want %v: %s", r.Success, ok, r.Error)
				}
				return calls.Load() - before
			}

			// A small update while another goroutine allocates far more
			// than any threshold.
			e := newEval()
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				var sink []byte
				for {
					select {
					case <-stop:
						_ = sink
						return
					default:
						sink = make([]byte, 1<<20)
					}
				}
			}()
			n := released(e, generateFlagConfig(10), true)
			close(stop)
			<-done
			if n != 0 {
				t.Fatalf("a small load under allocation pressure released memory %d times", n)
			}

			if n := released(e, large, true); n != 1 || e.loadReleases.Load() != 1 {
				t.Fatalf("a large load released memory %d times (counted %d), want 1", n, e.loadReleases.Load())
			}
			next := strings.Replace(large, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)
			if n := released(e, next, true); n != 0 {
				t.Fatalf("a second large load within releaseInterval released memory %d times", n)
			}
			if n := released(newEval(), rejected, false); n != 0 {
				t.Fatalf("a rejected large load released memory %d times", n)
			}
			if n := released(newEval(WithoutMemoryRelease()), large, true); n != 0 {
				t.Fatalf("WithoutMemoryRelease: a large load released memory %d times", n)
			}
			p := newEval()
			before := calls.Load()
			if _, err := p.PrepareFlags(large); err != nil {
				t.Fatal(err)
			}
			if n := calls.Load() - before; n != 1 {
				t.Fatalf("a large PrepareFlags released memory %d times, want 1", n)
			}
		})
	}
}

// TestLoaderReservedForNextLoad checks that a whole load records what it
// needed and that the next whole load of a configuration of that size
// runs within the reservation: its loader's memory is never reallocated
// (#345). In compile-cache mode the update after the first sends reuse
// tokens and prepares whole, so its lazy reservation is taken (#360);
// PrepareFlags prepares whole without tokens.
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
			if r := e.UpdateState(next); !r.Success {
				return errors.New(r.Error)
			}
			return nil
		}},
		{"prepare", nil, func(e *FlagEvaluator) loadEstimate { return e.lastPrepare }, func(e *FlagEvaluator) error {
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
			if last.configLen != len(cfg) || last.pages <= e.loader.pages {
				t.Fatalf("recorded %+v for %d bytes above %d pages", last, len(cfg), e.loader.pages)
			}
			regrows := e.loaderStats.regrows.Load()
			if err := mode.reload(e); err != nil {
				t.Fatal(err)
			}
			if n := e.loaderStats.regrows.Load() - regrows; n != 0 {
				t.Fatalf("the loader's memory grew past its reservation %d times", n)
			}
			if got := mode.last(e); got.configLen != len(next) {
				t.Fatalf("the second load was not recorded: %+v", got)
			}
		})
	}
}

// TestIncrementalPrepareReservesNothing checks that a compile-cache update
// changing one flag of a large configuration prepares incrementally
// without taking its lazy reservation, and that one whose flag-set
// metadata changed (whole, with tokens) takes it (#360).
func TestIncrementalPrepareReservesNothing(t *testing.T) {
	cfg := footprintConfig(20000)
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithoutMemoryRelease())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if r := e.UpdateState(cfg); !r.Success {
		t.Fatal(r.Error)
	}
	if n := e.loaderStats.reserved.Load(); n != 1 {
		t.Fatalf("first update: %d reservations, want 1", n)
	}
	one := strings.Replace(cfg, `"flag-0":{"state":"ENABLED","defaultVariant":"on"`, `"flag-0":{"state":"ENABLED","defaultVariant":"off"`, 1)
	r := e.UpdateState(one)
	if !r.Success || !reflect.DeepEqual(r.ChangedFlags, []string{"flag-0"}) {
		t.Fatalf("one flag changed: %+v", r)
	}
	if n := e.loaderStats.reserved.Load(); n != 1 {
		t.Fatalf("an incremental update took its reservation: %d reservations", n)
	}
	if res := e.EvaluateFlag("flag-0", map[string]interface{}{}); res.Value != false {
		t.Fatalf("flag-0 after the change: %+v", res)
	}
	whole := strings.Replace(one, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)
	regrows := e.loaderStats.regrows.Load()
	if r := e.UpdateState(whole); !r.Success {
		t.Fatal(r.Error)
	}
	if n := e.loaderStats.reserved.Load(); n != 2 {
		t.Fatalf("a whole update with tokens: %d reservations, want 2", n)
	}
	if n := e.loaderStats.regrows.Load() - regrows; n != 0 {
		t.Fatalf("the whole update grew past its reservation %d times", n)
	}
}

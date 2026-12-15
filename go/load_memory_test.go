package evaluator

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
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
	if buf = m.Reallocate(9 * wasmPageSize); cap(buf) != 40*wasmPageSize || stats.reserved.Load() != 2 || stats.regrows.Load() != 1 {
		t.Fatalf("first allocation past from: cap %d, reserved %d, regrows %d", cap(buf), stats.reserved.Load(), stats.regrows.Load())
	}

	// One growth from below from to past the reservation: taken, and a
	// growth past it (#373 review).
	stats = new(loaderStats)
	m = &loaderMemory{reserve: reservation{bytes: 20 * wasmPageSize, from: 8 * wasmPageSize}, max: 100 * wasmPageSize, stats: stats}
	m.Reallocate(4 * wasmPageSize)
	if buf = m.Reallocate(30 * wasmPageSize); cap(buf) != 30*wasmPageSize || stats.reserved.Load() != 1 || stats.regrows.Load() != 1 {
		t.Fatalf("jump past the reservation: cap %d, reserved %d, regrows %d", cap(buf), stats.reserved.Load(), stats.regrows.Load())
	}
	// The same as the first allocation.
	stats = new(loaderStats)
	m = &loaderMemory{reserve: reservation{bytes: 20 * wasmPageSize, from: 8 * wasmPageSize}, max: 100 * wasmPageSize, stats: stats}
	if buf = m.Reallocate(30 * wasmPageSize); cap(buf) != 30*wasmPageSize || stats.reserved.Load() != 1 || stats.regrows.Load() != 1 {
		t.Fatalf("first allocation past the reservation: cap %d, reserved %d, regrows %d", cap(buf), stats.reserved.Load(), stats.regrows.Load())
	}
	// A maximum below the reservation caps it; below from, it is never taken.
	stats = new(loaderStats)
	m = &loaderMemory{reserve: reservation{bytes: 40 * wasmPageSize, from: 8 * wasmPageSize}, max: 20 * wasmPageSize, stats: stats}
	m.Reallocate(4 * wasmPageSize)
	if buf = m.Reallocate(9 * wasmPageSize); cap(buf) != 20*wasmPageSize || stats.reserved.Load() != 1 {
		t.Fatalf("reservation past the maximum: cap %d, reserved %d", cap(buf), stats.reserved.Load())
	}
	stats = new(loaderStats)
	m = &loaderMemory{reserve: reservation{bytes: 40 * wasmPageSize, from: 30 * wasmPageSize}, max: 20 * wasmPageSize, stats: stats}
	m.Reallocate(4 * wasmPageSize)
	if buf = m.Reallocate(20 * wasmPageSize); cap(buf) != 20*wasmPageSize || stats.reserved.Load() != 0 {
		t.Fatalf("from past the maximum: cap %d, reserved %d", cap(buf), stats.reserved.Load())
	}
}

// TestLazyFrom checks the lazy threshold (#360): the default per byte
// without a measured incremental prepare, the measured ratio plus a
// quarter otherwise, clamped to 1 to twice the default.
func TestLazyFrom(t *testing.T) {
	base := &image{pages: 100}
	baseBytes := uint64(100 * wasmPageSize)
	const n = 4 << 20
	if f := lazyFrom(loadEstimate{}, base, n); f != baseBytes+uint64(incrementalBytesPerConfigByte*n) {
		t.Fatalf("default: %d", f)
	}
	// 2 bytes per byte above base, measured on half the size.
	last := loadEstimate{configLen: n / 2, pages: 100 + uint32(n/wasmPageSize)}
	if f := lazyFrom(last, base, n); f != baseBytes+uint64(2.5*n) {
		t.Fatalf("measured: %d, want %d", f, baseBytes+uint64(2.5*n))
	}
	if f := lazyFrom(loadEstimate{configLen: n, pages: 101}, base, n); f != baseBytes+uint64(1.25*n) {
		t.Fatalf("clamped low: %d", f)
	}
	if f := lazyFrom(loadEstimate{configLen: n, pages: 100000}, base, n); f != baseBytes+uint64(2.5*incrementalBytesPerConfigByte*n) {
		t.Fatalf("clamped high: %d", f)
	}
}

// TestPrepareReservation checks a prepare's reservation: at once without
// tokens, lazy with them, at once when the lazy threshold reaches the
// reservation (#373 review), none for a small configuration.
func TestPrepareReservation(t *testing.T) {
	e := &FlagEvaluator{}
	base := &image{pages: 100}
	const n = 4 << 20
	if r := e.prepareReservation(base, n, false); r.bytes == 0 || r.from != 0 {
		t.Fatalf("without tokens: %+v", r)
	}
	r := e.prepareReservation(base, n, true)
	if r.from != lazyFrom(loadEstimate{}, base, n) || r.from >= r.bytes {
		t.Fatalf("with tokens: %+v", r)
	}
	// A measured incremental prepare at the high clamp (12.5 per byte) and
	// a whole one at the low clamp (4.25): the threshold is past the
	// reservation.
	e.lastIncremental = loadEstimate{configLen: n, pages: 100000}
	e.lastPrepare = loadEstimate{configLen: n, pages: 101}
	if r := e.prepareReservation(base, n, true); r.from != 0 || r.bytes == 0 {
		t.Fatalf("threshold past the reservation: %+v", r)
	}
	if r := e.prepareReservation(base, minEstimatedConfig-1, true); r != (reservation{}) {
		t.Fatalf("small configuration: %+v", r)
	}
}

// tinyFlagsConfig is n flags of one line each, with flag f0's default
// variant v: a flat configuration, whose incremental prepare needs more
// memory per configuration byte than one of large rules.
func tinyFlagsConfig(n int, v string) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		d := "a"
		if i == 0 {
			d = v
		}
		fmt.Fprintf(&b, `"f%d":{"state":"ENABLED","defaultVariant":"%s","variants":{"a":1,"b":2}}`, i, d)
	}
	b.WriteString(`},"metadata":{"flagSetId":"tiny"}}`)
	return b.String()
}

// TestIncrementalPrepareReservesNothing checks that compile-cache updates
// changing one flag of a large configuration prepare incrementally without
// taking their lazy reservation, before an incremental prepare was
// measured and after, on a configuration of small flags and on one of
// 100,000 tiny ones: the loader's memory stays below the threshold. One
// whose flag-set metadata changed
// (whole, with tokens) takes it (#360).
func TestIncrementalPrepareReservesNothing(t *testing.T) {
	one := func(cfg, from, to string) string {
		if !strings.Contains(cfg, from) {
			t.Fatalf("%q not in the configuration", from)
		}
		return strings.Replace(cfg, from, to, 1)
	}
	for _, c := range []struct {
		name                string
		cfg, first, second  string
		firstKey, secondKey string
		setID               string
	}{
		{
			name: "small flags", cfg: footprintConfig(20000),
			first: `"flag-0":{"state":"ENABLED","defaultVariant":"on"`, second: `"flag-5":{"state":"ENABLED","defaultVariant":"on"`,
			firstKey: "flag-0", secondKey: "flag-5", setID: `"flagSetId":"footprint"`,
		},
		{
			name: "tiny flags", cfg: tinyFlagsConfig(100000, "a"),
			first: `"f0":{"state":"ENABLED","defaultVariant":"a"`, second: `"f7":{"state":"ENABLED","defaultVariant":"a"`,
			firstKey: "f0", secondKey: "f7", setID: `"flagSetId":"tiny"`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithoutMemoryRelease())
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if r := e.UpdateState(c.cfg); !r.Success {
				t.Fatal(r.Error)
			}
			if n := e.loaderStats.reserved.Load(); n != 1 {
				t.Fatalf("first update: %d reservations, want 1", n)
			}
			cfg := c.cfg
			for i, step := range []struct{ from, key string }{{c.first, c.firstKey}, {c.second, c.secondKey}} {
				to := strings.Replace(step.from, `"defaultVariant":"on"`, `"defaultVariant":"off"`, 1)
				to = strings.Replace(to, `"defaultVariant":"a"`, `"defaultVariant":"b"`, 1)
				cfg = one(cfg, step.from, to)
				base, _ := e.loaderImage()
				r := e.prepareReservation(base, len(cfg), true)
				res := e.UpdateState(cfg)
				if !res.Success || !reflect.DeepEqual(res.ChangedFlags, []string{step.key}) {
					t.Fatalf("update %d: %+v", i, res)
				}
				if n := e.loaderStats.reserved.Load(); n != 1 {
					t.Fatalf("incremental update %d took its reservation: %d reservations", i, n)
				}
				last := e.lastIncremental
				if last.configLen != len(cfg) || uint64(last.pages)*wasmPageSize > r.from {
					t.Fatalf("incremental update %d: %d pages (%d bytes), threshold %d", i, last.pages, uint64(last.pages)*wasmPageSize, r.from)
				}
			}
			whole := one(cfg, c.setID, strings.TrimSuffix(c.setID, `"`)+`-2"`)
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
		})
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

// TestReleaseAfterValidation checks when the background validation of
// ValidationPermissive returns its garbage to the OS (#376): once its
// worker is idle after a large job, taking over the release of the large
// load before it, so the two release once; a release due within
// releaseInterval runs from a timer once it is over; not after small
// jobs, not with WithoutMemoryRelease, and not after Close.
func TestReleaseAfterValidation(t *testing.T) {
	calls := stubRelease(t)
	defer func(g uint64, i time.Duration) { releaseGrowth, releaseInterval = g, i }(releaseGrowth, releaseInterval)
	releaseGrowth = 1 << 20
	// Never over on its own: the test ends the interval (intervalOver).
	releaseInterval = time.Hour
	large := footprintConfig(20000)
	next := strings.Replace(large, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)
	newEval := func(opts ...Option) *FlagEvaluator {
		t.Helper()
		e, err := NewFlagEvaluator(append([]Option{WithValidationMode(ValidationPermissive)}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { e.Close() })
		return e
	}
	update := func(e *FlagEvaluator, cfg string) {
		t.Helper()
		if r := e.UpdateState(cfg); !r.Success {
			t.Fatal(r.Error)
		}
		e.waitValidation()
	}
	armed := func(e *FlagEvaluator) bool {
		e.validation.mu.Lock()
		defer e.validation.mu.Unlock()
		return e.validation.timer != nil
	}

	e := newEval()
	before := calls.Load()
	update(e, large)
	if n, l, v := calls.Load()-before, e.loadReleases.Load(), e.validationReleases.Load(); n != 1 || l != 0 || v != 1 {
		t.Fatalf("a large load and its validation: %d releases (load %d, validation %d), want 1 by the validation", n, l, v)
	}
	update(e, next)
	if n := calls.Load() - before; n != 1 || !armed(e) {
		t.Fatalf("within releaseInterval: %d releases, timer armed %v; want 1 and armed", n, armed(e))
	}
	intervalOver(e)
	deadline := time.Now().Add(30 * time.Second)
	for e.validationReleases.Load() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the deferred release did not run: %d releases", e.validationReleases.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.waitValidation()
	if n := calls.Load() - before; n != 2 || armed(e) {
		t.Fatalf("after the deferred release: %d releases, timer armed %v; want 2, not armed", n, armed(e))
	}

	small := newEval(WithValidationWarningHandler(func(ValidationWarnings) {}))
	for i := range 3 {
		update(small, generateFlagConfigWithVariant(10, i, "on"))
	}
	if n := small.validationReleases.Load(); n != 0 || armed(small) {
		t.Fatalf("small validations: %d releases, timer armed %v", n, armed(small))
	}

	off := newEval(WithoutMemoryRelease())
	before = calls.Load()
	update(off, large)
	if n := calls.Load() - before; n != 0 || armed(off) {
		t.Fatalf("WithoutMemoryRelease: %d releases, timer armed %v", n, armed(off))
	}

	closed := newEval()
	update(closed, large)
	update(closed, next)
	if !armed(closed) {
		t.Fatal("no release deferred before Close")
	}
	closed.Close()
	if armed(closed) {
		t.Fatal("Close left the release timer armed")
	}
	if n := closed.validationReleases.Load(); n != 1 {
		t.Fatalf("closed evaluator: %d releases, want 1", n)
	}
}

// intervalOver ends e's releaseInterval now and fires its armed release
// timer.
func intervalOver(e *FlagEvaluator) {
	e.releases.mu.Lock()
	e.releases.last = e.releases.last.Add(-releaseInterval)
	e.releases.mu.Unlock()
	e.validation.mu.Lock()
	e.validation.timer.Reset(time.Millisecond)
	e.validation.mu.Unlock()
}

// TestDroppedEvaluatorWithReleaseTimer checks that the background
// validation's release timer (#376) does not keep an evaluator dropped
// without Close reachable: its cleanup closes its instances while the
// timer is armed, and the timer, fired afterwards, releases nothing.
func TestDroppedEvaluatorWithReleaseTimer(t *testing.T) {
	calls := stubRelease(t)
	defer func(g uint64, i time.Duration) { releaseGrowth, releaseInterval = g, i }(releaseGrowth, releaseInterval)
	releaseGrowth = 1 << 20
	releaseInterval = time.Hour
	m, timer := dropWithReleaseTimer(t, footprintConfig(20000))
	deadline := time.Now().Add(10 * time.Second)
	for m.len() != 0 || !m.isClosed() {
		if time.Now().After(deadline) {
			t.Fatalf("%d instances still open 10 s after the evaluator was dropped with its release timer armed", m.len())
		}
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	before := calls.Load()
	timer.Reset(time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load() - before; n != 0 {
		t.Fatalf("the timer of a dropped evaluator released memory %d times", n)
	}
}

// dropWithReleaseTimer loads config and an update of it on a Permissive
// evaluator, so its release timer is armed, and drops it without Close,
// returning its instance set and the timer.
func dropWithReleaseTimer(t *testing.T, config string) (*ownedModules, *time.Timer) {
	t.Helper()
	e, err := NewFlagEvaluator(WithValidationMode(ValidationPermissive))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{config, strings.Replace(config, `"flagSetId":"footprint"`, `"flagSetId":"footprint-2"`, 1)} {
		if r := e.UpdateState(c); !r.Success {
			t.Fatal(r.Error)
		}
		e.waitValidation()
	}
	e.validation.mu.Lock()
	timer := e.validation.timer
	e.validation.mu.Unlock()
	if timer == nil {
		t.Fatal("no release timer armed")
	}
	return e.modules, timer
}

// TestCloseDoesNotWaitForValidationRelease checks that Close returns while
// the background validation returns memory to the OS (#376), and that the
// worker exits afterwards.
func TestCloseDoesNotWaitForValidationRelease(t *testing.T) {
	stubRelease(t)
	defer func(g uint64) { releaseGrowth = g }(releaseGrowth)
	releaseGrowth = 1 << 20
	started, unblock := make(chan struct{}), make(chan struct{})
	releaseMemory = func() {
		close(started)
		<-unblock
	}
	e, err := NewFlagEvaluator(WithValidationMode(ValidationPermissive))
	if err != nil {
		t.Fatal(err)
	}
	if r := e.UpdateState(footprintConfig(20000)); !r.Success {
		close(unblock)
		t.Fatal(r.Error)
	}
	<-started
	closed := make(chan struct{})
	go func() {
		e.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		close(unblock)
		t.Fatal("Close waited for the background release")
	}
	close(unblock)
	e.validation.wait()
	if n := e.validationReleases.Load(); n != 1 {
		t.Fatalf("%d validation releases, want 1", n)
	}
}

// TestPostRacesWorkerExit posts jobs while the background worker decides
// to exit (#380 review): a job must start a worker or be taken by the
// exiting one, never stay pending with none running. First a post that
// waits on mu while the worker holds it at its empty slot, then a hammer
// of posts around the end of a validation. (The gap this guards against,
// an exit that unlocked between finding the slot empty and marking itself
// gone, is a few instructions wide: Go's mutex lets the unlocking worker
// take mu again first, so neither part reproduces it reliably.)
func TestPostRacesWorkerExit(t *testing.T) {
	e, err := NewFlagEvaluator(WithValidationMode(ValidationPermissive),
		WithValidationWarningHandler(func(ValidationWarnings) {}))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	v := e.validation
	cfg := func(i int) []byte {
		return fmt.Appendf(nil, `{"flags":{"f%d":{"state":"ENABLED","variants":{"on":true},"defaultVariant":"on"}}}`, i)
	}
	// The first job compiles the validator.
	v.post(cfg(0))
	v.wait()
	for i := 1; i <= 20; i++ {
		posted := make(chan struct{})
		v.mu.Lock()
		v.onEmptySlot = func() {
			v.onEmptySlot = nil // once; mu is held
			go func() {
				v.post(cfg(2 * i))
				close(posted)
			}()
			time.Sleep(5 * time.Millisecond) // the post waits on mu
		}
		v.mu.Unlock()
		v.post(cfg(2*i - 1))
		<-posted
		v.wait()
		v.mu.Lock()
		lost := v.pending != nil
		v.mu.Unlock()
		if lost {
			t.Fatalf("round %d: a job is pending with no worker running", i)
		}
	}

	// Hammer: post the next job around the time the worker finds its
	// slot empty, anywhere within twice one validation.
	start := time.Now()
	v.post(cfg(1000))
	v.wait()
	one := time.Since(start)
	rounds := 1000
	if testing.Short() {
		rounds = 100
	}
	for i := range rounds {
		v.post(cfg(2000 + 2*i))
		for t0, spin := time.Now(), time.Duration(i%64)*2*one/64; time.Since(t0) < spin; {
		}
		v.post(cfg(2001 + 2*i))
		v.wait()
		v.mu.Lock()
		lost := v.pending != nil
		v.mu.Unlock()
		if lost {
			t.Fatalf("hammer round %d: a job is pending with no worker running", i)
		}
	}
}

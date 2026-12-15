// Package unified implements the cross-language unified comparison benchmark
// (benchmarks/shared/SPEC.md) for Go: this repo's wazero-based flagd-evaluator
// vs the published github.com/open-feature/flagd/core.
//
// It lives in its own Go module so flagd/core (and its large dependency tree:
// zap, otel, go-memdb, jsonschema, jsonlogic, ...) never enters the module
// graph of github.com/open-feature/flagd-evaluator/go. The library is pulled
// in via a replace directive to ../../go.
//
// Run with benchmarks/run-go.sh, or e.g.
//
//	cd benchmarks/go && go test -run TestExpected -bench 'U|L1' -benchmem
package unified

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	gosync "sync"
	"testing"
	"time"
)

const flagsPath = "../shared/flags.json"

// ---------------------------------------------------------------------------
// Fixture + contexts (built once in setup, never inside the timed loop).
// Contexts are what the OpenFeature Go SDK hands a provider after flattening
// an EvaluationContext: map[string]any of attributes plus "targetingKey" when
// non-empty, with API-level attributes merged in.
// ---------------------------------------------------------------------------

func loadFlags(tb testing.TB) string {
	tb.Helper()
	b, err := os.ReadFile(flagsPath)
	if err != nil {
		tb.Fatalf("read %s: %v", flagsPath, err)
	}
	return string(b)
}

func apiAttrs() map[string]any {
	return map[string]any{"environment": "production", "service": "checkout"}
}

func emptyCtx() map[string]any { return apiAttrs() }

func smallCtx() map[string]any {
	c := apiAttrs()
	c["targetingKey"] = "user-123"
	c["tier"] = "premium"
	c["role"] = "admin"
	c["region"] = "us-east"
	c["score"] = 85
	return c
}

func largeCtx() map[string]any {
	c := smallCtx()
	for i := 0; i < 100; i++ {
		k := "attr_" + strconv.Itoa(i)
		switch i % 4 {
		case 0:
			c[k] = "value-" + strconv.Itoa(i)
		case 1:
			c[k] = i * 7
		case 2:
			c[k] = i%2 == 0
		case 3:
			c[k] = float64(i) * 1.5
		}
	}
	return c
}

func semverCtx() map[string]any {
	c := smallCtx()
	c["appVersion"] = "2.4.1"
	return c
}

// generateFlags builds the L1/M1 config: flag-<i> for i in 0..n-1, even i =
// copy of simple-bool, odd i = copy of targeted-access.
func generateFlags(tb testing.TB, base string, n int) string {
	tb.Helper()
	var fixture struct {
		Flags map[string]json.RawMessage `json:"flags"`
	}
	if err := json.Unmarshal([]byte(base), &fixture); err != nil {
		tb.Fatalf("parse fixture: %v", err)
	}
	simple, targeted := fixture.Flags["simple-bool"], fixture.Flags["targeted-access"]
	var sb strings.Builder
	sb.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"flag-%d":`, i)
		if i%2 == 0 {
			sb.Write(simple)
		} else {
			sb.Write(targeted)
		}
	}
	sb.WriteString(`}}`)
	return sb.String()
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

type evalScenario struct {
	id      string
	flagKey string
	ctx     func() map[string]any
	threads int
	isBool  bool
	// check validates the resolved value; returns a description on mismatch.
	check func(v any) error
}

func wantBool(want bool) func(any) error {
	return func(v any) error {
		if v != want {
			return fmt.Errorf("got %v, want %v", v, want)
		}
		return nil
	}
}

func wantABVariant(v any) error {
	if v != "control" && v != "treatment" {
		return fmt.Errorf("got %v, want control|treatment", v)
	}
	return nil
}

var evalScenarios = []evalScenario{
	{id: "U1", flagKey: "simple-bool", ctx: emptyCtx, threads: 1, isBool: true, check: wantBool(true)},
	{id: "U2", flagKey: "targeted-access", ctx: smallCtx, threads: 1, isBool: true, check: wantBool(true)},
	{id: "U3", flagKey: "targeted-access", ctx: largeCtx, threads: 1, isBool: true, check: wantBool(true)},
	{id: "U4", flagKey: "ab-test", ctx: smallCtx, threads: 1, isBool: false, check: wantABVariant},
	{id: "U5", flagKey: "semver-gate", ctx: semverCtx, threads: 1, isBool: true, check: wantBool(true)},
	{id: "U6", flagKey: "targeted-access", ctx: smallCtx, threads: 4, isBool: true, check: wantBool(true)},
	{id: "U7", flagKey: "targeted-access", ctx: largeCtx, threads: 16, isBool: true, check: wantBool(true)},
}

func newLoaded(tb testing.TB, f implFactory, config string) impl {
	tb.Helper()
	im, err := f.new()
	if err != nil {
		tb.Fatalf("%s: create: %v", f.name, err)
	}
	before := runtime.NumGoroutine()
	if err := im.load(config); err != nil {
		im.close()
		tb.Fatalf("%s: load: %v", f.name, err)
	}
	awaitBackground(tb, f.name, before)
	return im
}

// awaitBackground waits until the goroutines the load started have exited, then runs
// a GC, so no setup work overlaps a timed loop (#375). Permissive validation
// runs after UpdateState on a background worker: the validator module's
// compile on first use, its image and the validation of the loaded config.
// Timing right after the load measured that work too (B/op 160 -> ~170).
// A timeout only logs: the run goes on.
//
// The check is a goroutine count, not identity: it assumes a quiescent
// baseline, no goroutine of earlier work still running when goroutines was
// read. One that exits meanwhile (e.g. a Close waiting for a validator
// compile) would let the count reach the baseline while the load's own
// work still runs, and the wait would end early.
func awaitBackground(tb testing.TB, name string, goroutines int) {
	tb.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > goroutines {
		if time.Now().After(deadline) {
			tb.Logf("%s: background work still running after 10s (%d goroutines, %d before the load)",
				name, runtime.NumGoroutine(), goroutines)
			break
		}
		time.Sleep(time.Millisecond)
	}
	runtime.GC()
}

// evalOnce resolves a scenario once and returns (value, variant).
func evalOnce(im impl, s evalScenario, ctx map[string]any) (any, string, error) {
	if s.isBool {
		return im.evalBool(s.flagKey, ctx)
	}
	return im.evalString(s.flagKey, ctx)
}

// assertExpected fails loudly when an implementation returns something other
// than the spec's expected value: a correctness difference, not noise.
func assertExpected(tb testing.TB, name string, im impl, s evalScenario, ctx map[string]any) any {
	tb.Helper()
	v, variant, err := evalOnce(im, s, ctx)
	if err != nil {
		tb.Fatalf("CORRECTNESS %s/%s (%s): error: %v", s.id, name, s.flagKey, err)
	}
	if cerr := s.check(v); cerr != nil {
		tb.Fatalf("CORRECTNESS %s/%s (%s): %v (variant %q)", s.id, name, s.flagKey, cerr, variant)
	}
	return v
}

// TestExpectedValues checks every scenario on every implementation and that
// the implementations agree with each other (U4's fractional bucket must be
// identical across implementations).
func TestExpectedValues(t *testing.T) {
	cfg := loadFlags(t)
	got := map[string]map[string]any{}
	for _, f := range implFactories {
		im := newLoaded(t, f, cfg)
		defer im.close()
		for _, s := range evalScenarios {
			v := assertExpected(t, f.name, im, s, s.ctx())
			if got[s.id] == nil {
				got[s.id] = map[string]any{}
			}
			got[s.id][f.name] = v
			t.Logf("%s %-10s %-16s -> %v", s.id, f.name, s.flagKey, v)
		}
	}
	for id, byImpl := range got {
		ref := byImpl[implFactories[0].name]
		for _, v := range byImpl {
			if v != ref {
				t.Errorf("CORRECTNESS %s: implementations disagree: %v", id, byImpl)
				break
			}
		}
	}
}

// runEval is the timed loop shared by U1..U7.
//
// Single-threaded scenarios use a plain b.N loop. U6/U7 spawn
// exactly s.threads goroutines (not b.RunParallel, whose goroutine count is
// GOMAXPROCS*parallelism and therefore cannot give exactly 4 on a 16-core
// box without changing GOMAXPROCS). b.N is split statically across the
// goroutines; goroutines are started and parked on a barrier before
// b.ResetTimer, so the measured time is the wall time for b.N total
// evaluations: ns/op is aggregate (wall / total ops) like RunParallel, and
// ops/s = 1e9 / ns/op. -benchmem counts allocations from all goroutines.
func runEval(b *testing.B, f implFactory, s evalScenario) {
	im := newLoaded(b, f, loadFlags(b))
	b.Cleanup(im.close)
	ctx := s.ctx()
	assertExpected(b, f.name, im, s, ctx)

	var sink any
	if s.threads <= 1 {
		b.ReportAllocs()
		b.ResetTimer()
		if s.isBool {
			for i := 0; i < b.N; i++ {
				sink, _, _ = im.evalBool(s.flagKey, ctx)
			}
		} else {
			for i := 0; i < b.N; i++ {
				sink, _, _ = im.evalString(s.flagKey, ctx)
			}
		}
		b.StopTimer()
		_ = sink
		return
	}

	var start, done gosync.WaitGroup
	start.Add(1)
	done.Add(s.threads)
	for g := 0; g < s.threads; g++ {
		n := b.N / s.threads
		if g < b.N%s.threads {
			n++
		}
		go func(n int) {
			defer done.Done()
			start.Wait()
			if s.isBool {
				for i := 0; i < n; i++ {
					_, _, _ = im.evalBool(s.flagKey, ctx)
				}
			} else {
				for i := 0; i < n; i++ {
					_, _, _ = im.evalString(s.flagKey, ctx)
				}
			}
		}(n)
	}
	b.ReportAllocs()
	b.ResetTimer()
	start.Done()
	done.Wait()
	b.StopTimer()
}

func benchScenario(b *testing.B, id string) {
	var s evalScenario
	for _, sc := range evalScenarios {
		if sc.id == id {
			s = sc
		}
	}
	for _, f := range implFactories {
		b.Run(f.name, func(b *testing.B) { runEval(b, f, s) })
	}
}

func BenchmarkU1(b *testing.B) { benchScenario(b, "U1") }
func BenchmarkU2(b *testing.B) { benchScenario(b, "U2") }
func BenchmarkU3(b *testing.B) { benchScenario(b, "U3") }
func BenchmarkU4(b *testing.B) { benchScenario(b, "U4") }
func BenchmarkU5(b *testing.B) { benchScenario(b, "U5") }
func BenchmarkU6(b *testing.B) { benchScenario(b, "U6") }
func BenchmarkU7(b *testing.B) { benchScenario(b, "U7") }

// BenchmarkL1 measures one state load of 1,000 generated flags into an
// already-constructed implementation (the provider's sync-update path:
// evaluator.UpdateState / flagd-core SetState). The same config is reloaded
// every iteration; both implementations fully parse + validate it each time.
// Note the evaluator loads and validates the config on one loader instance
// outside the pool (go/evaluator.go UpdateState). Stateful mode then refreshes
// the pool (min 2, max GOMAXPROCS) from it; cache mode parses once and the
// instances compile lazily. Wall time is reported.
//
// L1 deliberately does not await background work (awaitBackground, #375):
// the load is what it times. With permissive validation, the first load of
// a fresh evaluator posts a background validation job (later loads of the
// same bytes post none), so the first iterations may overlap the validator
// module's compile on first use and that validation.
func BenchmarkL1(b *testing.B) {
	cfg := generateFlags(b, loadFlags(b), 1000)
	for _, f := range implFactories {
		b.Run(f.name, func(b *testing.B) {
			im, err := f.new()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(im.close)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := im.load(cfg); err != nil {
					b.Fatalf("%s: load: %v", f.name, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/1e6, "ms/load")
			// sanity: a generated targeting flag resolves as expected
			s := evalScenario{id: "L1", flagKey: "flag-1", isBool: true, check: wantBool(true)}
			assertExpected(b, f.name, im, s, smallCtx())
		})
	}
}

// BenchmarkM1 measures memory retained by an implementation holding 10,000
// generated flags. Each iteration: GC twice, snapshot MemStats, construct the
// implementation and load the flags, GC twice, snapshot again; the
// implementation is kept alive across the second snapshot.
//
//	MB-heap   HeapAlloc delta (live heap bytes; wazero linear memory is a Go
//	          []byte so WASM memory of every pool instance is included)
//	MB-inuse  HeapInuse delta (spans in use, includes fragmentation)
//	MB-rss    VmRSS delta from /proc/self/status (Linux only; only meaningful
//	          in a fresh process, run-go.sh runs M1 one process per sample)
//
// The delta includes the implementation's empty footprint (for the evaluator:
// wazero runtime + the pool's min 2 instances); MB-empty-heap reports that part alone.
// Run with -benchtime=1x.
func BenchmarkM1(b *testing.B) {
	cfg := generateFlags(b, loadFlags(b), 10000)
	for _, f := range implFactories {
		b.Run(f.name, func(b *testing.B) {
			var heap, inuse, rss, empty float64
			for i := 0; i < b.N; i++ {
				h, u, r, e := measureRetained(b, f, cfg)
				heap += h
				inuse += u
				rss += r
				empty += e
			}
			n := float64(b.N)
			b.ReportMetric(heap/n, "MB-heap")
			b.ReportMetric(inuse/n, "MB-inuse")
			b.ReportMetric(rss/n, "MB-rss")
			b.ReportMetric(empty/n, "MB-empty-heap")
		})
	}
}

func settle() runtime.MemStats {
	runtime.GC()
	debug.FreeOSMemory()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

const mb = 1024 * 1024

func measureRetained(b *testing.B, f implFactory, cfg string) (heap, inuse, rss, empty float64) {
	b.StopTimer()
	before := settle()
	rssBefore := readRSS()
	b.StartTimer()

	im, err := f.new()
	if err != nil {
		b.Fatal(err)
	}
	b.StopTimer()
	mid := settle()
	b.StartTimer()
	if err := im.load(cfg); err != nil {
		b.Fatalf("%s: load: %v", f.name, err)
	}
	b.StopTimer()
	after := settle()
	rssAfter := readRSS()
	// sanity + keep alive past the snapshot
	s := evalScenario{id: "M1", flagKey: "flag-9999", isBool: true, check: wantBool(true)}
	assertExpected(b, f.name, im, s, smallCtx())
	im.close()
	runtime.KeepAlive(im)
	b.StartTimer()

	heap = (float64(after.HeapAlloc) - float64(before.HeapAlloc)) / mb
	inuse = (float64(after.HeapInuse) - float64(before.HeapInuse)) / mb
	rss = (rssAfter - rssBefore) / mb
	empty = (float64(mid.HeapAlloc) - float64(before.HeapAlloc)) / mb
	return
}

// readRSS returns VmRSS in bytes (0 where /proc is unavailable).
func readRSS() float64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				kb, _ := strconv.ParseFloat(fields[1], 64)
				return kb * 1024
			}
		}
	}
	return 0
}

package evaluator

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
)

// samePrepared fails unless the prepared result equals EvaluateFlag's, field
// for field (including the decoded extras).
func samePrepared(t *testing.T, what string, got, want *EvaluationResult) {
	t.Helper()
	if got.ruleReason != want.ruleReason || !reflect.DeepEqual(normalized(got), normalized(want)) {
		t.Errorf("%s:\n prepared %+v\n evaluate %+v", what, got, want)
	}
}

// Every flag of every golden configuration, against every golden context:
// EvaluatePrepared gives what EvaluateFlag gives on the same configuration,
// in both modes, and the core's golden result.
func TestPreparedMatchesGolden(t *testing.T) {
	golden := loadGolden(t)
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(compileCache))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			compared := 0
			for _, cfg := range golden.Configs {
				b, err := os.ReadFile(filepath.Join("..", cfg.Path))
				if err != nil {
					t.Fatalf("%s: %v (testbed submodule missing? git submodule update --init testbed)", cfg.Path, err)
				}
				prepared, err := e.PrepareFlags(string(b))
				if err != nil {
					t.Fatalf("%s: %v", cfg.Path, err)
				}
				if r := e.UpdateState(string(b)); !r.Success {
					t.Fatalf("%s: %v", cfg.Path, r.Error)
				}
				keys := make([]string, 0, len(cfg.Results))
				for k := range cfg.Results {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, key := range keys {
					p, ok := prepared[key]
					if !ok {
						// Not in the configuration: the host's FLAG_NOT_FOUND.
						if cfg.Results[key][0].ErrorCode != ErrorFlagNotFound {
							t.Errorf("%s/%s: not prepared", cfg.Path, key)
						}
						continue
					}
					if p.Key() != key {
						t.Errorf("%s/%s: prepared under %q", cfg.Path, key, p.Key())
					}
					for i, ctx := range golden.Contexts {
						got := e.EvaluatePrepared(p, ctx)
						samePrepared(t, fmt.Sprintf("%s/%s ctx %d", cfg.Path, key, i), got, e.EvaluateFlag(key, ctx))
						want := normalized(cfg.Results[key][i])
						if want.Variant == "" {
							want.Reason = publicReason(want.Reason)
						}
						if !reflect.DeepEqual(normalized(got), want) {
							t.Errorf("%s/%s ctx %d: golden\n got  %+v\n want %+v", cfg.Path, key, i, got, want)
						}
						compared++
					}
				}
			}
			if compared < 1000 {
				t.Fatalf("only %d evaluations compared", compared)
			}
			t.Logf("%d evaluations compared", compared)
		})
	}
}

// The typed-golden configuration (#252): every flag the fixture lists gives
// the same result prepared as through EvaluateFlag (the typed methods build
// on that result).
func TestPreparedMatchesTypedGoldenConfig(t *testing.T) {
	f, err := os.Open("../tests/fixtures/typed-golden.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	var path string
	flags := map[string]bool{}
	for n := 0; scanner.Scan(); n++ {
		var line struct {
			Path string `json:"path"`
			Flag string `json:"flag"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			path = line.Path
		} else {
			flags[line.Flag] = true
		}
	}
	b, err := os.ReadFile(filepath.Join("..", path))
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(string(b))
	if err != nil {
		t.Fatal(err)
	}
	if r := e.UpdateState(string(b)); !r.Success {
		t.Fatal(r.Error)
	}
	ctxs := []map[string]interface{}{nil, {"targetingKey": "user-1", "email": "a@example.com", "age": 30}}
	for key := range flags {
		p, ok := prepared[key]
		if !ok {
			if r := e.EvaluateFlag(key, nil); r.ErrorCode != ErrorFlagNotFound {
				t.Errorf("%s: not prepared", key)
			}
			continue
		}
		for i, ctx := range ctxs {
			samePrepared(t, fmt.Sprintf("%s ctx %d", key, i), e.EvaluatePrepared(p, ctx), e.EvaluateFlag(key, ctx))
		}
	}
}

// The flag key is the one in the configuration: $flagd.flagKey and the
// default fractional bucketing seed are the real key's, so prepared flags
// bucket exactly as EvaluateFlag does (no composite keys).
func TestPreparedUsesRealFlagKey(t *testing.T) {
	const cfg = `{"flags": {
	  "keyed": {"state": "ENABLED", "defaultVariant": "no", "variants": {"yes": true, "no": false},
	    "targeting": {"if": [{"==": [{"var": "$flagd.flagKey"}, "keyed"]}, "yes", "no"]}},
	  "split": {"state": "ENABLED", "defaultVariant": "a",
	    "variants": {"a": "a", "b": "b", "c": "c", "d": "d"},
	    "targeting": {"fractional": [["a", 25], ["b", 25], ["c", 25], ["d", 25]]}}}}`
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r := e.UpdateState(cfg); !r.Success {
		t.Fatal(r.Error)
	}
	if r := e.EvaluatePrepared(prepared["keyed"], nil); r.Variant != "yes" {
		t.Fatalf("$flagd.flagKey: %+v", r)
	}
	buckets := map[string]int{}
	for i := 0; i < 200; i++ {
		ctx := map[string]interface{}{"targetingKey": fmt.Sprintf("user-%d", i)}
		got := e.EvaluatePrepared(prepared["split"], ctx)
		samePrepared(t, fmt.Sprintf("split user-%d", i), got, e.EvaluateFlag("split", ctx))
		buckets[got.Variant]++
	}
	if len(buckets) != 4 {
		t.Fatalf("buckets %v", buckets)
	}
}

// wasmCalls is the number of WASM calls the pool's instances have made
// through wasmInstance.call (call it while no evaluation runs).
func wasmCalls(e *FlagEvaluator) uint64 {
	var n uint64
	insts := e.pool.takeIdle()
	for _, inst := range insts {
		n += inst.calls
	}
	for _, inst := range insts {
		e.pool.put(inst)
	}
	return n
}

// A static, disabled or constant-folded flag is answered from the value:
// no WASM call.
func TestPreparedStaticWithoutWASM(t *testing.T) {
	const cfg = `{"metadata": {"team": "x"}, "flags": {
	  "static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": {"deep": [1]}, "off": {}}},
	  "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
	  "folded": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [true, "on", "off"]}},
	  "targeted": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [{"var": "x"}, "on", "off"]}}}}`
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before := wasmCalls(e)
	got := map[string]*EvaluationResult{}
	for _, k := range []string{"static", "off", "folded"} {
		got[k] = e.EvaluatePrepared(prepared[k], map[string]interface{}{"targetingKey": "u"})
	}
	if n := wasmCalls(e) - before; n != 0 {
		t.Fatalf("%d WASM calls for flags answered from the value", n)
	}
	// The counter counts: a targeting flag calls the module.
	e.EvaluatePrepared(prepared["targeted"], map[string]interface{}{"x": true})
	if wasmCalls(e) == before {
		t.Fatal("no WASM call counted for a targeting flag")
	}
	if r := got["static"]; r.Reason != ReasonStatic || r.Variant != "on" || r.FlagMetadata["team"] != "x" {
		t.Errorf("static: %+v", r)
	}
	if r := got["off"]; r.Reason != ReasonDisabled {
		t.Errorf("off: %+v", r)
	}
	if r := got["folded"]; r.Reason != ReasonTargetingMatch || r.Variant != "on" {
		t.Errorf("folded: %+v", r)
	}
	// Results are the caller's: modifying one changes no later result.
	got["static"].Value.(map[string]interface{})["deep"].([]interface{})[0] = 2.0
	got["static"].FlagMetadata["team"] = "y"
	r := e.EvaluatePrepared(prepared["static"], nil)
	if r.Value.(map[string]interface{})["deep"].([]interface{})[0] != 1.0 || r.FlagMetadata["team"] != "x" {
		t.Errorf("shared result modified: %+v", r)
	}
}

// The context is filtered to the rule's keys before the boundary: a key the
// rule does not read is never serialized, as with EvaluateFlag.
func TestPreparedFiltersContext(t *testing.T) {
	const cfg = `{"flags": {"f": {"state": "ENABLED", "defaultVariant": "no", "variants": {"yes": true, "no": false},
	  "targeting": {"if": [{"==": [{"var": "a"}, 1]}, "yes", "no"]}}}}`
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p := prepared["f"]
	if p.plan == nil || !reflect.DeepEqual(p.plan.keys, []string{"a", "targetingKey"}) {
		t.Fatalf("plan %+v", p.plan)
	}
	ctx := map[string]interface{}{"a": 1, "unrelated": make(chan int), "big": strings.Repeat("x", 2*maxContextSize)}
	if r := e.EvaluatePrepared(p, ctx); r.Variant != "yes" || r.ErrorCode != "" {
		t.Fatalf("filtered: %+v", r)
	}
	// Without a plan the whole context is sent, and an unserializable value
	// is INVALID_CONTEXT.
	p.plan = nil
	if r := e.EvaluatePrepared(p, ctx); r.ErrorCode != ErrorInvalidContext {
		t.Fatalf("unfiltered: %+v", r)
	}
}

// The zero value, a rejected configuration and Close.
func TestPreparedErrors(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	if r := e.EvaluatePrepared(PreparedFlag{}, nil); r.ErrorCode != ErrorGeneral || r.FlagMetadata == nil {
		t.Errorf("zero value: %+v", r)
	}
	if _, err := e.PrepareFlags(`{"flags": `); err == nil {
		t.Error("invalid JSON prepared")
	}
	if _, err := e.PrepareFlags(`{"flags": {"x": {"state": "ENABLED", "variants": "nope"}}}`); err == nil {
		t.Error("strict validation did not reject")
	}
	prepared, err := e.PrepareFlags(`{"flags": {"s": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	// PrepareFlags changes nothing in the evaluator's own configuration.
	if r := e.EvaluateFlag("s", nil); r.ErrorCode != ErrorFlagNotFound {
		t.Errorf("PrepareFlags loaded the configuration: %+v", r)
	}
	e.Close()
	if r := e.EvaluatePrepared(prepared["s"], nil); r.ErrorCode != ErrorGeneral || r.ErrorMessage != errClosedMessage {
		t.Errorf("after Close: %+v", r)
	}
	if _, err := e.PrepareFlags(`{"flags": {}}`); err == nil || !strings.Contains(err.Error(), errClosedMessage) {
		t.Errorf("PrepareFlags after Close: %v", err)
	}
}

// generationConfig is a configuration of n targeting flags whose definitions
// differ per generation g: every generation compiles n new entries.
func generationConfig(g, n int) string {
	var b strings.Builder
	b.WriteString(`{"flags": {`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"flag-%d": {"state": "ENABLED", "defaultVariant": "no", "variants": {"yes": true, "no": false},
		  "targeting": {"if": [{"in": [{"var": "email"}, ["g%d-%d@example.com", "other@example.com"]]}, "yes", "no"]}}`, i, g, i)
	}
	b.WriteString(`}}`)
	return b.String()
}

// Prepare, evaluate, Forget, many times over: the compile caches hold at
// most one generation and the instances' memory stops growing.
func TestPreparedForgetBoundsMemory(t *testing.T) {
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			testPreparedForgetBoundsMemory(t, compileCache)
		})
	}
}

func testPreparedForgetBoundsMemory(t *testing.T, compileCache bool) {
	const n, generations = 50, 200
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(compileCache))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	// Stateful mode: the image holds a configuration of its own.
	if r := e.UpdateState(generationConfig(-1, n)); !r.Success {
		t.Fatal(r.Error)
	}
	ctx := map[string]interface{}{"email": "other@example.com"}
	var prev map[string]PreparedFlag
	var pages []uint32
	for g := 0; g < generations; g++ {
		prepared, err := e.PrepareFlags(generationConfig(g, n))
		if err != nil {
			t.Fatal(err)
		}
		for k, p := range prepared {
			if r := e.EvaluatePrepared(p, ctx); r.Variant != "yes" {
				t.Fatalf("gen %d %s: %+v", g, k, r)
			}
		}
		for k, old := range prev {
			if !old.Same(prepared[k]) {
				e.Forget(old)
			}
		}
		prev = prepared
		if g >= 20 {
			for _, inst := range e.pool.takeIdle() {
				pages = append(pages, inst.module.Memory().Size()/wasmPageSize)
				e.pool.put(inst)
			}
		}
	}
	// The last Forget applies on the next use; until then the cache holds
	// the last two generations at most.
	if got := e.CompileCacheLen(); got > 2*n {
		t.Fatalf("compile cache holds %d flags, want at most %d", got, 2*n)
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i] < pages[j] })
	if len(pages) == 0 || pages[len(pages)-1] > pages[0]+16 {
		t.Fatalf("instance memory kept growing: %d to %d pages", pages[0], pages[len(pages)-1])
	}
}

// Forgetting a value still in use only costs a recompile; the log trims
// itself, and an instance behind the trimmed part clears its cache.
func TestPreparedForgetStillInUse(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(generationConfig(0, 3))
	if err != nil {
		t.Fatal(err)
	}
	ctx := map[string]interface{}{"email": "g0-1@example.com"}
	p := prepared["flag-1"]
	want := e.EvaluatePrepared(p, ctx)
	if want.Variant != "yes" {
		t.Fatalf("%+v", want)
	}
	for _, q := range prepared {
		e.EvaluatePrepared(q, ctx)
	}
	e.Forget(p)
	samePrepared(t, "after Forget", e.EvaluatePrepared(p, ctx), want)
	if got := e.CompileCacheLen(); got != 3 {
		t.Fatalf("cache %d, want 3 (one forgotten, compiled again)", got)
	}
	// More forgotten hashes than the log keeps: the instance, behind the
	// trimmed part, clears its cache on its next use.
	junk := make([]uint64, maxForgetLog+1)
	e.forgets.add(junk)
	samePrepared(t, "after trim", e.EvaluatePrepared(p, ctx), want)
	if got := e.CompileCacheLen(); got != 1 {
		t.Fatalf("cache %d, want 1 after a full clear", got)
	}
}

// Preparing the same configuration again gives the same values: forgetting
// the old ones that are not Same evicts nothing, and a changed flag is not
// Same.
func TestPreparedSame(t *testing.T) {
	const cfg = `{"metadata": {"team": "x"}, "flags": {
	  "static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
	  "a": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [{"var": "x"}, "on", "off"]}},
	  "b": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [{"var": "y"}, "on", "off"]}}}}`
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	old, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range old {
		e.EvaluatePrepared(p, map[string]interface{}{"x": 1, "y": 1})
	}
	again, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for k, p := range old {
		if !p.Same(again[k]) {
			t.Errorf("%s: not Same after preparing the same configuration", k)
		}
		if !again[k].Same(p) {
			t.Errorf("%s: Same is not symmetric", k)
		}
		if !old[k].Same(p) {
			t.Errorf("%s: not Same as itself", k)
		}
	}
	before := e.CompileCacheLen()
	for k, p := range old {
		if !p.Same(again[k]) {
			e.Forget(p)
		}
	}
	for _, p := range again {
		e.EvaluatePrepared(p, map[string]interface{}{"x": 1, "y": 1})
	}
	if got := e.CompileCacheLen(); got != before || before != 2 {
		t.Fatalf("cache %d after the sync loop, want %d (2)", got, before)
	}

	// A changed rule, a changed flag-set metadata, another key.
	changed, err := e.PrepareFlags(strings.Replace(cfg, `{"var": "y"}`, `{"var": "z"}`, 1))
	if err != nil {
		t.Fatal(err)
	}
	if changed["b"].Same(old["b"]) || !changed["a"].Same(old["a"]) {
		t.Error("changed rule: b must differ, a must not")
	}
	meta, err := e.PrepareFlags(strings.Replace(cfg, `"team": "x"`, `"team": "y"`, 1))
	if err != nil {
		t.Fatal(err)
	}
	if meta["a"].Same(old["a"]) || meta["static"].Same(old["static"]) {
		t.Error("changed flag-set metadata: values must differ")
	}
	if old["a"].Same(old["b"]) || old["a"].Same(old["static"]) || old["static"].Same(old["a"]) {
		t.Error("different flags are Same")
	}
	var zero PreparedFlag
	if !zero.IsZero() || old["a"].IsZero() || old["static"].IsZero() || !zero.Same(PreparedFlag{}) || zero.Same(old["a"]) {
		t.Error("zero value")
	}
}

// A small configuration is prepared on a pool instance (no loader); a large
// one on a loader spawned from the validator image, which is retired, not
// added to the pool (#309); in stateful mode the current configuration keeps
// serving from the pool's instances.
func TestPreparedLoaderRetired(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(2), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	cfgA := generationConfig(1, 20)
	if r := e.UpdateState(cfgA); !r.Success {
		t.Fatal(r.Error)
	}
	ctx := map[string]interface{}{"email": "g1-3@example.com"}
	want := e.EvaluateFlag("flag-3", ctx)
	if want.Variant != "yes" {
		t.Fatalf("%+v", want)
	}

	retired, size := e.retired.Load(), e.pool.len()
	if _, err := e.PrepareFlags(generationConfig(2, 1)); err != nil {
		t.Fatal(err)
	}
	if e.retired.Load() != retired || e.pool.len() != size {
		t.Fatalf("small configuration: %d retired, pool %d (was %d, %d)", e.retired.Load(), e.pool.len(), retired, size)
	}

	big := generationConfig(2, 400)
	if len(big) <= maxPooledPrepare {
		t.Fatalf("configuration of %d bytes is not large", len(big))
	}
	first := e.pool.takeIdle()
	if len(first) != 1 {
		t.Fatalf("%d idle instances, want 1", len(first))
	}
	retired = e.retired.Load()
	prepared, err := e.PrepareFlags(big)
	if err != nil {
		t.Fatal(err)
	}
	if e.pool.len() != 1 || e.retired.Load() != retired+1 {
		t.Fatalf("large configuration: pool %d, %d retired, want the loader retired (pool 1, 1 retired)",
			e.pool.len(), e.retired.Load()-retired)
	}
	// With the first instance held, the evaluations run on a new instance of
	// the current generation.
	samePrepared(t, "cfgA on a new instance", e.EvaluateFlag("flag-3", ctx), want)
	if r := e.EvaluatePrepared(prepared["flag-3"], map[string]interface{}{"email": "g2-3@example.com"}); r.Variant != "yes" {
		t.Errorf("prepared on a new instance: %+v", r)
	}
	for _, inst := range first {
		e.pool.put(inst)
	}
}

// EvaluatePrepared and EvaluateFlag in parallel with PrepareFlags,
// UpdateState and Forget (log trims and the cache limit included): every
// result stays correct (run with -race).
func TestPreparedConcurrent(t *testing.T) {
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithPoolMin(2), WithPoolMax(4), WithCompileCache(compileCache), WithCompileCacheLimit(40))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			const n = 30
			if r := e.UpdateState(generationConfig(0, n)); !r.Success {
				t.Fatal(r.Error)
			}
			stable, err := e.PrepareFlags(generationConfig(0, n))
			if err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			errs := make(chan error, 8)
			var wg sync.WaitGroup
			for w := 0; w < 6; w++ {
				wg.Add(1)
				go func(w int) {
					defer wg.Done()
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
						}
						k := fmt.Sprintf("flag-%d", (w+i)%n)
						ctx := map[string]interface{}{"email": fmt.Sprintf("g0-%d@example.com", (w+i)%n)}
						if r := e.EvaluatePrepared(stable[k], ctx); r.Variant != "yes" {
							errs <- fmt.Errorf("prepared %s: %+v", k, r)
							return
						}
						if r := e.EvaluateFlag(k, ctx); r.Variant != "yes" || r.ErrorCode != "" {
							errs <- fmt.Errorf("evaluate %s: %+v", k, r)
							return
						}
					}
				}(w)
			}
			var prev map[string]PreparedFlag
			for round := 1; round <= 40; round++ {
				next, err := e.PrepareFlags(generationConfig(round, n))
				if err != nil {
					t.Fatal(err)
				}
				// Same rules, a new generation each time: EvaluateFlag's
				// answer is exact while instances switch generations.
				if r := e.UpdateState(generationConfig(0, n)); !r.Success {
					t.Fatal(r.Error)
				}
				for _, p := range prev {
					e.Forget(p)
				}
				e.Forget(stable["flag-1"]) // still in use: compiles again
				if round%10 == 0 {
					e.forgets.add(make([]uint64, maxForgetLog+1)) // trim the log
				}
				prev = next
			}
			close(stop)
			wg.Wait()
			close(errs)
			for err := range errs {
				t.Error(err)
			}
		})
	}
}

// Forget after Close does nothing.
func TestPreparedForgetAfterClose(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := e.PrepareFlags(generationConfig(0, 2))
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	epoch := e.forgets.epoch.Load()
	e.Forget(prepared["flag-0"], prepared["flag-1"])
	if e.forgets.epoch.Load() != epoch {
		t.Fatal("Forget after Close logged hashes")
	}
}

// A pooled prepare (a small configuration) runs on the very instance that
// serves the evaluator's own configuration: that configuration and the
// instance's compile cache survive it, in both modes, also for configurations
// with the same flag keys and for rejected ones.
func TestPreparedPooledKeepsState(t *testing.T) {
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(compileCache))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			const n = 20
			if r := e.UpdateState(generationConfig(1, n)); !r.Success {
				t.Fatal(r.Error)
			}
			ctxs := []map[string]interface{}{{"email": "g1-3@example.com"}, {"email": "nobody@example.com"}}
			want := map[string]*EvaluationResult{}
			for i := 0; i < n; i++ {
				for c, ctx := range ctxs {
					k := fmt.Sprintf("flag-%d", i)
					want[fmt.Sprintf("%s/%d", k, c)] = e.EvaluateFlag(k, ctx)
				}
			}
			insts := e.pool.instances()
			if len(insts) != 1 {
				t.Fatalf("%d instances, want 1", len(insts))
			}
			inst, retired := insts[0], e.retired.Load()
			cacheLen := inst.cacheLen

			for g := 2; g < 52; g++ {
				// The same keys, other rules.
				if _, err := e.PrepareFlags(generationConfig(g, n)); err != nil {
					t.Fatal(err)
				}
				if _, err := e.PrepareFlags(`{"flags": {"flag-1": {"state": "ENABLED", "variants": "nope"}}}`); err == nil {
					t.Fatal("rejected configuration prepared")
				}
			}
			if got := e.pool.instances(); len(got) != 1 || got[0] != inst || e.retired.Load() != retired {
				t.Fatalf("the instance was replaced (%d retired, was %d)", e.retired.Load(), retired)
			}
			if inst.cacheLen != cacheLen {
				t.Fatalf("cacheLen %d, was %d", inst.cacheLen, cacheLen)
			}
			// Still the one instance: the evaluations run on it.
			for i := 0; i < n; i++ {
				for c, ctx := range ctxs {
					k := fmt.Sprintf("flag-%d", i)
					samePrepared(t, fmt.Sprintf("%s ctx %d after pooled prepares", k, c), e.EvaluateFlag(k, ctx), want[fmt.Sprintf("%s/%d", k, c)])
				}
			}
			if got := e.pool.instances(); len(got) != 1 || got[0] != inst {
				t.Fatal("evaluated on another instance")
			}
		})
	}
}

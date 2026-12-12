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
	"testing"
	"time"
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

// A static or disabled flag is answered from the value: no instance is
// checked out, so it answers while every instance is busy.
func TestPreparedStaticWithoutInstance(t *testing.T) {
	const cfg = `{"metadata": {"team": "x"}, "flags": {
	  "static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": {"deep": [1]}, "off": {}}},
	  "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
	  "folded": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [true, "on", "off"]}}}}`
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(cfg)
	if err != nil {
		t.Fatal(err)
	}
	busy := e.pool.takeIdle()
	if len(busy) != e.pool.len() {
		t.Fatalf("%d of %d instances taken", len(busy), e.pool.len())
	}
	done := make(chan map[string]*EvaluationResult)
	go func() {
		out := map[string]*EvaluationResult{}
		for k, p := range prepared {
			out[k] = e.EvaluatePrepared(p, map[string]interface{}{"targetingKey": "u"})
		}
		done <- out
	}()
	var got map[string]*EvaluationResult
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a static flag waited for an instance")
	}
	for _, inst := range busy {
		e.pool.put(inst)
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
	const n, generations = 50, 200
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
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
		if prev != nil {
			for _, p := range prev {
				e.Forget(p)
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

package evaluator

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// goldenModes are the evaluator configurations the golden tests run in; the
// spawned ones retire every instance after each configuration.
var goldenModes = []struct {
	name    string
	opts    []Option
	respawn bool
}{
	{"stateful", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, false},
	{"compile-cache", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}, false},
	{"stateful-spawned", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, true},
	{"compile-cache-spawned", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}, true},
	{"compile-cache-limit-1", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCacheLimit(1)}, false},
}

// goldenWant is the golden result as the evaluator reports it.
func goldenWant(r *EvaluationResult) EvaluationResult {
	want := normalized(r)
	if want.Variant == "" {
		want.Reason = publicReason(want.Reason)
	}
	return want
}

// EvaluateAll gives, for every flag of every golden configuration against
// every golden context, what EvaluateFlag gives (field for field, unexported
// ones included) and the core's golden result.
func TestEvaluateAllMatchesGolden(t *testing.T) {
	golden := loadGolden(t)
	for _, m := range goldenModes {
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if all := e.EvaluateAll(golden.Contexts[1]); len(all) != 0 {
				t.Fatalf("before the first configuration: %d results", len(all))
			}
			compared := 0
			for _, cfg := range golden.Configs {
				b, err := os.ReadFile(filepath.Join("..", cfg.Path))
				if err != nil {
					t.Fatalf("%s: %v (testbed submodule missing? git submodule update --init testbed)", cfg.Path, err)
				}
				if r := e.UpdateState(string(b)); !r.Success {
					t.Fatalf("%s: update failed: %v", cfg.Path, r.Error)
				}
				if m.respawn {
					retireAll(t, e)
				}
				for i, ctx := range golden.Contexts {
					all := e.EvaluateAll(ctx)
					for key, results := range cfg.Results {
						got, ok := all[key]
						if !ok {
							// Not in the configuration (the golden missing flag).
							if results[i].ErrorCode != ErrorFlagNotFound {
								t.Errorf("%s/%s: no result", cfg.Path, key)
							}
							continue
						}
						if want := e.EvaluateFlag(key, ctx); !reflect.DeepEqual(got, want) {
							t.Errorf("%s/%s ctx %d: per flag\n got  %+v\n want %+v", cfg.Path, key, i, got, want)
						}
						if want := goldenWant(results[i]); !reflect.DeepEqual(normalized(got), want) {
							t.Errorf("%s/%s ctx %d: golden\n got  %+v\n want %+v", cfg.Path, key, i, got, want)
						}
						compared++
					}
					if len(all) != len(cfg.Results)-1 {
						t.Errorf("%s ctx %d: %d results for %d flags", cfg.Path, i, len(all), len(cfg.Results)-1)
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

// EvaluatePreparedFlags gives, flag for flag, what EvaluatePrepared gives,
// and the golden result, in input order (a zero value included).
func TestEvaluatePreparedFlagsMatchesGolden(t *testing.T) {
	golden := loadGolden(t)
	for _, m := range goldenModes {
		if m.respawn {
			continue
		}
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			compared := 0
			for _, cfg := range golden.Configs {
				b, err := os.ReadFile(filepath.Join("..", cfg.Path))
				if err != nil {
					t.Fatal(err)
				}
				prepared, err := e.PrepareFlags(string(b))
				if err != nil {
					t.Fatalf("%s: %v", cfg.Path, err)
				}
				keys := make([]string, 0, len(prepared))
				for k := range prepared {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				flags := make([]PreparedFlag, 0, len(keys)+1)
				for _, k := range keys {
					flags = append(flags, prepared[k])
				}
				flags = append(flags, PreparedFlag{})
				for i, ctx := range golden.Contexts {
					got := e.EvaluatePreparedFlags(flags, ctx)
					if len(got) != len(flags) {
						t.Fatalf("%d results for %d flags", len(got), len(flags))
					}
					for j, p := range flags {
						want := e.EvaluatePrepared(p, ctx)
						if !reflect.DeepEqual(got[j], want) {
							t.Errorf("%s/%s ctx %d: per flag\n got  %+v\n want %+v", cfg.Path, p.Key(), i, got[j], want)
						}
						if p.IsZero() {
							continue
						}
						if want := goldenWant(cfg.Results[p.Key()][i]); !reflect.DeepEqual(normalized(got[j]), want) {
							t.Errorf("%s/%s ctx %d: golden\n got  %+v\n want %+v", cfg.Path, p.Key(), i, got[j], want)
						}
						compared++
					}
				}
			}
			if compared < 1000 {
				t.Fatalf("only %d evaluations compared", compared)
			}
		})
	}
}

const batchConfig = `{"metadata": {"team": "x"}, "flags": {
  "static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": {"deep": [1]}, "off": {}}},
  "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
  "tier": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
    "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}},
  "obj": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": {"n": [1]}, "b": {"n": [2]}},
    "targeting": {"if": [{"var": "tier"}, "b", null]}},
  "missing": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "a"},
    "targeting": {"if": [{"var": "tier"}, "nope", null]}},
  "whole": {"state": "ENABLED", "defaultVariant": "no", "variants": {"yes": true, "no": false},
    "targeting": {"if": [{"var": {"cat": ["ti", "er"]}}, "yes", "no"]}}}}`

func newBatchEvaluator(t *testing.T, opts ...Option) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(append([]Option{WithPoolMin(1), WithPoolMax(1)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if r := e.UpdateState(batchConfig); !r.Success {
		t.Fatal(r.Error)
	}
	return e
}

// parseErrorOffset is the byte offset in the core's context parse error. A
// whole context is serialized in map order, so the offset of the same bad
// value varies from call to call, per flag as in a batch.
var parseErrorOffset = regexp.MustCompile(`at byte \d+`)

// sameResult compares two results, a context parse error's offset aside.
func sameResult(got, want *EvaluationResult) bool {
	g, w := *got, *want
	if g.ErrorCode == ErrorParseError && w.ErrorCode == ErrorParseError {
		g.ErrorMessage = parseErrorOffset.ReplaceAllString(g.ErrorMessage, "at byte N")
		w.ErrorMessage = parseErrorOffset.ReplaceAllString(w.ErrorMessage, "at byte N")
	}
	return reflect.DeepEqual(g, w)
}

// sameAsPerFlag checks EvaluateAll against EvaluateFlag for ctx, and
// EvaluatePreparedFlags against EvaluatePrepared.
func sameAsPerFlag(t *testing.T, e *FlagEvaluator, ctx map[string]interface{}) map[string]*EvaluationResult {
	t.Helper()
	all := e.EvaluateAll(ctx)
	for k, got := range all {
		if want := e.EvaluateFlag(k, ctx); !sameResult(got, want) {
			t.Errorf("%s:\n got  %+v\n want %+v", k, got, want)
		}
	}
	prepared, err := e.PrepareFlags(batchConfig)
	if err != nil {
		t.Fatal(err)
	}
	var flags []PreparedFlag
	for _, p := range prepared {
		flags = append(flags, p)
	}
	for i, got := range e.EvaluatePreparedFlags(flags, ctx) {
		if want := e.EvaluatePrepared(flags[i], ctx); !sameResult(got, want) {
			t.Errorf("prepared %s:\n got  %+v\n want %+v", flags[i].Key(), got, want)
		}
	}
	return all
}

// A context that cannot be sent whole, under a key only some rules read, gives
// every flag the result of its own evaluation: an error only for the flags
// whose filtered context has the bad value. The host cannot serialize it (a
// value JSON cannot represent), it is over the limit, or the module cannot
// parse it (nested deeper than its parser allows).
func TestBatchContextFallback(t *testing.T) {
	deep := interface{}(1.0)
	for range 5000 {
		deep = []interface{}{deep}
	}
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e := newBatchEvaluator(t, WithCompileCache(compileCache))
			for name, c := range map[string]struct {
				ctx  map[string]interface{}
				code string // whole's error (it reads the whole context)
			}{
				"nan":      {map[string]interface{}{"tier": "gold", "other": math.NaN()}, ErrorInvalidContext},
				"oversize": {map[string]interface{}{"tier": "gold", "other": strings.Repeat("x", maxContextSize)}, ErrorInvalidContext},
				"deep":     {map[string]interface{}{"tier": "gold", "other": deep}, ErrorParseError},
			} {
				all := sameAsPerFlag(t, e, c.ctx)
				if r := all["tier"]; r.Variant != "on" {
					t.Errorf("%s: tier: %+v", name, r)
				}
				if r := all["obj"]; r.Variant != "b" {
					t.Errorf("%s: obj: %+v", name, r)
				}
				if r := all["whole"]; r.ErrorCode != c.code {
					t.Errorf("%s: whole: %+v", name, r)
				}
			}
		})
	}
}

// A compile cache cleared mid-batch (WithCompileCacheLimit) counts only the
// prepared flags compiled since: never more than the cache holds.
func TestBatchPreparedLenAfterClear(t *testing.T) {
	e := newBatchEvaluator(t, WithCompileCacheLimit(1))
	prepared, err := e.PrepareFlags(batchConfig)
	if err != nil {
		t.Fatal(err)
	}
	flags := []PreparedFlag{prepared["tier"], prepared["obj"], prepared["missing"], prepared["whole"]}
	for _, ctx := range []map[string]interface{}{{"tier": "gold"}, {"tier": "x", "other": math.NaN()}} {
		e.EvaluatePreparedFlags(flags, ctx)
		insts := e.pool.takeIdle()
		for _, inst := range insts {
			if inst.preparedLen > inst.cacheLen || inst.cacheLen > 1 {
				t.Errorf("preparedLen %d, cacheLen %d", inst.preparedLen, inst.cacheLen)
			}
			e.pool.put(inst)
		}
	}
}

// Every outcome of the batch configuration, with no context, an empty one
// and a few others, in both modes and with a compile cache of one flag.
func TestBatchMatchesPerFlag(t *testing.T) {
	for name, opts := range map[string][]Option{
		"stateful":      {WithCompileCache(false)},
		"compile-cache": {WithCompileCache(true)},
		"limit-1":       {WithCompileCacheLimit(1)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newBatchEvaluator(t, opts...)
			for _, ctx := range []map[string]interface{}{
				nil, {}, {"tier": "gold"}, {"tier": "x", "$flagd": map[string]interface{}{"flagKey": "spoof"}},
			} {
				for range 2 { // misses, then hits
					all := sameAsPerFlag(t, e, ctx)
					if len(all) != 6 {
						t.Fatalf("%d results", len(all))
					}
				}
			}
			all := e.EvaluateAll(map[string]interface{}{"tier": "gold"})
			if r := all["missing"]; r.ErrorCode != ErrorGeneral {
				t.Errorf("missing: %+v", r)
			}
			if r := all["off"]; r.Reason != ReasonDisabled {
				t.Errorf("off: %+v", r)
			}
		})
	}
}

// Results are the caller's: modifying one changes no later result.
func TestBatchResultsAreOwned(t *testing.T) {
	e := newBatchEvaluator(t)
	ctx := map[string]interface{}{"tier": "gold"}
	all := e.EvaluateAll(ctx)
	all["static"].Value.(map[string]interface{})["deep"].([]interface{})[0] = 2.0
	all["obj"].Value.(map[string]interface{})["n"].([]interface{})[0] = 9.0
	all["tier"].FlagMetadata["team"] = "y"
	all["static"].FlagMetadata["team"] = "y"
	again := e.EvaluateAll(ctx)
	if again["static"].Value.(map[string]interface{})["deep"].([]interface{})[0] != 1.0 ||
		again["obj"].Value.(map[string]interface{})["n"].([]interface{})[0] != 2.0 ||
		again["tier"].FlagMetadata["team"] != "x" || again["static"].FlagMetadata["team"] != "x" {
		t.Errorf("shared result modified: %+v", again)
	}
}

// In the steady state a batch is one WASM call; a batch of flags answered
// on the host is none.
func TestBatchWASMCalls(t *testing.T) {
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e := newBatchEvaluator(t, WithCompileCache(compileCache))
			ctx := map[string]interface{}{"tier": "x"}
			e.EvaluateAll(ctx) // compiles
			before := wasmCalls(e)
			e.EvaluateAll(ctx)
			if n := wasmCalls(e) - before; n != 1 {
				t.Errorf("EvaluateAll: %d WASM calls", n)
			}

			prepared, err := e.PrepareFlags(batchConfig)
			if err != nil {
				t.Fatal(err)
			}
			targeting := []PreparedFlag{prepared["tier"], prepared["obj"], prepared["whole"]}
			e.EvaluatePreparedFlags(targeting, ctx) // compiles
			before = wasmCalls(e)
			e.EvaluatePreparedFlags(targeting, ctx)
			if n := wasmCalls(e) - before; n != 1 {
				t.Errorf("EvaluatePreparedFlags: %d WASM calls", n)
			}
			before = wasmCalls(e)
			e.EvaluatePreparedFlags([]PreparedFlag{prepared["static"], prepared["off"], {}}, ctx)
			if n := wasmCalls(e) - before; n != 0 {
				t.Errorf("flags answered on the host: %d WASM calls", n)
			}
			if got := e.EvaluatePreparedFlags(nil, ctx); len(got) != 0 {
				t.Errorf("empty batch: %v", got)
			}
		})
	}
	// A configuration of static flags only needs no instance.
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.UpdateState(`{"flags": {"s": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": 1}}}}`)
	before := wasmCalls(e)
	if all := e.EvaluateAll(nil); all["s"].Value != 1.0 || wasmCalls(e) != before {
		t.Errorf("static only: %+v, %d calls", all, wasmCalls(e)-before)
	}
}

// After Close every flag is an ERROR result, as for single evaluations.
func TestBatchAfterClose(t *testing.T) {
	e := newBatchEvaluator(t)
	prepared, err := e.PrepareFlags(batchConfig)
	if err != nil {
		t.Fatal(err)
	}
	e.Close()
	ctx := map[string]interface{}{"tier": "gold"}
	all := e.EvaluateAll(ctx)
	if len(all) != 6 {
		t.Fatalf("%d results", len(all))
	}
	for k, got := range all {
		if want := e.EvaluateFlag(k, ctx); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got  %+v\n want %+v", k, got, want)
		}
	}
	for _, p := range prepared {
		got := e.EvaluatePreparedFlags([]PreparedFlag{p}, ctx)[0]
		if want := e.EvaluatePrepared(p, ctx); !reflect.DeepEqual(got, want) {
			t.Errorf("prepared %s:\n got  %+v\n want %+v", p.Key(), got, want)
		}
	}
}

// All results of one EvaluateAll come from the same configuration, while
// UpdateState swaps configurations: the flags answered on the host and the
// ones evaluated in WASM alike. In stateful mode this exercises the re-check
// of the instance's generation against the snapshot (the indices are the
// generation's). In compile-cache mode every generation shares one image, so
// it guards against taking the static results and the payloads from
// different snapshots.
func TestEvaluateAllOneConfiguration(t *testing.T) {
	config := func(version int) string {
		var b strings.Builder
		b.WriteString(`{"flags": {`)
		for i := range 20 {
			if i > 0 {
				b.WriteString(",")
			}
			if i%2 == 1 { // static: answered on the host
				fmt.Fprintf(&b, `"f%d": {"state": "ENABLED", "defaultVariant": "w", "variants": {"w": %d}}`, i, version)
				continue
			}
			fmt.Fprintf(&b, `"f%d": {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": %d, "w": %d},
			  "targeting": {"if": [{"var": "x"}, "w", null]}}`, i, version, version)
		}
		b.WriteString(`}}`)
		return b.String()
	}
	for _, compileCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", compileCache), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithPoolMax(4), WithCompileCache(compileCache))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			e.UpdateState(config(0))
			var stop atomic.Bool
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for !stop.Load() {
						all := e.EvaluateAll(map[string]interface{}{"x": true})
						first := all["f0"].Value
						for k, r := range all {
							if r.Value != first || r.Variant != "w" {
								t.Errorf("%s: %+v, f0 = %v", k, r, first)
								return
							}
						}
					}
				}()
			}
			for v := 1; v <= 30; v++ {
				if r := e.UpdateState(config(v)); !r.Success {
					t.Fatal(r.Error)
				}
			}
			stop.Store(true)
			wg.Wait()
		})
	}
}

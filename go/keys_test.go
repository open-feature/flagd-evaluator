package evaluator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// Context keys, flag keys and unknown flag keys at the host<->WASM boundary
// (found during #142/#144): keys that need JSON escaping, unknown keys
// answered on the host in both modes, and keys longer than 256 bytes.

// keyModes: both wrapper modes.
var keyModes = []struct {
	name string
	opts []Option
}{
	{"stateful", []Option{WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache(false)}},
	{"compile-cache", []Option{WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache(true)}},
}

func newKeyEvaluator(t testing.TB, opts []Option, config string) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	if err := e.SetFlags(config); err != nil {
		t.Fatal(err)
	}
	return e
}

// weirdKeys need JSON escaping (or are multi-byte UTF-8).
var weirdKeys = []string{`we"ird`, `back\slash`, "new\nline", "tab\tctl\x01\x1f", "ünï €🚀", `"`, `\`}

// weirdFlagKey needs escaping in the variant table and in $flagd.flagKey (written by the module).
const weirdFlagKey = "fl\"ag\\ \n ü"

// weirdKeyConfig has one flag per weird context key ("k0", "k1", ...): "on"
// when the key's value is "yes", else "off"; and weirdFlagKey, "on" when
// $flagd.flagKey is its own key.
func weirdKeyConfig(t testing.TB) string {
	t.Helper()
	flags := map[string]any{}
	rule := func(lhs any, want string) map[string]any {
		return map[string]any{
			"state": "ENABLED", "defaultVariant": "off",
			"variants":  map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{lhs, want}}, "on", "off"}},
		}
	}
	for i, k := range weirdKeys {
		flags["k"+string(rune('0'+i))] = rule(map[string]any{"var": k}, "yes")
	}
	flags[weirdFlagKey] = rule(map[string]any{"var": "$flagd.flagKey"}, weirdFlagKey)
	b, err := json.Marshal(map[string]any{"metadata": map[string]any{"flagSetId": "set"}, "flags": flags})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestContextKeyEscaping(t *testing.T) {
	cfg := weirdKeyConfig(t)
	for _, m := range keyModes {
		t.Run(m.name, func(t *testing.T) {
			e := newKeyEvaluator(t, m.opts, cfg)
			snap := e.cache.Load()
			for i := range weirdKeys {
				if _, ok := snap.requiredCtxKey["k"+string(rune('0'+i))]; !ok {
					t.Fatalf("flag k%d: context not filtered; the test needs the filtered writer", i)
				}
			}
			for _, val := range []string{"yes", "no"} {
				ctx := map[string]any{"targetingKey": "u", `un"used\` + "\n": "x", "ünused": 1.0}
				for _, k := range weirdKeys {
					ctx[k] = val
				}
				want := "off"
				if val == "yes" {
					want = "on"
				}
				for i, k := range weirdKeys {
					key := "k" + string(rune('0'+i))
					res := e.EvaluateFlag(key, ctx)
					if res.ErrorCode != "" || res.Value != want {
						t.Errorf("context key %q = %q: got %+v / %v, want %s", k, val, res, res.ErrorMessage, want)
					}
					v, _, reason, _, err := e.ResolveStringValue(context.Background(), key, ctx)
					if err != nil || v != want {
						t.Errorf("flagd-api, context key %q = %q: got %q/%q/%v, want %s", k, val, v, reason, err, want)
					}
				}
			}
			res := e.EvaluateFlag(weirdFlagKey, map[string]any{"targetingKey": "u", `we"ird`: 1.0})
			if res.ErrorCode != "" || res.Value != "on" {
				t.Errorf("flag key %q in $flagd.flagKey: got %+v / %v", weirdFlagKey, res, res.ErrorMessage)
			}
			v, _, _, _, err := e.ResolveStringValue(context.Background(), weirdFlagKey, map[string]any{"targetingKey": "u"})
			if err != nil || v != "on" {
				t.Errorf("flagd-api, flag key %q in $flagd.flagKey: got %q/%v", weirdFlagKey, v, err)
			}
		})
	}
}

const notFoundConfig = `{
  "metadata": {"flagSetId": "set", "version": "1"},
  "flags": {
    "t": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
          "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", null]}}
  }
}`

// coreResult is the core's result for a flag key the configuration doesn't
// have (see the FLAG_NOT_FOUND results in tests/fixtures/evaluation-golden.jsonl):
// the flag-set metadata without $ keys and the core's message.
func coreResult(t *testing.T, config, flagKey string) *EvaluationResult {
	t.Helper()
	return &EvaluationResult{Reason: ReasonError, ErrorCode: ErrorFlagNotFound,
		ErrorMessage: "Flag '" + flagKey + "' not found in configuration",
		FlagMetadata: map[string]interface{}{"flagSetId": "set", "version": "1"}}
}

// withoutPool runs f while every pool instance is checked out: f must not
// enter WASM (it would block on the pool).
func withoutPool(t *testing.T, e *FlagEvaluator, f func()) {
	t.Helper()
	// The pool is at its maximum (min = max): get cannot grow it.
	insts := make([]*wasmInstance, e.pool.len())
	for i := range insts {
		inst, err := e.pool.get()
		if err != nil {
			t.Fatal(err)
		}
		insts[i] = inst
	}
	defer func() {
		for _, inst := range insts {
			e.pool.put(inst)
		}
	}()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("blocked on the instance pool: the call entered WASM")
	}
}

func TestUnknownFlagKeyAnsweredOnHost(t *testing.T) {
	long := strings.Repeat("k", 300) // > 256 bytes
	for _, key := range []string{"missing", `mi"ss\ing`, long} {
		want := coreResult(t, notFoundConfig, key)
		if want.ErrorCode != ErrorFlagNotFound || want.Reason != ReasonError {
			t.Fatalf("core result for %q: %+v", key, want)
		}
		for _, m := range keyModes {
			t.Run(m.name, func(t *testing.T) {
				e := newKeyEvaluator(t, m.opts, notFoundConfig)
				var got *EvaluationResult
				var err error
				var apiErr error
				var reason string
				var md map[string]any
				withoutPool(t, e, func() {
					got = e.EvaluateFlag(key, map[string]any{"targetingKey": "u", "role": "admin"})
					_, _, reason, md, apiErr = e.ResolveBooleanValue(context.Background(), key, map[string]any{"role": "admin"})
				})
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("key %.20q: got %+v / %v, want the core's %+v", key, got, err, want)
				}
				var re *ResolutionError
				if !errors.As(apiErr, &re) || re.ErrorCode() != ErrorFlagNotFound || re.Message() != want.ErrorMessage || reason != ReasonError {
					t.Errorf("flagd-api, key %.20q: got %q / %v", key, reason, apiErr)
				}
				if !reflect.DeepEqual(md, map[string]any{"flagSetId": "set", "version": "1"}) {
					t.Errorf("flagd-api, key %.20q: metadata %v, want the flag-set metadata", key, md)
				}
				// The shared result is not changed by a caller.
				md["injected"] = true
				if again := e.EvaluateFlag(key, nil); again.FlagMetadata["injected"] != nil {
					t.Errorf("flagd-api metadata shared with later results")
				}
			})
		}
	}
}

// Before the first configuration every flag is the core's error for an
// evaluation without state, answered on the host.
func TestUnknownFlagKeyBeforeConfiguration(t *testing.T) {
	for _, m := range keyModes {
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			for _, key := range []string{"missing", strings.Repeat("k", 300)} {
				var res *EvaluationResult
				withoutPool(t, e, func() { res = e.EvaluateFlag(key, nil) })
				if res.ErrorCode != ErrorFlagNotFound || res.Reason != ReasonError ||
					res.ErrorMessage != "Flag state not initialized. Load a flag configuration first." {
					t.Errorf("key %.20q: got %+v, want an error result", key, res)
				}
			}
		})
	}
}

// Flag keys longer than 256 bytes: the core has no limit,
// so an existing flag evaluates in both modes, whatever path it takes.
func TestLongFlagKeyEvaluates(t *testing.T) {
	long := strings.Repeat("l", 300)
	flags := map[string]any{
		long + "-static": map[string]any{"state": "ENABLED", "defaultVariant": "on", "variants": map[string]any{"on": "on"}},
		// filtered context
		long + "-filtered": map[string]any{"state": "ENABLED", "defaultVariant": "off", "variants": map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": "role"}, "admin"}}, "on", "off"}}},
		// computed var path: no required keys, the whole context
		long + "-computed": map[string]any{"state": "ENABLED", "defaultVariant": "off", "variants": map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": map[string]any{"cat": []any{"ro", "le"}}}, "admin"}}, "on", "off"}}},
		// $flagd.flagKey written by the module
		long + "-flagkey": map[string]any{"state": "ENABLED", "defaultVariant": "off", "variants": map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": "$flagd.flagKey"}, long + "-flagkey"}}, "on", "off"}}},
	}
	b, err := json.Marshal(map[string]any{"flags": flags})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range keyModes {
		t.Run(m.name, func(t *testing.T) {
			e := newKeyEvaluator(t, m.opts, string(b))
			if _, filtered := e.cache.Load().requiredCtxKey[long+"-computed"]; filtered {
				t.Fatal("the computed flag's context is filtered; the test needs the unfiltered path")
			}
			for _, suffix := range []string{"-static", "-filtered", "-computed", "-flagkey"} {
				res := e.EvaluateFlag(long+suffix, map[string]any{"targetingKey": "u", "role": "admin"})
				if res.ErrorCode != "" || res.Value != "on" {
					t.Errorf("flag %q: got %+v / %v", suffix, res, res.ErrorMessage)
				}
				v, _, _, _, err := e.ResolveStringValue(context.Background(), long+suffix, map[string]any{"role": "admin"})
				if err != nil || v != "on" {
					t.Errorf("flagd-api, flag %q: got %q / %v", suffix, v, err)
				}
			}
		})
	}
}

// Both context writers reject a value JSON cannot represent instead of
// writing null.
func TestContextWritersRejectUnserializable(t *testing.T) {
	plan := newContextPlan([]string{"x"})
	for name, v := range map[string]interface{}{
		"NaN": math.NaN(), "-Inf": float32(math.Inf(-1)), "chan": make(chan int), "nested": []interface{}{math.Inf(1)},
	} {
		ctx := map[string]interface{}{"x": v}
		if _, err := appendFullContext(nil, ctx); err == nil {
			t.Errorf("%s: full context: no error", name)
		}
		if _, err := appendFilteredContext(nil, ctx, plan); err == nil {
			t.Errorf("%s: filtered context: no error", name)
		}
	}
	if b, err := appendFullContext(nil, map[string]interface{}{"x": 1.5}); err != nil || string(b) != `{"x":1.5}` {
		t.Errorf("valid context: %s %v", b, err)
	}
}

// The context walk (#343) writes the plan walk's bytes, first error
// included, for the same input; appendFilteredContext picks it only for a
// sorted plan of at least minWalkPlan keys and a context small enough
// (walkContext).
func TestFilteredContextWalksTheSmallerSide(t *testing.T) {
	keys := make([]string, 64)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%02d", i)
	}
	plan := newContextPlan(keys)
	if !plan.sorted {
		t.Fatal("a sorted 64-key plan cannot be searched")
	}
	if !plan.walkContext(9) || plan.walkContext(10) {
		t.Fatal("a 64-key plan walks contexts of up to 9 keys (9*7 <= 64)")
	}
	if newContextPlan(keys[:minWalkPlan-1]).sorted {
		t.Fatal("a plan under minWalkPlan is walked")
	}
	unsorted := slices.Clone(keys)
	slices.Reverse(unsorted)
	if newContextPlan(unsorted).sorted {
		t.Fatal("an unsorted plan is searched")
	}
	large := map[string]interface{}{}
	for i := 0; i < 100; i++ {
		large[fmt.Sprintf("k%02d", i)] = i
	}
	for name, ctx := range map[string]map[string]interface{}{
		"none":       {"other": 1, "$flagd": 2},
		"two":        {"k00": "v", "targetingKey": "u"},
		"order":      {"k01": 1, "k50": "x", "k07": true, "k63": nil, "z": []interface{}{1}},
		"many":       {"k03": 3, "k02": 2, "k01": 1, "k09": 9, "k30": 30, "k31": 31, "k40": 40, "k41": 41, "k42": 42, "k43": 43, "k44": 44, "k45": 45, "k46": 46, "k47": 47, "k48": 48, "k49": 49, "k50": 50, "k51": 51},
		"large":      large,
		"two-errors": {"k60": math.NaN(), "k05": math.Inf(1)},
	} {
		want, wantErr := appendPlanWalk(nil, ctx, plan)
		got, gotErr := appendContextWalk(nil, ctx, plan)
		if string(got) != string(want) || fmt.Sprint(gotErr) != fmt.Sprint(wantErr) {
			t.Errorf("%s: got %s %v, want %s %v", name, got, gotErr, want, wantErr)
		}
		if picked, _ := appendFilteredContext(nil, ctx, plan); string(picked) != string(want) {
			t.Errorf("%s: appendFilteredContext wrote %s, want %s", name, picked, want)
		}
	}
}

// The two walks over (plan keys, context keys) pairs around the gate: the
// numbers behind minWalkPlan and walkContext. Every context key is a plan
// key (the context walk's worst case).
func BenchmarkFilteredContextWalks(b *testing.B) {
	for _, c := range [][2]int{{9, 8}, {32, 2}, {32, 8}, {32, 16}, {64, 4}, {64, 8}, {64, 16}, {64, 40}, {256, 16}, {256, 32}, {256, 64}, {256, 128}, {1024, 64}, {1024, 100}, {1024, 128}, {4096, 2}, {4096, 128}, {4096, 256}, {4096, 315}, {4096, 512}, {4096, 1024}, {4096, 2048}} {
		keys := make([]string, c[0])
		for i := range keys {
			keys[i] = fmt.Sprintf("key%05d", i)
		}
		plan := newContextPlan(keys)
		plan.sorted = true // force the context walk for the measurement
		ctx := map[string]interface{}{}
		for i := 0; i < c[1]; i++ {
			ctx[keys[i*len(keys)/c[1]]] = "value"
		}
		buf := make([]byte, 0, 64<<10)
		for name, walk := range map[string]func([]byte, map[string]interface{}, *contextPlan) ([]byte, error){
			"plan": appendPlanWalk, "context": appendContextWalk,
		} {
			b.Run(fmt.Sprintf("plan=%d/ctx=%d/%s", c[0], c[1], name), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					_, _ = walk(buf[:0], ctx, plan)
				}
			})
		}
	}
}

// The memory the context plans of a 20,000-flag configuration take (#343):
// flags whose rules read 9 to 40 keys, and every 50th one 256 keys. B/op is
// what one configuration's plans allocate.
func BenchmarkContextPlans20kFlags(b *testing.B) {
	lists := make([][]string, 20000)
	for f := range lists {
		n := 9 + f%32
		if f%50 == 0 {
			n = 256
		}
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("attr%04d", i)
		}
		lists[f] = keys
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		plans := make([]*contextPlan, len(lists))
		for f, keys := range lists {
			plans[f] = contextPlanFor(keys)
		}
	}
}

// TestSharedKeyLists: the module writes each distinct key list once (#365);
// flags whose rules read the same keys share one context plan, after a
// whole load and after an incremental one.
func TestSharedKeyLists(t *testing.T) {
	rule := func(key, want string) map[string]any {
		return map[string]any{
			"state": "ENABLED", "defaultVariant": "off",
			"variants":  map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": key}, want}}, "on", "off"}},
		}
	}
	config := func(changed string) string {
		flags := map[string]any{"email": rule("email", "a@b.c")}
		for i := 0; i < 8; i++ {
			flags[fmt.Sprintf("f%d", i)] = rule("tier", "gold")
		}
		if changed != "" {
			flags["f0"] = rule("tier", changed)
			flags["f1"] = rule("tier", changed)
		}
		b, err := json.Marshal(map[string]any{"flags": flags})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// Flags of one response share a plan: f0's group, from first on.
	check := func(t *testing.T, e *FlagEvaluator, first int, tier string, want map[string]string) {
		t.Helper()
		snap := e.cache.Load()
		share := func(from, to int) {
			plan := snap.requiredCtxKey[fmt.Sprintf("f%d", from)]
			if plan == nil {
				t.Fatalf("f%d: no context plan", from)
			}
			for i := from + 1; i < to; i++ {
				if snap.requiredCtxKey[fmt.Sprintf("f%d", i)] != plan {
					t.Fatalf("f%d: a plan of its own, not f%d's", i, from)
				}
			}
			if snap.requiredCtxKey["email"] == plan {
				t.Fatal("email shares the tier plan")
			}
		}
		share(0, first)
		if first < 8 {
			share(first, 8)
		}
		for key, v := range want {
			res := e.EvaluateFlag(key, map[string]any{"targetingKey": "u", "tier": tier})
			if res.ErrorCode != "" || res.Value != v {
				t.Fatalf("%s: %+v, want %s", key, res, v)
			}
		}
	}
	e := newKeyEvaluator(t, keyModes[0].opts, config(""))
	check(t, e, 8, "gold", map[string]string{"f0": "on", "f7": "on"})
	// f0 and f1 change: the incremental response holds them only, the
	// second referring to the first's list; f2..f7 keep their shared plan.
	if err := e.SetFlags(config("silver")); err != nil {
		t.Fatal(err)
	}
	check(t, e, 2, "silver", map[string]string{"f0": "on", "f1": "on", "f7": "off"})
}

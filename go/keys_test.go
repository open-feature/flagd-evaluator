package evaluator

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Context keys, flag keys and unknown flag keys at the host<->WASM boundary
// (found during #142/#144): keys that need JSON escaping, unknown keys
// answered on the host in both modes, and keys longer than the 256-byte flag
// key buffer.

// keyModes: both wrapper modes, with binary and with JSON results.
var keyModes = []struct {
	name string
	opts []Option
}{
	{"stateful", []Option{WithPermissiveValidation(), WithPoolSize(2)}},
	{"stateful-json", []Option{WithPermissiveValidation(), WithPoolSize(2), withJSONResultsOnly()}},
	{"compile-cache", []Option{WithPermissiveValidation(), WithPoolSize(2), WithCompileCache()}},
	{"compile-cache-json", []Option{WithPermissiveValidation(), WithPoolSize(2), WithCompileCache(), withJSONResultsOnly()}},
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

// weirdFlagKey needs escaping where the host writes it into the context ($flagd.flagKey).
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
					res, err := e.EvaluateFlag(key, ctx)
					if err != nil || res.ErrorCode != "" || res.Value != want {
						t.Errorf("context key %q = %q: got %+v / %v, want %s", k, val, res, err, want)
					}
					v, _, reason, _, err := e.ResolveStringValue(context.Background(), key, ctx)
					if err != nil || v != want {
						t.Errorf("flagd-api, context key %q = %q: got %q/%q/%v, want %s", k, val, v, reason, err, want)
					}
				}
			}
			res, err := e.EvaluateFlag(weirdFlagKey, map[string]any{"targetingKey": "u", `we"ird`: 1.0})
			if err != nil || res.ErrorCode != "" || res.Value != "on" {
				t.Errorf("flag key %q in $flagd.flagKey: got %+v / %v", weirdFlagKey, res, err)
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

// coreResult evaluates flagKey in WASM (evaluate_reusable, the key-string
// path, no length limit) on a fresh stateful evaluator: the core's own answer.
func coreResult(t *testing.T, config, flagKey string) *EvaluationResult {
	t.Helper()
	e := newKeyEvaluator(t, []Option{WithPermissiveValidation(), WithPoolSize(1)}, config)
	inst := <-e.pool
	defer func() { e.pool <- inst }()
	var out EvaluationResult
	ptr, n, err := writeToWasm(e.ctx, inst.module, inst.allocFn, []byte(flagKey))
	if err != nil {
		t.Fatal(err)
	}
	defer inst.deallocFn.Call(e.ctx, uint64(ptr), uint64(n))
	packed, err := inst.call(e.ctx, inst.evalReusableFn, uint64(ptr), uint64(n), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := readEvalResult(e.ctx, inst, packed, &out); err != nil {
		t.Fatal(err)
	}
	// The JSON result parser keeps escapes (known quirk); the host answer
	// holds the decoded message, like the binary path and encoding/json.
	return unescapeJSONPath(t, &out)
}

// withoutPool runs f while every pool instance is checked out: f must not
// enter WASM (it would block on the pool).
func withoutPool(t *testing.T, e *FlagEvaluator, f func()) {
	t.Helper()
	insts := make([]*wasmInstance, e.poolSize)
	for i := range insts {
		insts[i] = <-e.pool
	}
	defer func() {
		for _, inst := range insts {
			e.pool <- inst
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
	long := strings.Repeat("k", 300) // > the 256-byte flag key buffer
	for _, key := range []string{"missing", `mi"ss\ing`, long} {
		want := coreResult(t, notFoundConfig, key)
		if want.ErrorCode != ErrorFlagNotFound || want.Reason != ReasonFlagNotFound {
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
					got, err = e.EvaluateFlag(key, map[string]any{"targetingKey": "u", "role": "admin"})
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
				if again, _ := e.EvaluateFlag(key, nil); again.FlagMetadata["injected"] != nil {
					t.Errorf("flagd-api metadata shared with later results")
				}
			})
		}
	}
}

// Before the first configuration the core answers (no host state yet).
func TestUnknownFlagKeyBeforeConfiguration(t *testing.T) {
	for _, m := range keyModes {
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			for _, key := range []string{"missing", strings.Repeat("k", 300)} {
				res, err := e.EvaluateFlag(key, nil)
				if err != nil || res.ErrorCode == "" {
					t.Errorf("key %.20q: got %+v / %v, want an error result", key, res, err)
				}
			}
		})
	}
}

// Flag keys longer than the 256-byte flag key buffer: the core has no limit,
// so an existing flag evaluates in both modes, whatever path it takes.
func TestLongFlagKeyEvaluates(t *testing.T) {
	long := strings.Repeat("l", 300)
	flags := map[string]any{
		long + "-static": map[string]any{"state": "ENABLED", "defaultVariant": "on", "variants": map[string]any{"on": "on"}},
		// filtered context: evaluate_by_index
		long + "-filtered": map[string]any{"state": "ENABLED", "defaultVariant": "off", "variants": map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": "role"}, "admin"}}, "on", "off"}}},
		// computed var path: no required keys, the whole context (evaluate_reusable)
		long + "-computed": map[string]any{"state": "ENABLED", "defaultVariant": "off", "variants": map[string]any{"on": "on", "off": "off"},
			"targeting": map[string]any{"if": []any{map[string]any{"==": []any{map[string]any{"var": map[string]any{"cat": []any{"ro", "le"}}}, "admin"}}, "on", "off"}}},
		// $flagd.flagKey written by the host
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
				res, err := e.EvaluateFlag(long+suffix, map[string]any{"targetingKey": "u", "role": "admin"})
				if err != nil || res.ErrorCode != "" || res.Value != "on" {
					t.Errorf("flag %q: got %+v / %v", suffix, res, err)
				}
				v, _, _, _, err := e.ResolveStringValue(context.Background(), long+suffix, map[string]any{"role": "admin"})
				if err != nil || v != "on" {
					t.Errorf("flagd-api, flag %q: got %q / %v", suffix, v, err)
				}
			}
		})
	}
}

package evaluator

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// Golden results (ARCHITECTURE.md, "Golden results, per wrapper"): every flag
// of every testbed flag file, the evaluator flag files and the shared
// edge-case flags, plus an unknown flag key, against no context and every
// context of the shared fixture, evaluated in both modes, must give the
// result the Rust core gives (tests/fixtures/evaluation-golden.jsonl, generated
// by tests/golden_results_tests.rs), field for field.

type goldenConfig struct {
	Path    string
	Results map[string][]*EvaluationResult // per flag, per context
}

type goldenFile struct {
	Contexts []map[string]interface{}
	Configs  []goldenConfig
}

// loadGolden reads the JSON Lines file: a header with the contexts, then one
// result per line, in configuration order, then by flag, then by context.
func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	f, err := os.Open("../tests/fixtures/evaluation-golden.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var g goldenFile
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for n := 0; scanner.Scan(); n++ {
		if n == 0 {
			var header struct {
				Contexts []map[string]interface{} `json:"contexts"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
				t.Fatal(err)
			}
			g.Contexts = header.Contexts
			continue
		}
		var line struct {
			Path   string            `json:"path"`
			Flag   string            `json:"flag"`
			Result *EvaluationResult `json:"result"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("line %d: %v", n+1, err)
		}
		if len(g.Configs) == 0 || g.Configs[len(g.Configs)-1].Path != line.Path {
			g.Configs = append(g.Configs, goldenConfig{line.Path, map[string][]*EvaluationResult{}})
		}
		results := g.Configs[len(g.Configs)-1].Results
		results[line.Flag] = append(results[line.Flag], line.Result)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestGoldenResults(t *testing.T) {
	golden := loadGolden(t)
	// The spawned modes retire every instance after each configuration, so
	// every evaluation runs on an instance spawned from the snapshot (a
	// copy of the loading instance's memory, or of the setup instance's).
	modes := []struct {
		name    string
		opts    []Option
		respawn bool
	}{
		{"stateful", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, false},
		{"compile-cache", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}, false},
		{"stateful-spawned", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, true},
		{"compile-cache-spawned", []Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}, true},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			compared, ruleReasons, ruleMetadataOnly := 0, 0, 0
			for _, cfg := range golden.Configs {
				b, err := os.ReadFile(filepath.Join("..", cfg.Path))
				if err != nil {
					t.Fatalf("%s: %v (testbed submodule missing? git submodule update --init testbed)", cfg.Path, err)
				}
				if r, err := e.UpdateState(string(b)); err != nil || !r.Success {
					t.Fatalf("%s: update failed: %+v %v", cfg.Path, r, err)
				}
				if m.respawn {
					retireAll(t, e)
				}
				keys := make([]string, 0, len(cfg.Results))
				for k := range cfg.Results {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, key := range keys {
					for i, ctx := range golden.Contexts {
						got, err := e.EvaluateFlag(key, ctx)
						if err != nil {
							t.Fatalf("%s/%s ctx %d: %v", cfg.Path, key, i, err)
						}
						// The golden file holds the core's reasons; the
						// evaluator reports the core's FALLBACK as DEFAULT.
						// The core's own FALLBACK never has a variant: a
						// FALLBACK with one is a resolve rule's reason,
						// passed through as is.
						want := normalized(cfg.Results[key][i])
						if want.Variant == "" {
							want.Reason = publicReason(want.Reason)
						}
						if !reflect.DeepEqual(normalized(got), want) {
							t.Errorf("%s/%s ctx %d:\n got  %+v\n want %+v", cfg.Path, key, i, got, want)
						}
						// Extras decoded on the binary path: a rule reason,
						// or rule metadata alone.
						if got.ruleReason {
							ruleReasons++
						} else if strings.HasPrefix(key, "resolve-") && got.FlagMetadata["details"] != nil {
							ruleMetadataOnly++
						}
						compared++
					}
				}
			}
			if compared < 1000 {
				t.Fatalf("only %d evaluations compared", compared)
			}
			if ruleReasons == 0 || ruleMetadataOnly == 0 {
				t.Fatalf("resolve extras not decoded: %d rule reasons, %d metadata-only", ruleReasons, ruleMetadataOnly)
			}
			t.Logf("%d evaluations compared", compared)
		})
	}
}

// normalized treats empty and absent metadata alike, and compares a rule
// reason as the string it is.
func normalized(r *EvaluationResult) EvaluationResult {
	c := *r
	c.ruleReason = false
	if len(c.FlagMetadata) == 0 {
		c.FlagMetadata = nil
	}
	return c
}

// Before the first configuration, every flag is an error, as in the module.
func TestEvaluateBeforeUpdate(t *testing.T) {
	for _, opts := range [][]Option{{WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		r, err := e.EvaluateFlag("any", map[string]interface{}{"targetingKey": "u"})
		if err != nil || r.Reason != ReasonError || r.ErrorCode != ErrorFlagNotFound ||
			r.ErrorMessage != "Flag state not initialized. Call update_state first." {
			t.Fatalf("got %+v, %v", r, err)
		}
	}
}

// A caller's $flagd is replaced and a missing targetingKey becomes "", for
// flags whose required context keys are unknown too (full context).
func TestFullContextEnrichment(t *testing.T) {
	const cfg = `{"flags": {"whole": {"state": "ENABLED", "defaultVariant": "no",
	  "variants": {"yes": true, "no": false},
	  "targeting": {"if": [{"and": [
	    {"==": [{"var": "$flagd.flagKey"}, "whole"]},
	    {"==": [{"var": "targetingKey"}, ""]},
	    {"==": [{"var": {"cat": ["x"]}}, "\"q\""]}]}, "yes", "no"]}}}}`
	for _, opts := range [][]Option{{WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		if r, err := e.UpdateState(cfg); err != nil || !r.Success {
			t.Fatal(r, err)
		}
		if _, filtered := e.cache.Load().requiredCtxKey["whole"]; filtered {
			t.Fatal("expected a flag with unknown required keys")
		}
		ctx := map[string]interface{}{"$flagd": map[string]interface{}{"flagKey": "spoofed"}, "x": "\"q\""}
		r, err := e.EvaluateFlag("whole", ctx)
		if err != nil || r.Variant != "yes" {
			t.Fatalf("got %+v, %v", r, err)
		}
	}
}

// The module enriches filtered contexts too: a caller's $flagd is replaced,
// $flagd.timestamp is set, an unset targetingKey becomes "", and keys that
// merely start with "$flagd" are user keys.
func TestFilteredContextEnrichment(t *testing.T) {
	const cfg = `{"flags": {"f": {"state": "ENABLED", "defaultVariant": "no",
	  "variants": {"yes": true, "no": false},
	  "targeting": {"if": [{"and": [
	    {"==": [{"var": "$flagd.flagKey"}, "f"]},
	    {">": [{"var": "$flagd.timestamp"}, 1700000000]},
	    {"==": [{"var": "targetingKey"}, ""]},
	    {"==": [{"var": "$flagdUser"}, "u"]}]}, "yes", "no"]}}}}`
	for _, opts := range [][]Option{{WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		if r, err := e.UpdateState(cfg); err != nil || !r.Success {
			t.Fatal(r, err)
		}
		if _, filtered := e.cache.Load().requiredCtxKey["f"]; !filtered {
			t.Fatal("expected a flag with known required keys")
		}
		ctx := map[string]interface{}{"$flagd": map[string]interface{}{"flagKey": "spoofed", "timestamp": 1}, "$flagdUser": "u"}
		if r, err := e.EvaluateFlag("f", ctx); err != nil || r.Variant != "yes" {
			t.Fatalf("got %+v, %v", r, err)
		}
		if r, err := e.EvaluateFlag("f", map[string]interface{}{"$flagdUser": "v"}); err != nil || r.Variant != "no" {
			t.Fatalf("got %+v, %v", r, err)
		}
	}
}

// Results built from the shared table are caller-owned: mutating one does not
// change the next.
func TestBinaryResultCallerOwned(t *testing.T) {
	const cfg = `{"metadata": {"set": "s"}, "flags": {"o": {"state": "ENABLED", "defaultVariant": "a",
	  "variants": {"a": {"k": [1, {"x": "y"}]}, "b": {"k": []}}, "metadata": {"owner": "team"},
	  "targeting": {"if": [{"==": [{"var": "v"}, 1]}, "b", null]}}}}`
	for _, opts := range [][]Option{{WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		if r, err := e.UpdateState(cfg); err != nil || !r.Success {
			t.Fatal(r, err)
		}
		ctx := map[string]interface{}{"v": 0}
		r1, err := e.EvaluateFlag("o", ctx)
		if err != nil || r1.Variant != "a" {
			t.Fatalf("got %+v, %v", r1, err)
		}
		r1.Value.(map[string]interface{})["k"].([]interface{})[1].(map[string]interface{})["x"] = "mutated"
		r1.FlagMetadata["owner"] = "mutated"
		r2, _ := e.EvaluateFlag("o", ctx)
		if r2.Value.(map[string]interface{})["k"].([]interface{})[1].(map[string]interface{})["x"] != "y" || r2.FlagMetadata["owner"] != "team" {
			t.Fatalf("table shared with callers: %+v", r2)
		}
	}
}

// A result without an error that has bit M set carries resolve extras: the
// rule's reason replaces the reported one as is (no FALLBACK to DEFAULT),
// and the rule's metadata is merged over a copy of the table metadata.
func TestDecodeResolveExtras(t *testing.T) {
	f := newBinaryFlag([]string{"off", "on"}, []interface{}{"off", "on"},
		map[string]interface{}{"team": "a", "details": "flag"})
	const targetingMatch, fallback = 2 << binReasonShift, 5 << binReasonShift

	var r EvaluationResult
	if !decodeCode(targetingMatch|1|binHasMessage, `{"reason":"FALLBACK","metadata":{"details":"rule","n":0.25}}`, f, &r) {
		t.Fatal("extras rejected")
	}
	want := EvaluationResult{Value: "on", Variant: "on", Reason: "FALLBACK",
		FlagMetadata: map[string]interface{}{"team": "a", "details": "rule", "n": 0.25}, ruleReason: true}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("got %+v, want %+v", r, want)
	}
	if f.metadata["details"] != "flag" {
		t.Fatal("the table metadata changed")
	}

	// A null variant without a default variant, with a rule reason.
	if !decodeCode(fallback|binNoVariant|binHasMessage, `{"reason":"OFF_BY_POLICY"}`, f, &r) ||
		r.Reason != "OFF_BY_POLICY" || r.Variant != "" || r.Value != nil || !r.ruleReason || r.ErrorMessage != "" {
		t.Fatalf("got %+v", r)
	}

	// Metadata alone keeps the base reason; the core's FALLBACK is DEFAULT.
	if !decodeCode(fallback|binNoVariant|binHasMessage, `{"metadata":{"details":"x"}}`, f, &r) ||
		r.Reason != ReasonDefault || r.ruleReason || r.FlagMetadata["details"] != "x" {
		t.Fatalf("got %+v", r)
	}

	// Without table metadata, the rule's metadata is the result's.
	bare := newBinaryFlag([]string{"on"}, []interface{}{true}, nil)
	if !decodeCode(targetingMatch|binHasMessage, `{"metadata":{"details":"x"}}`, bare, &r) ||
		!reflect.DeepEqual(r.FlagMetadata, map[string]interface{}{"details": "x"}) {
		t.Fatalf("got %+v", r)
	}

	// With an error code, the message is the error message.
	const general = 4<<binReasonShift | 4<<binErrorShift
	if !decodeCode(general|binNoVariant|binHasMessage, `{"reason":"X"}`, f, &r) ||
		r.ErrorMessage != `{"reason":"X"}` || r.Reason != ReasonError || r.ruleReason {
		t.Fatalf("got %+v", r)
	}

	if decodeCode(targetingMatch|1|binHasMessage, "not json", f, &r) {
		t.Fatal("malformed extras accepted")
	}
}

// A disabled flag is answered on the host from the pre-evaluated cache,
// without WASM, in both modes; that answer must be the golden result
// (DISABLED, no error code, no variant, the flag's metadata), and the
// flagd-api methods return the caller's default with reason DISABLED.
func TestDisabledFlagAnsweredOnTheHostIsGolden(t *testing.T) {
	const path, key = "tests/fixtures/binary-result-edge-flags.json", "disabled"
	golden := loadGolden(t)
	var want []*EvaluationResult
	for _, cfg := range golden.Configs {
		if cfg.Path == path {
			want = cfg.Results[key]
		}
	}
	if len(want) != len(golden.Contexts) {
		t.Fatalf("%s %s: %d golden results", path, key, len(want))
	}
	b, err := os.ReadFile(filepath.Join("..", path))
	if err != nil {
		t.Fatal(err)
	}
	for _, cache := range []bool{false, true} {
		e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(cache))
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		if r, err := e.UpdateState(string(b)); err != nil || !r.Success {
			t.Fatalf("compileCache=%v: update failed: %+v %v", cache, r, err)
		}
		cached, ok := e.cache.Load().preEvaluated[key]
		if !ok {
			t.Fatalf("compileCache=%v: %s not in the host cache", cache, key)
		}
		if got := normalized(&cached.res); !reflect.DeepEqual(got, normalized(want[0])) {
			t.Errorf("compileCache=%v: cached\n got  %+v\n want %+v", cache, got, normalized(want[0]))
		}
		for i, ctx := range golden.Contexts {
			got, err := e.EvaluateFlag(key, ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got.Reason != ReasonDisabled || got.ErrorCode != "" || got.ErrorMessage != "" || got.Variant != "" ||
				!reflect.DeepEqual(normalized(got), normalized(want[i])) {
				t.Errorf("compileCache=%v ctx %d:\n got  %+v\n want %+v", cache, i, got, want[i])
			}
		}
		value, variant, reason, md, err := e.ResolveBooleanValue(context.Background(), key, nil)
		if err != nil || value || variant != "" || reason != ReasonDisabled || md["owner"] != "a" {
			t.Errorf("compileCache=%v: ResolveBooleanValue = %v %q %q %v %v", cache, value, variant, reason, md, err)
		}

		// Proof that the host answered: a sentinel planted in the host cache
		// comes back; WASM could not produce it.
		e.cache.Load().preEvaluated[key] = &sharedResult{res: EvaluationResult{Reason: "HOST_SENTINEL"}}
		if got, err := e.EvaluateFlag(key, golden.Contexts[1]); err != nil || got.Reason != "HOST_SENTINEL" {
			t.Errorf("compileCache=%v: not answered from the host cache: %+v %v", cache, got, err)
		}
	}
}

// The binary results the core now returns: a disabled flag evaluated in WASM
// (no variant, no error, no message, the table metadata) and INVALID_CONTEXT
// (error code 5, with its message, no metadata).
func TestDecodeDisabledAndInvalidContext(t *testing.T) {
	f := newBinaryFlag([]string{"off", "on"}, []interface{}{false, true}, map[string]interface{}{"team": "x"})
	var r EvaluationResult
	if !decodeCode(3<<binReasonShift|binNoVariant, "", f, &r) {
		t.Fatal("disabled rejected")
	}
	want := EvaluationResult{Reason: ReasonDisabled, FlagMetadata: map[string]interface{}{"team": "x"}}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("disabled: got %+v, want %+v", r, want)
	}
	r = EvaluationResult{}
	if !decodeCode(4<<binReasonShift|5<<binErrorShift|binNoVariant|binHasMessage, "too big", f, &r) {
		t.Fatal("INVALID_CONTEXT rejected")
	}
	want = EvaluationResult{Reason: ReasonError, ErrorCode: ErrorInvalidContext, ErrorMessage: "too big"}
	if !reflect.DeepEqual(r, want) {
		t.Fatalf("INVALID_CONTEXT: got %+v, want %+v", r, want)
	}
	if decodeCode(4<<binReasonShift|6<<binErrorShift|binNoVariant, "", f, &r) {
		t.Fatal("unassigned error code 6 accepted")
	}
}

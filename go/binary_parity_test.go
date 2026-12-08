package evaluator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// Binary result parity (ARCHITECTURE.md, "Parity test, per wrapper"): every
// flag of every testbed flag file, the evaluator testkit flags and the shared
// edge-case flags, against every context of the shared fixture, evaluated
// through the binary path and the JSON path, in both modes, must give the
// same result field for field (metadata compared as a map).

func parityConfigs(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("../testbed/flags/*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("testbed submodule missing (git submodule update --init testbed): %v", err)
	}
	paths = append(paths, "../testbed/evaluator/flags/testkit-flags.json")
	configs := map[string]string{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		configs[filepath.Base(p)] = string(b)
	}
	// Cases the testbed may not cover, shared with the other wrappers.
	b, err := os.ReadFile("../tests/fixtures/binary-result-edge-flags.json")
	if err != nil {
		t.Fatal(err)
	}
	configs["binary-result-edge-flags.json"] = string(b)
	return configs
}

func parityContexts(t *testing.T) []map[string]interface{} {
	t.Helper()
	b, err := os.ReadFile("../tests/fixtures/binary-result-contexts.json")
	if err != nil {
		t.Fatal(err)
	}
	var ctxs []map[string]interface{}
	if err := json.Unmarshal(b, &ctxs); err != nil {
		t.Fatal(err)
	}
	return append(ctxs, nil)
}

func flagKeys(t *testing.T, config string) []string {
	t.Helper()
	var c struct {
		Flags map[string]json.RawMessage `json:"flags"`
	}
	if err := json.Unmarshal([]byte(config), &c); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(c.Flags)+1)
	for k := range c.Flags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return append(keys, "no-such-flag")
}

func TestBinaryResultParity(t *testing.T) {
	configs := parityConfigs(t)
	ctxs := parityContexts(t)
	modes := []struct {
		name string
		opts []Option
	}{
		{"stateful", []Option{WithPermissiveValidation(), WithPoolSize(1)}},
		{"compile-cache", []Option{WithPermissiveValidation(), WithPoolSize(1), WithCompileCache()}},
	}
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			bin, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			defer bin.Close()
			js, err := NewFlagEvaluator(append(m.opts, withJSONResultsOnly())...)
			if err != nil {
				t.Fatal(err)
			}
			defer js.Close()

			names := make([]string, 0, len(configs))
			for n := range configs {
				names = append(names, n)
			}
			sort.Strings(names)
			compared, binaryFlags := 0, 0
			for _, name := range names {
				cfg := configs[name]
				rb, errB := bin.UpdateState(cfg)
				rj, errJ := js.UpdateState(cfg)
				if (errB == nil) != (errJ == nil) || (errB == nil && rb.Success != rj.Success) {
					t.Fatalf("%s: update differs: %v/%v", name, errB, errJ)
				}
				if errB != nil || !rb.Success {
					continue
				}
				snap := bin.cache.Load()
				if m.name == "stateful" && len(snap.flagIndex) > 0 && snap.binTable == nil {
					t.Fatalf("%s: no variant table: binary path not in use", name)
				}
				for k, entry := range snap.cacheFlags {
					if entry.bin == nil {
						t.Fatalf("%s: flag %s has no binary table entry", name, k)
					}
				}
				binaryFlags += len(snap.binTable) + len(snap.cacheFlags)
				for _, key := range flagKeys(t, cfg) {
					for i, ctx := range ctxs {
						want, errJ := js.EvaluateFlag(key, ctx)
						got, errB := bin.EvaluateFlag(key, ctx)
						if (errB == nil) != (errJ == nil) {
							t.Fatalf("%s/%s ctx %d: error differs: binary %v, JSON %v", name, key, i, errB, errJ)
						}
						if errB != nil {
							continue
						}
						want = unescapeJSONPath(t, want)
						if !reflect.DeepEqual(got, want) {
							t.Errorf("%s/%s ctx %d:\n binary %+v\n JSON   %+v", name, key, i, got, want)
						}
						compared++
					}
				}
			}
			t.Logf("%d evaluations compared, %d flags with a binary table entry", compared, binaryFlags)
		})
	}
}

// Results built from the shared table are caller-owned: mutating one does not
// change the next.
func TestBinaryResultCallerOwned(t *testing.T) {
	const cfg = `{"metadata": {"set": "s"}, "flags": {"o": {"state": "ENABLED", "defaultVariant": "a",
	  "variants": {"a": {"k": [1, {"x": "y"}]}, "b": {"k": []}}, "metadata": {"owner": "team"},
	  "targeting": {"if": [{"==": [{"var": "v"}, 1]}, "b", null]}}}}`
	for _, opts := range [][]Option{{WithPoolSize(1)}, {WithPoolSize(1), WithCompileCache()}} {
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

// unescapeJSONPath undoes a known JSON-path quirk: the hand-written result
// parser (parse.go) keeps JSON escapes in string fields, e.g. an error
// message quoting {\"type\":\"boom\"}. The binary path returns the decoded
// string, as encoding/json would.
func unescapeJSONPath(t *testing.T, r *EvaluationResult) *EvaluationResult {
	t.Helper()
	unescape := func(s string) string {
		var out string
		if err := json.Unmarshal([]byte(`"`+s+`"`), &out); err != nil {
			t.Fatalf("unescape %q: %v", s, err)
		}
		return out
	}
	c := *r
	c.Variant, c.Reason, c.ErrorCode, c.ErrorMessage = unescape(c.Variant), unescape(c.Reason), unescape(c.ErrorCode), unescape(c.ErrorMessage)
	if s, ok := c.Value.(string); ok {
		c.Value = unescape(s)
	}
	return &c
}

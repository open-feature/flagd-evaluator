package evaluator

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"testing"
)

// Results are the caller's: whatever a caller does to one, the next
// evaluation returns the configuration's result. The counterpart of
// js/tests/result-isolation.test.ts.

const isolationConfig = `{
  "metadata": {"flagSet": "set-a"},
  "flags": {
    "static": {"state": "ENABLED", "defaultVariant": "obj",
      "variants": {"obj": {"nested": {"a": 1}, "list": [1, 2]}, "other": {"nested": {"a": 2}}},
      "metadata": {"owner": "team-a", "version": 1}},
    "disabled": {"state": "DISABLED", "defaultVariant": "obj",
      "variants": {"obj": {"nested": {"a": 1}, "list": [1, 2]}, "other": {"nested": {"a": 2}}},
      "metadata": {"owner": "team-a", "version": 1}},
    "indexed": {"state": "ENABLED", "defaultVariant": "other",
      "variants": {"obj": {"nested": {"a": 1}, "list": [1, 2]}, "other": {"nested": {"a": 2}}},
      "metadata": {"owner": "team-a", "version": 1},
      "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "obj", "other"]}},
    "fullContext": {"state": "ENABLED", "defaultVariant": "other",
      "variants": {"obj": {"nested": {"a": 1}, "list": [1, 2]}, "other": {"nested": {"a": 2}}},
      "metadata": {"owner": "team-a", "version": 1},
      "targeting": {"if": [{"==": [{"var": {"cat": ["ti", "er"]}}, "gold"]}, "obj", "other"]}}
  }
}`

var isolationModes = []struct {
	name string
	opts []Option
}{
	{"stateful", []Option{WithCompileCache(false)}},
	{"compile-cache", []Option{WithCompileCache(true)}},
}

func newIsolationEvaluator(t *testing.T, config string, opts ...Option) (*FlagEvaluator, *UpdateStateResult) {
	t.Helper()
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	state, err := e.UpdateState(config)
	if err != nil || !state.Success {
		t.Fatalf("UpdateState: %+v, %v", state, err)
	}
	return e, state
}

// cloneResult is an independent copy of a result, by way of its JSON.
func cloneResult(t *testing.T, r *EvaluationResult) *EvaluationResult {
	t.Helper()
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	out := new(EvaluationResult)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatal(err)
	}
	return out
}

// scribble mutates everything a caller could reach in a result.
func scribble(r *EvaluationResult) {
	if value, ok := r.Value.(map[string]interface{}); ok {
		value["nested"].(map[string]interface{})["a"] = 99.0
		list := value["list"].([]interface{})
		list[0] = "scribbled"
		value["list"] = append(list, 3.0)
		value["added"] = true
	}
	r.Value = "scribbled"
	if r.FlagMetadata != nil {
		r.FlagMetadata["owner"] = "mallory"
		delete(r.FlagMetadata, "version")
	}
	r.FlagMetadata = nil
	r.Variant = "scribbled"
	r.Reason = "SCRIBBLED"
	r.ErrorCode = "SCRIBBLED"
	r.ErrorMessage = "scribbled"
}

func TestResultIsolation(t *testing.T) {
	ctx := map[string]interface{}{"tier": "gold"}
	object := map[string]interface{}{
		"nested": map[string]interface{}{"a": 1.0}, "list": []interface{}{1.0, 2.0}}
	// Flag metadata is merged over the flag-set metadata.
	metadata := map[string]interface{}{"flagSet": "set-a", "owner": "team-a", "version": 1.0}

	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			for _, flag := range []string{"static", "disabled", "indexed", "fullContext"} {
				t.Run(flag, func(t *testing.T) {
					e, _ := newIsolationEvaluator(t, isolationConfig, m.opts...)
					first, err := e.EvaluateFlag(flag, ctx)
					if err != nil {
						t.Fatal(err)
					}
					expected := cloneResult(t, first)
					// A disabled flag has no value, only metadata.
					var wantValue interface{} = object
					if flag == "disabled" {
						wantValue = nil
					}
					if !reflect.DeepEqual(first.Value, wantValue) || !reflect.DeepEqual(first.FlagMetadata, metadata) {
						t.Fatalf("first result: %+v", first)
					}

					scribble(first)

					second, err := e.EvaluateFlag(flag, ctx)
					if err != nil {
						t.Fatal(err)
					}
					if second == first {
						t.Fatal("the same result object twice")
					}
					if !reflect.DeepEqual(second, expected) {
						t.Fatalf("after a caller's changes: got %+v, want %+v", second, expected)
					}
					// The flagd-api reads the same cache, and its results are
					// the caller's too.
					scribble(second)
					for i := 0; i < 2; i++ {
						v, _, _, md, _ := e.ResolveObjectValue(context.Background(), flag, ctx)
						if !reflect.DeepEqual(md, metadata) || (flag != "disabled" && !reflect.DeepEqual(v, object)) {
							t.Fatalf("flagd-api after a caller's changes (%d): %v, %v", i, v, md)
						}
						if flag != "disabled" {
							scribble(&EvaluationResult{Value: v})
						}
						scribble(&EvaluationResult{FlagMetadata: md})
					}
					if third, _ := e.EvaluateFlag(flag, ctx); !reflect.DeepEqual(third, expected) {
						t.Fatalf("after changes to a flagd-api result: got %+v, want %+v", third, expected)
					}
				})
			}

			// A value that is an array at the top level, which only
			// permissive validation accepts.
			t.Run("static array value", func(t *testing.T) {
				const config = `{"flags": {"list": {"state": "ENABLED", "defaultVariant": "l",
				  "variants": {"l": [{"a": 1}, 2], "m": []}}}}`
				e, state := newIsolationEvaluator(t, config, append([]Option{WithPermissiveValidation()}, m.opts...)...)
				want := []interface{}{map[string]interface{}{"a": 1.0}, 2.0}
				scribbleList := func(v interface{}) {
					t.Helper()
					list, ok := v.([]interface{})
					if !ok || !reflect.DeepEqual(list, want) {
						t.Fatalf("got %v, want %v", v, want)
					}
					list[0].(map[string]interface{})["a"] = 99.0
					list[1] = "scribbled"
				}
				scribbleList(state.PreEvaluated["list"].Value)
				for i := 0; i < 3; i++ {
					r, err := e.EvaluateFlag("list", nil)
					if err != nil || r.Reason != ReasonStatic {
						t.Fatalf("got %+v, %v", r, err)
					}
					scribbleList(r.Value)
				}
			})

			t.Run("UpdateState result", func(t *testing.T) {
				e, state := newIsolationEvaluator(t, isolationConfig, m.opts...)
				first, err := e.EvaluateFlag("static", nil)
				if err != nil {
					t.Fatal(err)
				}
				expected := cloneResult(t, first)

				scribble(state.PreEvaluated["static"])
				scribble(state.PreEvaluated["disabled"])
				delete(state.PreEvaluated, "static")
				state.FlagSetMetadata["flagSet"] = "mallory"
				state.FlagSetMetadata["added"] = true
				clear(state.FlagIndices)
				clear(state.RequiredContextKeys)

				if got, _ := e.EvaluateFlag("static", nil); !reflect.DeepEqual(got, expected) {
					t.Fatalf("static: got %+v, want %+v", got, expected)
				}
				if got, _ := e.EvaluateFlag("disabled", nil); got.Reason != ReasonDisabled || !reflect.DeepEqual(got.FlagMetadata, metadata) {
					t.Fatalf("disabled: got %+v", got)
				}
				if got, err := e.EvaluateFlag("indexed", map[string]interface{}{"tier": "gold"}); err != nil || got.Variant != "obj" {
					t.Fatalf("indexed: got %+v, %v", got, err)
				}
				if got := e.GetFlagSetMetadata(); !reflect.DeepEqual(got, map[string]interface{}{"flagSet": "set-a"}) {
					t.Fatalf("flag-set metadata: %v", got)
				}
			})

			t.Run("GetFlagSetMetadata", func(t *testing.T) {
				e, _ := newIsolationEvaluator(t, isolationConfig, m.opts...)
				md := e.GetFlagSetMetadata()
				md["flagSet"] = "mallory"
				md["added"] = true
				if got := e.GetFlagSetMetadata(); !reflect.DeepEqual(got, map[string]interface{}{"flagSet": "set-a"}) {
					t.Fatalf("flag-set metadata: %v", got)
				}
			})

			t.Run("unknown flag", func(t *testing.T) {
				e, _ := newIsolationEvaluator(t, isolationConfig, m.opts...)
				first, err := e.EvaluateFlag("missing", nil)
				if err != nil || first.ErrorCode != ErrorFlagNotFound {
					t.Fatalf("got %+v, %v", first, err)
				}
				expected := cloneResult(t, first)
				scribble(first)
				if got, _ := e.EvaluateFlag("missing", nil); !reflect.DeepEqual(got, expected) {
					t.Fatalf("got %+v, want %+v", got, expected)
				}
				if got := e.GetFlagSetMetadata(); !reflect.DeepEqual(got, map[string]interface{}{"flagSet": "set-a"}) {
					t.Fatalf("flag-set metadata: %v", got)
				}
			})

			// Permissive validation lets nested metadata through.
			t.Run("nested metadata", func(t *testing.T) {
				const config = `{"metadata": {"set": {"a": 1}}, "flags": {
				  "static": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on",
				    "metadata": {"nested": {"a": 1}}},
				  "indexed": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
				    "metadata": {"nested": {"a": 1}},
				    "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}}}}`
				e, state := newIsolationEvaluator(t, config, append([]Option{WithPermissiveValidation()}, m.opts...)...)
				nested := map[string]interface{}{"nested": map[string]interface{}{"a": 1.0},
					"set": map[string]interface{}{"a": 1.0}}
				set := map[string]interface{}{"set": map[string]interface{}{"a": 1.0}}
				scribbleNested := func(md map[string]interface{}, key string) {
					t.Helper()
					inner, ok := md[key].(map[string]interface{})
					if !ok {
						t.Fatalf("no nested %q in %v", key, md)
					}
					inner["a"] = 99.0
				}

				scribbleNested(state.PreEvaluated["static"].FlagMetadata, "nested")
				scribbleNested(state.FlagSetMetadata, "set")
				first, _ := e.EvaluateFlag("static", nil)
				if !reflect.DeepEqual(first.FlagMetadata, nested) {
					t.Fatalf("after UpdateState result changes: %v", first.FlagMetadata)
				}
				scribbleNested(first.FlagMetadata, "nested")
				if got, _ := e.EvaluateFlag("static", nil); !reflect.DeepEqual(got.FlagMetadata, nested) {
					t.Fatalf("after result changes: %v", got.FlagMetadata)
				}
				_, _, _, md, _ := e.ResolveBooleanValue(context.Background(), "static", nil)
				scribbleNested(md, "nested")
				if got, _ := e.EvaluateFlag("static", nil); !reflect.DeepEqual(got.FlagMetadata, nested) {
					t.Fatalf("after flagd-api metadata changes: %v", got.FlagMetadata)
				}

				// A targeting flag's metadata comes from the variant table.
				gold := map[string]interface{}{"tier": "gold"}
				for i := 0; i < 2; i++ {
					r, err := e.EvaluateFlag("indexed", gold)
					if err != nil || r.Variant != "on" || !reflect.DeepEqual(r.FlagMetadata, nested) {
						t.Fatalf("indexed (%d): got %+v, %v", i, r, err)
					}
					scribbleNested(r.FlagMetadata, "nested")
					_, _, _, md, _ := e.ResolveBooleanValue(context.Background(), "indexed", gold)
					if !reflect.DeepEqual(md, nested) {
						t.Fatalf("indexed flagd-api (%d): %v", i, md)
					}
					scribbleNested(md, "nested")
				}

				scribbleNested(e.GetFlagSetMetadata(), "set")
				_, _, _, apiMD, _ := e.ResolveBooleanValue(context.Background(), "missing", nil)
				scribbleNested(apiMD, "set")
				missing, _ := e.EvaluateFlag("missing", nil)
				scribbleNested(missing.FlagMetadata, "set")
				if got := e.GetFlagSetMetadata(); !reflect.DeepEqual(got, set) {
					t.Fatalf("flag-set metadata: %v", got)
				}
				if got, _ := e.EvaluateFlag("missing", nil); !reflect.DeepEqual(got.FlagMetadata, set) {
					t.Fatalf("FLAG_NOT_FOUND metadata: %v", got.FlagMetadata)
				}
			})
		})
	}
}

// Flag-set metadata with nested values under $ keys only: a FLAG_NOT_FOUND
// result has no metadata (nil, not an empty map), and the flagd-api returns
// the flag-set metadata.
func TestResultIsolationNotFoundWithoutVisibleMetadata(t *testing.T) {
	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			e, _ := newIsolationEvaluator(t, `{"metadata": {"$x": {"a": 1}}, "flags": {}}`,
				append([]Option{WithPermissiveValidation()}, m.opts...)...)
			r, err := e.EvaluateFlag("missing", nil)
			if err != nil || r.ErrorCode != ErrorFlagNotFound || r.FlagMetadata != nil {
				t.Fatalf("got %+v, %v", r, err)
			}
			want := map[string]interface{}{"$x": map[string]interface{}{"a": 1.0}}
			for i := 0; i < 2; i++ {
				_, _, _, md, _ := e.ResolveBooleanValue(context.Background(), "missing", nil)
				if !reflect.DeepEqual(md, want) {
					t.Fatalf("flagd-api metadata (%d): %v", i, md)
				}
				md["$x"].(map[string]interface{})["a"] = 99.0
			}
		})
	}
}

// Callers changing their results while others evaluate: no data race (run
// with -race) and no changed result.
func TestResultIsolationConcurrent(t *testing.T) {
	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			e, _ := newIsolationEvaluator(t, isolationConfig, m.opts...)
			want := map[string]*EvaluationResult{}
			for _, flag := range []string{"static", "disabled", "missing"} {
				r, err := e.EvaluateFlag(flag, nil)
				if err != nil {
					t.Fatal(err)
				}
				want[flag] = cloneResult(t, r)
			}
			var wg sync.WaitGroup
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := 0; i < 200; i++ {
						for flag, expected := range want {
							r, err := e.EvaluateFlag(flag, nil)
							if err != nil || !reflect.DeepEqual(r, expected) {
								t.Errorf("%s: got %+v, %v", flag, r, err)
								return
							}
							scribble(r)
							e.GetFlagSetMetadata()["flagSet"] = "mallory"
							e.EvaluateBool(flag, nil, false)
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}

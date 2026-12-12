package evaluator_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// apiModes: the flagd-api methods in both wrapper modes, validating
// permissively like flagd/core and the in-process providers.
var apiModes = []struct {
	name string
	opts []evaluator.Option
}{
	{"compile-cache", []evaluator.Option{evaluator.WithPermissiveValidation(), evaluator.WithCompileCache(true)}},
	{"stateful", []evaluator.Option{evaluator.WithPermissiveValidation(), evaluator.WithCompileCache(false)}},
}

func newAPIEvaluator(t testing.TB, opts ...evaluator.Option) *evaluator.FlagEvaluator {
	t.Helper()
	e, err := evaluator.NewFlagEvaluator(append(opts, evaluator.WithPoolMin(4), evaluator.WithPoolMax(4))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

const configV1 = `{
  "metadata": {"flagSetId": "set", "version": "1"},
  "flags": {
    "bool":     {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}, "metadata": {"owner": "a"}},
    "str":      {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
                 "targeting": {"if": [{"==": [{"var": "email"}, "x@y.z"]}, "b", null]}},
    "int":      {"state": "ENABLED", "defaultVariant": "n", "variants": {"n": 42, "f": 1.5}, "targeting": {"if": [{"var": "frac"}, "f", null]}},
    "obj":      {"state": "ENABLED", "defaultVariant": "o", "variants": {"o": {"k": [1, {"x": "y"}]}, "arr": [1, 2]},
                 "targeting": {"if": [{"var": "arr"}, "arr", null]}},
    "disabled": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
    "nodef":    {"state": "ENABLED", "variants": {"on": true}},
    "badrule":  {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true}, "targeting": {"if": [true, "nope", "on"]}}
  }
}`

const configV2 = `{
  "metadata": {"flagSetId": "set", "version": "1"},
  "flags": {
    "bool":  {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false}, "metadata": {"owner": "a"}},
    "str":   {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
              "targeting": {"if": [{"==": [{"var": "email"}, "x@y.z"]}, "b", null]}},
    "added": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A"}}
  }
}`

type res struct {
	Value    any
	Variant  string
	Reason   string
	Metadata map[string]any
	Code     string
}

func code(err error) string {
	var re *evaluator.ResolutionError
	if errors.As(err, &re) {
		return re.ErrorCode()
	}
	if err != nil {
		return "untyped: " + err.Error()
	}
	return ""
}

func r[T any](v T, variant, reason string, md map[string]any, err error) res {
	return res{v, variant, reason, md, code(err)}
}

func TestFlagdAPIResolvers(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(configV1); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			set := map[string]any{"flagSetId": "set", "version": "1"}
			withOwner := map[string]any{"flagSetId": "set", "version": "1", "owner": "a"}
			cases := []struct {
				name string
				got  res
				want res
			}{
				{"bool static", r(e.ResolveBooleanValue(ctx, "bool", nil)), res{true, "on", "STATIC", withOwner, ""}},
				{"string default", r(e.ResolveStringValue(ctx, "str", nil)), res{"A", "a", "DEFAULT", set, ""}},
				{"string match", r(e.ResolveStringValue(ctx, "str", map[string]any{"email": "x@y.z"})), res{"B", "b", "TARGETING_MATCH", set, ""}},
				{"int from number", r(e.ResolveIntValue(ctx, "int", nil)), res{int64(42), "n", "DEFAULT", set, ""}},
				{"int from fraction", r(e.ResolveIntValue(ctx, "int", map[string]any{"frac": true})), res{int64(0), "f", "ERROR", set, "TYPE_MISMATCH"}},
				{"float from int", r(e.ResolveFloatValue(ctx, "int", nil)), res{42.0, "n", "DEFAULT", set, ""}},
				{"bool from string", r(e.ResolveBooleanValue(ctx, "str", nil)), res{false, "a", "ERROR", set, "TYPE_MISMATCH"}},
				{"object", r(e.ResolveObjectValue(ctx, "obj", nil)), res{map[string]any{"k": []any{1.0, map[string]any{"x": "y"}}}, "o", "DEFAULT", set, ""}},
				{"object from array", r(e.ResolveObjectValue(ctx, "obj", map[string]any{"arr": true})), res{map[string]any(nil), "arr", "ERROR", set, "TYPE_MISMATCH"}},
				{"disabled", r(e.ResolveBooleanValue(ctx, "disabled", nil)), res{false, "", "DISABLED", set, ""}},
				{"no default variant", r(e.ResolveBooleanValue(ctx, "nodef", nil)), res{false, "", "FALLBACK", set, ""}},
				{"not found", r(e.ResolveStringValue(ctx, "missing", nil)), res{"", "", "ERROR", set, "FLAG_NOT_FOUND"}},
				{"unknown variant", r(e.ResolveBooleanValue(ctx, "badrule", nil)), res{false, "", "ERROR", set, "GENERAL"}},
			}
			for _, c := range cases {
				if !reflect.DeepEqual(c.got, c.want) {
					t.Errorf("%s:\n got  %+v\n want %+v", c.name, c.got, c.want)
				}
			}
		})
	}
}

// Rule reasons (resolve) never decide the outcome: a rule reason spelled
// DISABLED, ERROR or FALLBACK serves the variant, and a null variant without
// a default variant keeps the rule's reason instead of FALLBACK.
func TestFlagdAPIResolveReasons(t *testing.T) {
	const cfg = `{
  "metadata": {"flagSetId": "set", "version": "1"},
  "flags": {
    "disabled-reason": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                        "targeting": {"resolve": ["on", "DISABLED", [["details", "rule"]]]}},
    "error-reason":    {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                        "targeting": {"resolve": ["on", "ERROR"]}},
    "fallback-reason": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                        "targeting": {"resolve": ["on", "FALLBACK"]}},
    "policy":          {"state": "ENABLED", "variants": {"on": true, "off": false},
                        "targeting": {"resolve": [null, "OFF_BY_POLICY", [["details", "policy"]]]}},
    "no-reason":       {"state": "ENABLED", "variants": {"on": true, "off": false},
                        "targeting": {"resolve": [null, null, [["details", "none"]]]}},
    "disabled":        {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}}
  }
}`
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(cfg); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			set := map[string]any{"flagSetId": "set", "version": "1"}
			with := func(details string) map[string]any {
				return map[string]any{"flagSetId": "set", "version": "1", "details": details}
			}
			cases := []struct {
				name string
				got  res
				want res
			}{
				{"rule reason DISABLED", r(e.ResolveBooleanValue(ctx, "disabled-reason", nil)), res{true, "on", "DISABLED", with("rule"), ""}},
				{"rule reason ERROR", r(e.ResolveBooleanValue(ctx, "error-reason", nil)), res{true, "on", "ERROR", set, ""}},
				{"rule reason FALLBACK", r(e.ResolveBooleanValue(ctx, "fallback-reason", nil)), res{true, "on", "FALLBACK", set, ""}},
				{"null variant, rule reason", r(e.ResolveBooleanValue(ctx, "policy", nil)), res{false, "", "OFF_BY_POLICY", with("policy"), ""}},
				{"null variant, no rule reason", r(e.ResolveBooleanValue(ctx, "no-reason", nil)), res{false, "", "FALLBACK", with("none"), ""}},
				{"disabled flag", r(e.ResolveBooleanValue(ctx, "disabled", nil)), res{false, "", "DISABLED", set, ""}},
				{"rule reason, type mismatch", r(e.ResolveStringValue(ctx, "disabled-reason", nil)), res{"", "on", "ERROR", with("rule"), "TYPE_MISMATCH"}},
			}
			for _, c := range cases {
				if !reflect.DeepEqual(c.got, c.want) {
					t.Errorf("%s:\n got  %+v\n want %+v", c.name, c.got, c.want)
				}
			}
		})
	}
}

func TestFlagdAPIResolutionError(t *testing.T) {
	e := newAPIEvaluator(t, apiModes[0].opts...)
	if err := e.SetFlags(configV1); err != nil {
		t.Fatal(err)
	}
	_, _, _, _, err := e.ResolveStringValue(context.Background(), "missing", nil)
	var re *evaluator.ResolutionError
	if !errors.As(err, &re) || re.ErrorCode() != evaluator.ErrorFlagNotFound || re.Message() == "" {
		t.Fatalf("got %#v", err)
	}
	if err.Error() != re.ErrorCode()+": "+re.Message() {
		t.Fatalf("Error() = %q", err.Error())
	}
}

// TestCallerOwnedResults: the in-process provider writes into the returned
// metadata map; object values may be modified by callers too. Neither may
// leak into later results (the wrapper caches results).
func TestFlagdAPICallerOwnedResults(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(configV1); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			for _, key := range []string{"bool", "disabled", "missing", "badrule"} {
				_, _, _, md, _ := e.ResolveBooleanValue(ctx, key, nil)
				if md == nil {
					t.Fatalf("%s: nil metadata", key)
				}
				md["injected"] = true
				if _, _, _, md2, _ := e.ResolveBooleanValue(ctx, key, nil); md2["injected"] != nil {
					t.Fatalf("%s: metadata shared between calls", key)
				}
			}
			v, _, _, _, _ := e.ResolveObjectValue(ctx, "obj", nil)
			v["k"].([]any)[1].(map[string]any)["x"] = "mutated"
			v["new"] = 1
			v2, _, _, _, _ := e.ResolveObjectValue(ctx, "obj", nil)
			if v2["new"] != nil || v2["k"].([]any)[1].(map[string]any)["x"] != "y" {
				t.Fatalf("object value shared between calls: %v", v2)
			}
			md := e.FlagSetMetadata()
			md["injected"] = true
			if e.FlagSetMetadata()["injected"] != nil {
				t.Fatal("FlagSetMetadata shared")
			}
		})
	}
}

func TestFlagdAPIChangedKeysAndFlagSetMetadata(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if md := e.FlagSetMetadata(); len(md) != 0 {
				t.Fatalf("initial flag-set metadata %v", md)
			}
			changed, err := e.SetFlagsAndGetChangedKeys(configV1)
			if err != nil {
				t.Fatal(err)
			}
			sort.Strings(changed)
			if want := []string{"badrule", "bool", "disabled", "int", "nodef", "obj", "str"}; !reflect.DeepEqual(changed, want) {
				t.Fatalf("first load: %v", changed)
			}
			changed, err = e.SetFlagsAndGetChangedKeys(configV2)
			if err != nil {
				t.Fatal(err)
			}
			sort.Strings(changed)
			// bool changed, str unchanged, added added, the rest removed.
			if want := []string{"added", "badrule", "bool", "disabled", "int", "nodef", "obj"}; !reflect.DeepEqual(changed, want) {
				t.Fatalf("second load: %v", changed)
			}
			changed, err = e.SetFlagsAndGetChangedKeys(configV2)
			if err != nil || len(changed) != 0 {
				t.Fatalf("same config: %v %v", changed, err)
			}
			if md := e.FlagSetMetadata(); !reflect.DeepEqual(md, map[string]any{"flagSetId": "set", "version": "1"}) {
				t.Fatalf("flag-set metadata %v", md)
			}
		})
	}
}

// snapshotOf resolves every flag of configV1 (plus a missing one) as any type.
func snapshotOf(e *evaluator.FlagEvaluator) []res {
	ctx := context.Background()
	var out []res
	for _, key := range []string{"bool", "str", "int", "obj", "disabled", "nodef", "badrule", "added", "missing"} {
		out = append(out, r(e.ResolveBooleanValue(ctx, key, nil)))
		out = append(out, r(e.ResolveStringValue(ctx, key, map[string]any{"email": "x@y.z"})))
		out = append(out, r(e.ResolveFloatValue(ctx, key, nil)))
		out = append(out, r(e.ResolveObjectValue(ctx, key, nil)))
	}
	return out
}

// TestBadConfigKeepsState: a rejected configuration leaves the previous
// flags, results and flag-set metadata in place.
func TestFlagdAPIBadConfigKeepsState(t *testing.T) {
	bad := map[string]string{
		"not json":         `{not json`,
		"flags not object": `{"flags": [1, 2]}`,
		"empty":            ``,
	}
	strictOnly := map[string]string{
		"schema violation": `{"flags": {"x": {"state": "SOMETIMES", "defaultVariant": "a", "variants": {"a": 1}}}}`,
	}
	for _, m := range apiModes {
		for _, strict := range []bool{false, true} {
			name := m.name
			opts := m.opts
			if strict {
				name += "-strict"
				opts = withoutPermissive(opts)
			}
			t.Run(name, func(t *testing.T) {
				e := newAPIEvaluator(t, opts...)
				base := configV1
				if strict {
					base = configV2 // configV1 has schema-invalid parts on purpose
				}
				if err := e.SetFlags(base); err != nil {
					t.Fatal(err)
				}
				before, beforeMD := snapshotOf(e), e.FlagSetMetadata()
				cases := maps2(bad)
				if strict {
					for k, v := range strictOnly {
						cases[k] = v
					}
				}
				for cn, cfg := range cases {
					if _, err := e.SetFlagsAndGetChangedKeys(cfg); err == nil {
						t.Fatalf("%s: accepted", cn)
					}
					if after := snapshotOf(e); !reflect.DeepEqual(before, after) {
						t.Fatalf("%s: results changed\n before %+v\n after  %+v", cn, before, after)
					}
					if md := e.FlagSetMetadata(); !reflect.DeepEqual(md, beforeMD) {
						t.Fatalf("%s: flag-set metadata changed: %v", cn, md)
					}
				}
				// A later valid update still reports changes against the kept state.
				changed, err := e.SetFlagsAndGetChangedKeys(base)
				if err != nil || len(changed) != 0 {
					t.Fatalf("re-applying the kept config: changed=%v err=%v", changed, err)
				}
			})
		}
	}
}

// withoutPermissive drops the leading WithPermissiveValidation of an apiModes entry.
func withoutPermissive(opts []evaluator.Option) []evaluator.Option {
	return append([]evaluator.Option{}, opts[1:]...)
}

func maps2(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TestConcurrentResolveDuringUpdates is meant for go test -race: resolvers
// run on many goroutines while the configuration flips between two versions.
func TestFlagdAPIConcurrentResolveDuringUpdates(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(configV1); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			stop := make(chan struct{})
			var wg sync.WaitGroup
			errs := make(chan error, 64)
			for g := 0; g < 8; g++ {
				wg.Add(1)
				go func(g int) {
					defer wg.Done()
					evalCtx := map[string]any{"email": "x@y.z", "targetingKey": fmt.Sprint(g)}
					for i := 0; ; i++ {
						select {
						case <-stop:
							return
						default:
						}
						v, _, reason, md, err := e.ResolveStringValue(ctx, "str", evalCtx)
						if err != nil || v != "B" || reason != "TARGETING_MATCH" {
							errs <- fmt.Errorf("str: %v %v %v", v, reason, err)
							return
						}
						md["provider"] = "writes here"
						b, _, _, _, err := e.ResolveBooleanValue(ctx, "bool", evalCtx)
						if err != nil {
							errs <- fmt.Errorf("bool: %v", err)
							return
						}
						_ = b
						_ = e.FlagSetMetadata()
						if o, _, _, _, err := e.ResolveObjectValue(ctx, "obj", nil); err == nil {
							o["mutated"] = i
						}
					}
				}(g)
			}
			for i := 0; i < 40; i++ {
				cfg := configV1
				if i%2 == 1 {
					cfg = configV2
				}
				if i%5 == 0 {
					_ = e.SetFlags(`{bad`)
				}
				if err := e.SetFlags(cfg); err != nil {
					t.Fatal(err)
				}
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

// TYPE_MISMATCH keeps the flag's metadata merged over the flag set's
// (wrapper API contract, Coercion rule): from a static flag answered on the
// host and from a targeting flag evaluated in WASM. Integers are converted
// losslessly or not at all.
func TestFlagdAPITypeMismatchKeepsMetadata(t *testing.T) {
	const cfg = `{
	  "metadata": {"flagSetId": "set", "team": "core"},
	  "flags": {
	    "half":   {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 1.5}, "metadata": {"team": "flag", "rank": 1}},
	    "two":    {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 2.0}, "metadata": {"rank": 2}},
	    "big":    {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 9223372036854775808}, "metadata": {"rank": 3}},
	    "yes":    {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": true}, "metadata": {"rank": 4}},
	    "list":   {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": [1, 2], "o": {"k": 1}}, "metadata": {"rank": 5},
	               "targeting": {"if": [{"var": "obj"}, "o", "v"]}},
	    "max":    {"state": "ENABLED", "defaultVariant": "v", "variants": {"v": 9223372036854775807, "m": -9223372036854775807}, "metadata": {"rank": 6},
	               "targeting": {"if": [{"var": "neg"}, "m", "v"]}}
	  }
	}`
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(cfg); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			md := func(rank float64, team string) map[string]any {
				return map[string]any{"flagSetId": "set", "team": team, "rank": rank}
			}
			cases := []struct {
				name string
				got  res
				want res
			}{
				{"1.5 as int", r(e.ResolveIntValue(ctx, "half", nil)), res{int64(0), "v", "ERROR", md(1, "flag"), "TYPE_MISMATCH"}},
				{"2.0 as int", r(e.ResolveIntValue(ctx, "two", nil)), res{int64(2), "v", "STATIC", md(2, "core"), ""}},
				{"2^63 as int", r(e.ResolveIntValue(ctx, "big", nil)), res{int64(0), "v", "ERROR", md(3, "core"), "TYPE_MISMATCH"}},
				{"bool as int", r(e.ResolveIntValue(ctx, "yes", nil)), res{int64(0), "v", "ERROR", md(4, "core"), "TYPE_MISMATCH"}},
				{"bool as float", r(e.ResolveFloatValue(ctx, "yes", nil)), res{0.0, "v", "ERROR", md(4, "core"), "TYPE_MISMATCH"}},
				{"number as string", r(e.ResolveStringValue(ctx, "two", nil)), res{"", "v", "ERROR", md(2, "core"), "TYPE_MISMATCH"}},
				{"array as object (targeting)", r(e.ResolveObjectValue(ctx, "list", nil)), res{map[string]any(nil), "v", "ERROR", md(5, "core"), "TYPE_MISMATCH"}},
				{"i64 max as int (targeting)", r(e.ResolveIntValue(ctx, "max", nil)), res{int64(9223372036854775807), "v", "TARGETING_MATCH", md(6, "core"), ""}},
				{"-(i64 max) as int (targeting)", r(e.ResolveIntValue(ctx, "max", map[string]any{"neg": true})), res{int64(-9223372036854775807), "m", "TARGETING_MATCH", md(6, "core"), ""}},
				{"i64 max as float (targeting)", r(e.ResolveFloatValue(ctx, "max", nil)), res{9223372036854775807.0, "v", "TARGETING_MATCH", md(6, "core"), ""}},
				{"i64 max as string (targeting)", r(e.ResolveStringValue(ctx, "max", nil)), res{"", "v", "ERROR", md(6, "core"), "TYPE_MISMATCH"}},
				{"object as bool (targeting)", r(e.ResolveBooleanValue(ctx, "list", map[string]any{"obj": true})), res{false, "o", "ERROR", md(5, "core"), "TYPE_MISMATCH"}},
			}
			for _, c := range cases {
				if !reflect.DeepEqual(c.got, c.want) {
					t.Errorf("%s:\n got  %+v\n want %+v", c.name, c.got, c.want)
				}
			}
		})
	}
}

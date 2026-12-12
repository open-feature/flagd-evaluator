package conformance

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
)

// differentialContexts covers every context key the testbed's targeting rules
// read (grep '"var"' testbed/flags/*.json) with values from the Gherkin
// scenarios, plus a few edge cases.
func differentialContexts() map[string]map[string]any {
	c := map[string]map[string]any{
		"nil":   nil,
		"empty": {},
	}
	for _, tk := range []string{"jon@company.com", "jane@company.com", "some-targeting-key", "any-user", "user-1", "user-2", "user-3", "", "a"} {
		c["tk="+tk] = map[string]any{"targetingKey": tk}
	}
	for _, email := range []string{"ballmer@macrosoft.com", "test@faas.com", "foo@bar.com", "admin@example.com"} {
		c["email="+email] = map[string]any{"email": email, "targetingKey": "user-1"}
	}
	for _, name := range []string{"jon", "jane", "bill", "ballmer", "nobody"} {
		c["user.name="+name] = map[string]any{"user": map[string]any{"name": name}}
	}
	for _, v := range []any{"1.0.0", "2.0.0", "1.5.6", "3.0.0", "1.0.0-beta", "v1.2.3", "2.0", "1", "not-a-version", 1, 2.5, int64(3), true} {
		c[fmt.Sprintf("version=%v(%T)", v, v)] = map[string]any{"version": v, "targetingKey": "user-1"}
	}
	for _, tier := range []string{"premium", "basic", "gold", ""} {
		for _, color := range []string{"red", "blue", "green", "yellow"} {
			c["tier="+tier+",color="+color] = map[string]any{"targetingKey": "user-2", "tier": tier, "color": color}
		}
	}
	for _, id := range []any{"1", "2", "abc", 1} {
		c[fmt.Sprintf("id=%v(%T)", id, id)] = map[string]any{"id": id}
	}
	for _, tm := range []any{int64(0), int64(1), int64(9999999999), 1.5} {
		c[fmt.Sprintf("time=%v(%T)", tm, tm)] = map[string]any{"time": tm}
	}
	c["num=123"] = map[string]any{"num": 123}
	c["num=123.0"] = map[string]any{"num": 123.0}
	for _, h := range []any{"abc", "user-1", 42, 42.5, true, map[string]any{"a": 1}, []any{1, "x"}, nil} {
		c[fmt.Sprintf("hashing_input=%v(%T)", h, h)] = map[string]any{"hashing_input": h, "targetingKey": "user-3"}
	}
	c["missing_key=x"] = map[string]any{"missing_key": "x"}
	c["$flagd override"] = map[string]any{"$flagd": map[string]any{"flagKey": "spoofed", "timestamp": 1}, "targetingKey": "user-1"}
	return c
}

// diffCase is one resolution on which evaluator.JSON and FlagEvaluator (flagd-api) differ.
type diffCase struct {
	file, key, kind, ctxName string
	evalCtx                  map[string]any
	json, ad                 outcome
	// rejson re-resolves the same flag with evaluator.JSON and another context.
	rejson func(evalCtx map[string]any) outcome
}

// knownDifference documents an intended or known difference between
// evaluator.JSON (flagd/core v0.19.3) and FlagEvaluator (flagd-api).
type knownDifference struct {
	// specBacked: the flagd spec or a testbed scenario shows FlagEvaluator's
	// result is the conformant one. Otherwise the difference is a known,
	// open question about the Rust core (reported, not fixed here).
	specBacked bool
	// decided: the issue that recorded a maintainer decision to keep the
	// core's behaviour although no spec text settles it.
	decided string
	why     string
	match   func(c diffCase) bool
}

func onlyMetadataDiffers(a, b outcome) bool {
	a.Metadata, b.Metadata = nil, nil
	return reflect.DeepEqual(a, b)
}

var knownDifferences = []knownDifference{
	{
		specBacked: true,
		why: "FLAG_NOT_FOUND carries the flag-set metadata. flagd providers spec, 'Flag Metadata': " +
			"'disabled, missing or erroneous flags return the metadata of the associated flag set whenever possible'. " +
			"evaluator.JSON returns only the (empty) selector metadata.",
		match: func(c diffCase) bool {
			return c.json.Code == "FLAG_NOT_FOUND" && len(c.json.Metadata) == 0 && onlyMetadataDiffers(c.json, c.ad)
		},
	},
	{
		specBacked: true,
		why: "Other errors (PARSE_ERROR, GENERAL, TYPE_MISMATCH from the core) carry the flag-set metadata only. " +
			"flagd providers spec, 'Flag Metadata': 'erroneous flags return the metadata of the associated flag set'. " +
			"evaluator.JSON returns the flag's merged metadata.",
		match: func(c diffCase) bool {
			return c.json.Code != "" && c.json.Code != "FLAG_NOT_FOUND" && onlyMetadataDiffers(c.json, c.ad) &&
				len(c.ad.Metadata) <= len(c.json.Metadata)
		},
	},
	{
		decided: "#280",
		why: "Arithmetic (+ - * / %) on a context value the context lacks: the core takes null as 0 (as the JS " +
			"flagd-core's json-logic-engine does); evaluator.JSON fails with PARSE_ERROR (jsonlogic's toNumber panics " +
			"on nil). Proven equal to evaluator.JSON with those values set to 0. The testbed scenarios always set them. " +
			"Only this direction is matched: the reverse (a non-numeric string operand, which evaluator.JSON takes as 0 " +
			"and the core fails with PARSE_ERROR, also decided in #280) never occurs in the testbed and would fail here.",
		match: func(c diffCase) bool {
			vars := arithmeticVars[c.key]
			if c.json.Code != "PARSE_ERROR" || len(vars) == 0 {
				return false
			}
			withZeros := map[string]any{}
			for k, v := range c.evalCtx {
				withZeros[k] = v
			}
			for _, v := range vars {
				if _, ok := c.evalCtx[v]; ok {
					return false
				}
				withZeros[v] = 0
			}
			return reflect.DeepEqual(c.rejson(withZeros), c.ad)
		},
	},
	{
		specBacked: true,
		why: "The resolve operator (flagd custom operations spec, 'resolve'; testbed @resolve scenarios) is not in " +
			"flagd/core v0.19.3, whose evaluator.JSON fails these flags with an error; the core resolves them.",
		match: func(c diffCase) bool {
			return strings.HasPrefix(c.key, "resolve-") && c.json.Code != "" && c.ad.Code != c.json.Code
		},
	},
}

// arithmeticVars: the context values the testbed's arithmetic rules compute
// with, per flag (evaluator/flags/jsonlogic-operators-flags.json and the
// computed-weight fractional flags of testkit-flags.json).
var arithmeticVars = map[string][]string{
	"add-flag":                          {"x"},
	"sub-flag":                          {"x"},
	"mul-flag":                          {"x"},
	"div-flag":                          {"x"},
	"mod-flag":                          {"x"},
	"coerce-plus-flag":                  {"x"},
	"fractional-arithmetic-weight-flag": {"now"},
	"fractional-float-weight-flag":      {"total"},
	"fractional-computed-negative-weight-flag":      {"a", "b"},
	"fractional-all-computed-negative-weights-flag": {"a", "b"},
}

var modes = []struct {
	name string
	opts []flagdevaluator.Option
}{
	{"compile-cache", []flagdevaluator.Option{flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(true)}},
	{"stateful", []flagdevaluator.Option{flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(false)}},
}

// TestDifferentialTestbed loads every testbed flag file into evaluator.NewJSON
// and the flagd-api methods of FlagEvaluator and resolves every flag (plus a missing one) as
// every type with every context. Results must be identical, apart from the
// differences in knownDifferences.
func TestDifferentialTestbed(t *testing.T) {
	contexts := differentialContexts()
	ctxNames := make([]string, 0, len(contexts))
	for n := range contexts {
		ctxNames = append(ctxNames, n)
	}
	sort.Strings(ctxNames)

	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			if testing.Short() && m.name != "compile-cache" {
				t.Skip("short mode: default mode only")
			}
			total, hits := 0, map[int]int{}
			for _, file := range testbedFiles(t) {
				name := filepath.Base(file)
				t.Run(name, func(t *testing.T) {
					p := newPair(t, m.opts...)
					jerr, aerr := p.load(readFile(t, file))
					if (jerr == nil) != (aerr == nil) {
						t.Fatalf("SetState/SetFlags disagree: json=%v evaluator=%v", jerr, aerr)
					}
					if jerr != nil {
						t.Logf("both rejected: %v / %v", jerr, aerr)
						return
					}
					for _, key := range p.keys(t) {
						for _, kind := range kinds {
							for _, cn := range ctxNames {
								j, a := resolveJSON(p, kind, key, contexts[cn]), resolveAdapter(p, kind, key, contexts[cn])
								total++
								if reflect.DeepEqual(j, a) {
									continue
								}
								c := diffCase{file: name, key: key, kind: kind, ctxName: cn, evalCtx: contexts[cn], json: j, ad: a,
									rejson: func(ec map[string]any) outcome { return resolveJSON(p, kind, key, ec) }}
								known := false
								for i, d := range knownDifferences {
									if d.match(c) {
										hits[i]++
										known = true
										break
									}
								}
								if !known {
									t.Errorf("%s %s[%s] ctx=%s\n  json:    %v\n  flagd-api: %v", name, key, kind, cn, j, a)
								}
							}
						}
					}
				})
			}
			t.Logf("compared %d resolutions", total)
			for i, d := range knownDifferences {
				label := "spec-backed deviation"
				if !d.specBacked && d.decided != "" {
					label = "decided difference (" + d.decided + ")"
				} else if !d.specBacked {
					label = "open difference (not spec-backed)"
				}
				t.Logf("%s, %d resolutions: %s", label, hits[i], d.why)
			}
		})
	}
}

// TestConfigAcceptance lists configurations that evaluator.NewJSON and the
// FlagEvaluator (flagd-api) accept or reject differently.
func TestConfigAcceptance(t *testing.T) {
	cases := []struct {
		name              string
		cfg               string
		jsonOK, adapterOK bool
	}{
		{"valid", `{"flags":{"a":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true}}}}`, true, true},
		{"invalid JSON", `{"flags":`, false, false},
		{"schema violation (state)", `{"flags":{"a":{"state":"SOMETIMES","defaultVariant":"on","variants":{"on":true}}}}`, true, true},
		// An empty default variant means "no default variant" in both.
		{"empty default variant", `{"flags":{"a":{"state":"ENABLED","defaultVariant":"","variants":{"on":true}}}}`, true, true},
		// Both reject the whole set (#278).
		{"default variant not in variants", `{"flags":{"a":{"state":"ENABLED","defaultVariant":"x","variants":{"on":true}}}}`, false, false},
		// Both accept flags as an array of {key, ...} (flagdConfig schema, #278).
		{"flags as array", `{"flags":[{"key":"a","state":"ENABLED","defaultVariant":"on","variants":{"on":true}}]}`, true, true},
		// flagd/core accepts it (without distinct flagSetIds the last flag
		// silently wins; with them its store keeps both); one FlagEvaluator
		// holds one flag per key, so the core rejects the set.
		{"flags array with a duplicate key", `{"flags":[{"key":"a","state":"ENABLED","defaultVariant":"on","variants":{"on":true}},{"key":"a","state":"DISABLED","defaultVariant":"on","variants":{"on":true}}]}`, true, false},
		{"$evaluators", `{"$evaluators":{"e":{"in":["a",{"var":"x"}]}},"flags":{"a":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"e"},"off",null]}}}}`, true, true},
	}
	p := newPair(t, modes[0].opts...)
	for _, c := range cases {
		jerr, aerr := p.load(c.cfg)
		if (jerr == nil) != c.jsonOK || (aerr == nil) != c.adapterOK {
			t.Errorf("%s: json err=%v (want ok=%v), evaluator err=%v (want ok=%v)", c.name, jerr, c.jsonOK, aerr, c.adapterOK)
		}
		if c.jsonOK != c.adapterOK {
			t.Logf("acceptance differs: %s (flagd/core ok=%v, evaluator ok=%v)", c.name, c.jsonOK, c.adapterOK)
		}
	}
}

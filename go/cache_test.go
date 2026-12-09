package evaluator

import (
	"reflect"
	"sort"
	"strings"
	"testing"
)

const cacheTestConfig = `{
  "$evaluators": {"isAdmin": {"==": [{"var": "role"}, "admin"]}},
  "metadata": {"flagSetId": "set-1"},
  "flags": {
    "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
    "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
    "const": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
      "targeting": {"if": [{"==": [1, 1]}, "b", "a"]}},
    "single-bucket": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "A", "b": "B"},
      "targeting": {"fractional": [["b", 100]]}},
    "targeted": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
      "targeting": {"if": [{"$ref": "isAdmin"}, "granted", null]}},
    "ab": {"state": "ENABLED", "defaultVariant": "control", "variants": {"control": "c", "treatment": "t"},
      "targeting": {"fractional": [{"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]}, ["control", 50], ["treatment", 50]]}}
  }
}`

func TestCompileCacheMatchesStateful(t *testing.T) {
	stateful, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()
	cached, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache())
	if err != nil {
		t.Fatal(err)
	}
	defer cached.Close()

	r1, err := stateful.UpdateState(cacheTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := cached.UpdateState(cacheTestConfig)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(r1.ChangedFlags)
	if !reflect.DeepEqual(r1.ChangedFlags, r2.ChangedFlags) {
		t.Errorf("changed flags: stateful %v, cache %v", r1.ChangedFlags, r2.ChangedFlags)
	}
	// Constant folding: "const" is pre-evaluated, "single-bucket" is not.
	if _, ok := r2.PreEvaluated["const"]; !ok {
		t.Errorf("const flag not pre-evaluated")
	}
	if _, ok := r2.PreEvaluated["single-bucket"]; ok {
		t.Errorf("single-bucket fractional must not be pre-evaluated")
	}

	ctxs := []map[string]interface{}{
		{"role": "admin", "targetingKey": "u1"},
		{"role": "user", "targetingKey": "u2"},
		{},
	}
	for _, key := range []string{"simple", "off", "const", "single-bucket", "targeted", "ab", "missing"} {
		for _, ctx := range ctxs {
			for i := 0; i < 3; i++ { // miss, then hits on either instance
				a, err := stateful.EvaluateFlag(key, ctx)
				if err != nil {
					t.Fatal(err)
				}
				b, err := cached.EvaluateFlag(key, ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(a, b) {
					t.Errorf("%s %v: stateful %+v, cache %+v", key, ctx, a, b)
				}
			}
		}
	}

	// Changed flags across updates.
	next := strings.Replace(cacheTestConfig, `"granted", null`, `"denied", "granted"`, 1)
	next = strings.Replace(next, `"off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},`, ``, 1)
	r1, _ = stateful.UpdateState(next)
	r2, _ = cached.UpdateState(next)
	sort.Strings(r1.ChangedFlags)
	if !reflect.DeepEqual(r1.ChangedFlags, r2.ChangedFlags) || len(r2.ChangedFlags) != 2 {
		t.Errorf("changed flags after update: stateful %v, cache %v", r1.ChangedFlags, r2.ChangedFlags)
	}
	a, _ := stateful.EvaluateFlag("targeted", ctxs[0])
	b, _ := cached.EvaluateFlag("targeted", ctxs[0])
	if !reflect.DeepEqual(a, b) || a.Variant != "denied" {
		t.Errorf("after update: stateful %+v, cache %+v", a, b)
	}
}

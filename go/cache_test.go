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
	stateful, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()
	cached, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache(true))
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
	snap := cached.cache.Load()
	if _, ok := snap.preEvaluated["const"]; !ok {
		t.Errorf("const flag not pre-evaluated")
	}
	if _, ok := snap.preEvaluated["single-bucket"]; ok {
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

// An evaluator built without options is in compile-cache mode: UpdateState
// parses once and the host keeps the flag payloads, and the instances carry
// the compile-cache exports. WithCompileCache(false) selects stateful mode.
func TestDefaultIsCompileCache(t *testing.T) {
	e, err := NewFlagEvaluator()
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if !e.compileCache {
		t.Fatal("default evaluator is not in compile-cache mode")
	}
	if _, err := e.UpdateState(flagConfig("A")); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.cache.Load().cacheFlags["f"]; !ok {
		t.Fatal("default evaluator keeps no compile-cache payload for a targeting flag")
	}
	for _, inst := range e.pool.instances() {
		if inst.prepareFn == nil || inst.evalCachedBinFn == nil {
			t.Fatal("a pooled instance lacks the compile-cache exports")
		}
	}
	if v := e.EvaluateString("f", map[string]interface{}{"tier": "premium"}, "default"); v != "A" {
		t.Fatalf("got %q, want A", v)
	}

	stateful, err := NewFlagEvaluator(WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()
	if stateful.compileCache {
		t.Fatal("WithCompileCache(false) is in compile-cache mode")
	}
}

// A payload that does not parse fails the update: the loader is retired and
// neither the live snapshot nor the generation counter changes.
func TestCommitPreparedBadPayload(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if res, err := e.UpdateState(cacheTestConfig); err != nil || !res.Success {
		t.Fatalf("UpdateState: %v %+v", err, res)
	}
	old := e.cache.Load()
	gen := e.generation.Load()
	retired := e.retired.Load()

	loader, err := e.spawnFrom(old.image)
	if err != nil {
		t.Fatal(err)
	}
	res := &prepareResult{
		CacheFlags: map[string]cacheFlag{"broken": {Hash: 1, Payload: `{"variants":`}},
		Hashes:     map[string]string{"broken": "1"},
	}
	res.Success = true
	if _, err := e.commitPrepared(old, loader, res); err == nil || !strings.Contains(err.Error(), `"broken"`) {
		t.Fatalf("want an error naming the flag, got %v", err)
	}
	if e.cache.Load() != old {
		t.Error("snapshot was replaced")
	}
	if got := e.generation.Load(); got != gen {
		t.Errorf("generation %d, want %d", got, gen)
	}
	if got := e.retired.Load(); got != retired+1 {
		t.Errorf("retired %d, want %d", got, retired+1)
	}
}

// TestCompileCacheLimitBoundsEachInstance: with a limit below the number of
// compiled flags an instance's cache never grows past the limit, and the
// results still equal stateful mode's.
func TestCompileCacheLimitBoundsEachInstance(t *testing.T) {
	const limit = 2
	keys := []string{"single-bucket", "targeted", "ab"}
	ctx := map[string]interface{}{"role": "admin", "targetingKey": "u1"}

	unbounded, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true))
	if err != nil {
		t.Fatal(err)
	}
	defer unbounded.Close()
	limited, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1),
		WithCompileCache(true), WithCompileCacheLimit(limit))
	if err != nil {
		t.Fatal(err)
	}
	defer limited.Close()
	stateful, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()
	for _, e := range []*FlagEvaluator{unbounded, limited, stateful} {
		if _, err := e.UpdateState(cacheTestConfig); err != nil {
			t.Fatal(err)
		}
	}

	if err := unbounded.EvaluateOnEveryInstance(keys, ctx); err != nil {
		t.Fatal(err)
	}
	if got := unbounded.CompileCacheLen(); got <= limit {
		t.Fatalf("unbounded cache holds %d flags, want more than %d (the limit test would prove nothing)", got, limit)
	}
	if err := limited.EvaluateOnEveryInstance(keys, ctx); err != nil {
		t.Fatal(err)
	}
	if got := limited.CompileCacheLen(); got > limit {
		t.Errorf("limited cache holds %d flags, want at most %d", got, limit)
	}

	for _, k := range keys {
		want, err := stateful.EvaluateFlag(k, ctx)
		if err != nil {
			t.Fatal(err)
		}
		got, err := limited.EvaluateFlag(k, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: limited %+v, stateful %+v", k, got, want)
		}
	}
}

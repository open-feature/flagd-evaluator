package evaluator

import (
	"bytes"
	"fmt"
	"reflect"
	"sort"
	"strconv"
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

	r1 := stateful.UpdateState(cacheTestConfig)
	if !r1.Success {
		t.Fatal(r1.Error)
	}
	r2 := cached.UpdateState(cacheTestConfig)
	if !r2.Success {
		t.Fatal(r2.Error)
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
				a := stateful.EvaluateFlag(key, ctx)
				b := cached.EvaluateFlag(key, ctx)
				if !reflect.DeepEqual(a, b) {
					t.Errorf("%s %v: stateful %+v, cache %+v", key, ctx, a, b)
				}
			}
		}
	}

	// Changed flags across updates.
	next := strings.Replace(cacheTestConfig, `"granted", null`, `"denied", "granted"`, 1)
	next = strings.Replace(next, `"off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},`, ``, 1)
	r1 = stateful.UpdateState(next)
	r2 = cached.UpdateState(next)
	sort.Strings(r1.ChangedFlags)
	if !reflect.DeepEqual(r1.ChangedFlags, r2.ChangedFlags) || len(r2.ChangedFlags) != 2 {
		t.Errorf("changed flags after update: stateful %v, cache %v", r1.ChangedFlags, r2.ChangedFlags)
	}
	a := stateful.EvaluateFlag("targeted", ctxs[0])
	b := cached.EvaluateFlag("targeted", ctxs[0])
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
	if upd := e.UpdateState(flagConfig("A")); !upd.Success {
		t.Fatal(upd.Error)
	}
	if _, ok := e.cache.Load().cacheFlags["f"]; !ok {
		t.Fatal("default evaluator keeps no compile-cache payload for a targeting flag")
	}
	for _, inst := range e.pool.instances() {
		if inst.prepareFn == nil || inst.evalCachedBinFn == nil {
			t.Fatal("a pooled instance lacks the compile-cache exports")
		}
	}
	if v := resolveString(e, "f", map[string]interface{}{"tier": "premium"}, "default"); v != "A" {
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
	if res := e.UpdateState(cacheTestConfig); !res.Success {
		t.Fatalf("UpdateState: %v %+v", res.Error, res)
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
	if _, err := e.commitPrepared(old, loader, res, nil, nil); err == nil || !strings.Contains(err.Error(), `"broken"`) {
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

// listRulesConfig is n flags whose rule is a 300-item list: one rule text
// for all of them, or a different one of the same length per flag.
func listRulesConfig(n int, distinct bool) string {
	flags := make([]string, n)
	for i := range flags {
		start := 10000
		if distinct {
			start += 1000 * i
		}
		items := make([]string, 300)
		for j := range items {
			items[j] = strconv.Itoa(start + j)
		}
		flags[i] = fmt.Sprintf(`"f%d": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
			"targeting": {"if": [{"in": [{"var": "n"}, [%s]]}, "on", "off"]}}`, i, strings.Join(items, ","))
	}
	return `{"flags": {` + strings.Join(flags, ",") + `}}`
}

// newListRules is a one-instance compile-cache evaluator loaded with cfg.
func newListRules(t *testing.T, cfg string, opts ...Option) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(append([]Option{WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	if upd := e.UpdateState(cfg); !upd.Success {
		t.Fatal(upd.Error)
	}
	return e
}

// TestFlagsWithTheSameRuleShareItsCompiledBytes: 20 flags with one rule
// cost well under two flags with a rule each (#344).
func TestFlagsWithTheSameRuleShareItsCompiledBytes(t *testing.T) {
	one := newListRules(t, listRulesConfig(1, false))
	one.EvaluateFlag("f0", nil)
	single := one.CompileCacheBytes()
	if single <= 0 {
		t.Fatalf("one flag: %d bytes", single)
	}
	shared := newListRules(t, listRulesConfig(20, false))
	for i := 0; i < 20; i++ {
		if r := shared.EvaluateFlag(fmt.Sprintf("f%d", i), map[string]interface{}{"n": 10005}); r.Variant != "on" {
			t.Fatalf("f%d: %+v", i, r)
		}
	}
	if got := shared.CompileCacheLen(); got != 20 {
		t.Fatalf("%d flags cached, want 20", got)
	}
	if got := shared.CompileCacheBytes(); got >= 2*single {
		t.Errorf("20 flags of one rule: %d bytes, want under %d", got, 2*single)
	}
}

// TestCompileCacheBytesBoundsEachInstance: with a budget of three flags'
// rules an instance's cache stays within the budget plus one flag, single
// and batch evaluations alike, and the results equal stateful mode's.
func TestCompileCacheBytesBoundsEachInstance(t *testing.T) {
	probe := newListRules(t, listRulesConfig(1, true))
	probe.EvaluateFlag("f0", nil)
	one := probe.CompileCacheBytes()

	cfg := listRulesConfig(10, true)
	limited := newListRules(t, cfg, WithCompileCacheBytes(3*one))
	stateful, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
	if err != nil {
		t.Fatal(err)
	}
	defer stateful.Close()
	if upd := stateful.UpdateState(cfg); !upd.Success {
		t.Fatal(upd.Error)
	}
	for round := 0; round < 2; round++ {
		for i := 0; i < 10; i++ {
			key := fmt.Sprintf("f%d", i)
			ctx := map[string]interface{}{"n": 10000 + 1000*i + round}
			if got, want := limited.EvaluateFlag(key, ctx), stateful.EvaluateFlag(key, ctx); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: limited %+v, stateful %+v", key, got, want)
			}
			if got := limited.CompileCacheBytes(); got > 4*one {
				t.Errorf("%s: %d bytes cached, want at most %d", key, got, 4*one)
			}
		}
		ctx := map[string]interface{}{"n": 13001}
		if got, want := limited.EvaluateAll(ctx), stateful.EvaluateAll(ctx); !reflect.DeepEqual(got, want) {
			t.Errorf("EvaluateAll: limited %+v, stateful %+v", got, want)
		}
		if got := limited.CompileCacheBytes(); got > 4*one {
			t.Errorf("after EvaluateAll: %d bytes cached, want at most %d", got, 4*one)
		}
	}
}

// TestModuleWithoutCacheBytes: a module built before #344 has no
// cache_bytes export. It works without a byte budget; with one,
// NewFlagEvaluator fails naming the export. Not parallel: it swaps the
// module bytes.
func TestModuleWithoutCacheBytes(t *testing.T) {
	old := wasmBytes
	defer func() { wasmBytes = old }()
	renamed := bytes.ReplaceAll(old, []byte("cache_bytes"), []byte("cache_bytez"))
	if bytes.Equal(renamed, old) {
		t.Fatal("the module has no cache_bytes to rename")
	}
	wasmBytes = renamed

	e, err := NewFlagEvaluator(WithoutCompilationCache(), WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatalf("without a budget: %v", err)
	}
	defer e.Close()
	if upd := e.UpdateState(cacheTestConfig); !upd.Success {
		t.Fatal(upd.Error)
	}
	if r := e.EvaluateFlag("targeted", map[string]interface{}{"role": "admin"}); r.ErrorCode != "" {
		t.Fatalf("targeted: %+v", r)
	}

	_, err = NewFlagEvaluator(WithoutCompilationCache(), WithPoolMin(1), WithPoolMax(1), WithCompileCacheBytes(1<<20))
	if err == nil || !strings.Contains(err.Error(), "cache_bytes") {
		t.Fatalf("with a budget: %v, want an error naming cache_bytes", err)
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
		if upd := e.UpdateState(cacheTestConfig); !upd.Success {
			t.Fatal(upd.Error)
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
		want := stateful.EvaluateFlag(k, ctx)
		got := limited.EvaluateFlag(k, ctx)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: limited %+v, stateful %+v", k, got, want)
		}
	}
}

// TestCompileCacheOversizedLoaderIsRetired: a prepare_flags loader leaves
// nothing in its memory that evaluating uses, so UpdateState retires it
// whatever its size: it is spawned from the validator image (the compiled
// schema) and pool instances spawn from the setup image (#309). A large
// PrepareFlags loader grown past a fresh instance's recycle limit is
// retired too (#277).
func TestCompileCacheOversizedLoaderIsRetired(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(4), WithCompileCache(true))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	setup := e.ImageFootprint().Pages
	limit := recycleFactor*setup + validationAllowance/wasmPageSize
	checkPool := func(step string) {
		t.Helper()
		for _, fp := range e.IdleFootprints() {
			if fp.Pages > limit {
				t.Errorf("%s: a pool instance has %d pages, above a fresh instance's limit of %d", step, fp.Pages, limit)
			}
		}
	}

	// Small: the loader is retired as well (with the instance that made the
	// validator image, on the first update), and the pool keeps its
	// instances of the setup image.
	retired := e.retired.Load()
	if r := e.UpdateState(footprintConfig(20)); !r.Success {
		t.Fatal(r.Error)
	}
	if got := e.retired.Load(); got != retired+2 {
		t.Errorf("small configuration: %d instances retired, want 2 (validator, loader)", got-retired)
	}
	for _, fp := range e.IdleFootprints() {
		if fp.Pages != setup {
			t.Errorf("small configuration: a pool instance has %d pages, want the setup image's %d", fp.Pages, setup)
		}
	}

	// A PrepareFlags over maxPooledPrepare runs on a loader of its own,
	// spawned from the validator image, which is retired even when it is
	// small enough to join the pool (#309).
	mid := footprintConfig(400)
	if len(mid) <= maxPooledPrepare {
		t.Fatalf("the PrepareFlags configuration has %d bytes, not over %d: the test proves nothing", len(mid), maxPooledPrepare)
	}
	retired = e.retired.Load()
	if _, err := e.PrepareFlags(mid); err != nil {
		t.Fatal(err)
	}
	if got := e.retired.Load(); got != retired+1 {
		t.Errorf("PrepareFlags: %d instances retired, want 1 (the loader)", got-retired)
	}
	for _, fp := range e.IdleFootprints() {
		if fp.Pages != setup {
			t.Errorf("PrepareFlags: a pool instance has %d pages, want the setup image's %d", fp.Pages, setup)
		}
	}

	// Large: the loader outgrows the limit and is retired.
	retired = e.retired.Load()
	if r := e.UpdateState(footprintConfig(3000)); !r.Success {
		t.Fatal(r.Error)
	}
	if ref := e.RecyclePages(); ref <= limit {
		t.Fatalf("the loader needed %d pages, not more than the limit of %d: the test proves nothing", ref, limit)
	}
	if got := e.retired.Load(); got != retired+1 {
		t.Errorf("UpdateState: %d instances retired, want 1 (the loader)", got-retired)
	}
	checkPool("UpdateState")

	// A large PrepareFlags runs on a loader of its own as well.
	retired = e.retired.Load()
	if _, err := e.PrepareFlags(footprintConfig(3000)); err != nil {
		t.Fatal(err)
	}
	if got := e.retired.Load(); got != retired+1 {
		t.Errorf("PrepareFlags: %d instances retired, want 1 (the loader)", got-retired)
	}
	checkPool("PrepareFlags")
}

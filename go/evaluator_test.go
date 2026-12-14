package evaluator

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestEvaluator(t *testing.T) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(WithPermissiveValidation())
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// resolveString is ResolveStringValue with the caller's default applied
// (errors, DISABLED, FALLBACK), as a provider does.
func resolveString(e *FlagEvaluator, key string, ctx map[string]interface{}, def string) string {
	v, variant, _, _, err := e.ResolveStringValue(context.Background(), key, ctx)
	if err != nil || variant == "" {
		return def
	}
	return v
}

func TestSimpleBooleanFlag(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"simple-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": {
					"on": true,
					"off": false
				}
			}
		}
	}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful: %s", result.Error)
	}
	assertContains(t, result.ChangedFlags, "simple-flag")

	evalResult := e.EvaluateFlag("simple-flag", map[string]interface{}{})
	assertEqual(t, true, evalResult.Value)
	assertEqual(t, "on", evalResult.Variant)
	assertEqual(t, "STATIC", evalResult.Reason)
	if evalResult.IsError() {
		t.Errorf("expected no error, got %s: %s", evalResult.ErrorCode, evalResult.ErrorMessage)
	}
}

func TestStringFlag(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"color-flag": {
				"state": "ENABLED",
				"defaultVariant": "red",
				"variants": {
					"red": "red",
					"blue": "blue",
					"green": "green"
				}
			}
		}
	}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful: %s", result.Error)
	}

	evalResult := e.EvaluateFlag("color-flag", map[string]interface{}{})
	assertEqual(t, "red", evalResult.Value)
	assertEqual(t, "red", evalResult.Variant)
}

func TestTargetingRule(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"user-flag": {
				"state": "ENABLED",
				"defaultVariant": "default",
				"variants": {
					"default": false,
					"premium": true
				},
				"targeting": {
					"if": [
						{
							"==": [
								{ "var": "email" },
								"premium@example.com"
							]
						},
						"premium",
						null
					]
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	// Matching context
	ctx := map[string]interface{}{"email": "premium@example.com"}
	result := e.EvaluateFlag("user-flag", ctx)
	assertEqual(t, true, result.Value)
	assertEqual(t, "premium", result.Variant)
	assertEqual(t, "TARGETING_MATCH", result.Reason)

	// Non-matching context
	ctx = map[string]interface{}{"email": "regular@example.com"}
	result = e.EvaluateFlag("user-flag", ctx)
	assertEqual(t, false, result.Value)
	assertEqual(t, "default", result.Variant)
}

func TestFlagNotFound(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{"flags": {}}`
	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	result := e.EvaluateFlag("nonexistent-flag", map[string]interface{}{})
	assertEqual(t, "ERROR", result.Reason)
}

// A flag without a variant reports DEFAULT, no value and no variant: in the
// evaluation result and in the UpdateStateResult's pre-evaluated results, in
// both modes. The flagd-api methods report it as FALLBACK.
func TestNoVariantReportsDefault(t *testing.T) {
	config := `{"flags": {
		"static-nodef": {"state": "ENABLED", "variants": {"on": true, "off": false}},
		"targeted-nodef": {"state": "ENABLED", "variants": {"on": true, "off": false},
			"targeting": {"if": [{"==": [{"var": "x"}, 1]}, "on", null]}}
	}}`
	for _, opts := range [][]Option{{WithPoolMin(1), WithPoolMax(1), WithCompileCache(false)}, {WithPoolMin(1), WithPoolMax(1), WithCompileCache(true)}} {
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		r := e.UpdateState(config)
		if !r.Success {
			t.Fatalf("UpdateState: %+v %v", r, r.Error)
		}
		assertEqual(t, ReasonDefault, e.cache.Load().preEvaluated["static-nodef"].res.Reason)
		for key, ctx := range map[string]map[string]interface{}{"static-nodef": {}, "targeted-nodef": {"x": 2.0}} {
			res := e.EvaluateFlag(key, ctx)
			if res.Reason != ReasonDefault || res.Value != nil || res.Variant != "" || res.ErrorCode != "" {
				t.Errorf("%s: %+v", key, res)
			}
			_, _, reason, _, ok, apiErr := e.resolveAPI(key, ctx)
			if reason != ReasonFallback || ok || apiErr != nil {
				t.Errorf("%s: flagd-api reason %q ok %v err %v", key, reason, ok, apiErr)
			}
		}
		e.Close()
	}
}

func TestDisabledFlag(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"disabled-flag": {
				"state": "DISABLED",
				"defaultVariant": "off",
				"variants": {
					"on": true,
					"off": false
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	result := e.EvaluateFlag("disabled-flag", map[string]interface{}{})
	if result.Value != nil {
		t.Errorf("expected nil value for disabled flag, got %v", result.Value)
	}
	assertEqual(t, "DISABLED", result.Reason)
}

func TestNumericFlag(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"number-flag": {
				"state": "ENABLED",
				"defaultVariant": "default",
				"variants": {
					"default": 42,
					"large": 1000
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	result := e.EvaluateFlag("number-flag", map[string]interface{}{})
	// JSON numbers unmarshal as float64
	assertEqual(t, float64(42), result.Value)
}

func TestContextEnrichment(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"targeting-key-flag": {
				"state": "ENABLED",
				"defaultVariant": "default",
				"variants": {
					"default": "unknown",
					"known": "known-user"
				},
				"targeting": {
					"if": [
						{
							"!=": [
								{ "var": "targetingKey" },
								""
							]
						},
						"known",
						null
					]
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	ctx := map[string]interface{}{"targetingKey": "user-123"}
	result := e.EvaluateFlag("targeting-key-flag", ctx)
	assertEqual(t, "known-user", result.Value)
	assertEqual(t, "TARGETING_MATCH", result.Reason)
}

// TestUpdateStateChangedFlagsExact pins the changed flags exactly, in both
// modes: every flag on the first load; then added, removed and modified flags
// only (unchanged ones absent), compared with the configuration that was
// serving, so a rejected update in between changes nothing (#309).
func TestUpdateStateChangedFlagsExact(t *testing.T) {
	flag := func(state, variant string) string {
		return fmt.Sprintf(`{"state":%q,"defaultVariant":%q,"variants":{"on":true,"off":false}}`, state, variant)
	}
	targeted := func(email string) string {
		return fmt.Sprintf(`{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},`+
			`"targeting":{"if":[{"==":[{"var":"email"},%q]},"on","off"]}}`, email)
	}
	// Keys include U+FFFD and U+1F600: UTF-16 order (Java, .NET, JS defaults)
	// differs from the code point (UTF-8 byte) order every wrapper uses.
	configA := fmt.Sprintf(`{"flags":{"keep":%s,"change":%s,"gone":%s,"rule":%s,"same-rule":%s,"\uFFFD":%s,"\uD83D\uDE00":%s}}`,
		flag("ENABLED", "on"), flag("ENABLED", "on"), flag("ENABLED", "off"), targeted("a@x"), targeted("s@x"), flag("ENABLED", "on"), flag("ENABLED", "on"))
	configB := fmt.Sprintf(`{"flags":{"keep":%s,"change":%s,"new":%s,"rule":%s,"same-rule":%s,"\uFFFD":%s,"\uD83D\uDE00":%s}}`,
		flag("ENABLED", "on"), flag("DISABLED", "on"), flag("ENABLED", "on"), targeted("b@x"), targeted("s@x"), flag("ENABLED", "on"), flag("ENABLED", "on"))

	for _, cc := range []bool{false, true} {
		t.Run(fmt.Sprintf("compileCache=%v", cc), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithCompileCache(cc))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			steps := []struct {
				name, config string
				success      bool
				changed      []string
			}{
				{"first load", configA, true, []string{"change", "gone", "keep", "rule", "same-rule", "\uFFFD", "\U0001F600"}},
				{"rejected", `{"flags":{"keep":`, false, []string{}},
				{"reload", configB, true, []string{"change", "gone", "new", "rule"}},
				{"same again", configB, true, []string{}},
			}
			for _, step := range steps {
				r := e.UpdateState(step.config)
				if r.Success != step.success {
					t.Fatalf("%s: success %v, want %v (%s)", step.name, r.Success, step.success, r.Error)
				}
				if r.ChangedFlags == nil || !slices.Equal(r.ChangedFlags, step.changed) {
					t.Errorf("%s: changed flags %#v, want %#v", step.name, r.ChangedFlags, step.changed)
				}
			}
		})
	}
}

func TestUpdateStateChangedFlags(t *testing.T) {
	e := newTestEvaluator(t)

	// Initial config
	config1 := `{
		"flags": {
			"flag-a": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true }
			}
		}
	}`
	result1 := e.UpdateState(config1)
	if !result1.Success {
		t.Fatalf("UpdateState failed: %v", result1.Error)
	}
	if !result1.Success {
		t.Fatalf("UpdateState not successful")
	}
	assertContains(t, result1.ChangedFlags, "flag-a")

	// Update with changed + new flags
	config2 := `{
		"flags": {
			"flag-a": {
				"state": "DISABLED",
				"defaultVariant": "off",
				"variants": { "off": false }
			},
			"flag-b": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true }
			}
		}
	}`
	result2 := e.UpdateState(config2)
	if !result2.Success {
		t.Fatalf("UpdateState failed: %v", result2.Error)
	}
	if !result2.Success {
		t.Fatalf("UpdateState not successful")
	}
	assertContains(t, result2.ChangedFlags, "flag-a")
	assertContains(t, result2.ChangedFlags, "flag-b")
}

func TestRequiredContextKeys(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"targeted-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "==": [{ "var": "email" }, "admin@example.com"] },
						"on", "off"
					]
				}
			},
			"static-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true }
			}
		}
	}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful")
	}

	// The targeted flag has a context plan built from its required keys
	plans := e.cache.Load().requiredCtxKey
	plan, ok := plans["targeted-flag"]
	if !ok {
		t.Fatal("targeted-flag has no context plan")
	}
	assertContains(t, plan.keys, "email")
	assertContains(t, plan.keys, "targetingKey")

	// Static flags have no context plan
	if _, ok := plans["static-flag"]; ok {
		t.Error("static-flag should not have required context keys")
	}
}

// Flag indices are a stateful-mode result: compile-cache mode keys flags by
// content hash instead.
func TestFlagIndices(t *testing.T) {
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithCompileCache(false))
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}
	t.Cleanup(func() { e.Close() })

	config := `{
		"flags": {
			"flagB": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true }
			},
			"flagA": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "off": false }
			}
		}
	}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful")
	}

	indices := e.cache.Load().flagIndex
	if _, ok := indices["flagA"]; !ok {
		t.Fatal("flagA has no index")
	}
	if _, ok := indices["flagB"]; !ok {
		t.Fatal("flagB has no index")
	}
	// Indices should be in sorted order
	assertEqual(t, uint32(0), indices["flagA"])
	assertEqual(t, uint32(1), indices["flagB"])
}

func TestFilteredContextEvaluation(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"email-flag": {
				"state": "ENABLED",
				"defaultVariant": "default",
				"variants": { "default": false, "premium": true },
				"targeting": {
					"if": [
						{ "==": [{ "var": "email" }, "admin@example.com"] },
						"premium", null
					]
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	// Large context — only "email" matters
	ctx := map[string]interface{}{
		"targetingKey": "user-123",
		"email":        "admin@example.com",
		"name":         "Admin User",
		"age":          30,
		"country":      "US",
		"tier":         "premium",
		"department":   "engineering",
	}

	result := e.EvaluateFlag("email-flag", ctx)
	assertEqual(t, true, result.Value)
	assertEqual(t, "premium", result.Variant)
	assertEqual(t, "TARGETING_MATCH", result.Reason)

	// Non-matching email
	ctx2 := map[string]interface{}{
		"targetingKey": "user-456",
		"email":        "regular@example.com",
		"name":         "Regular User",
		"age":          25,
	}
	result = e.EvaluateFlag("email-flag", ctx2)
	assertEqual(t, false, result.Value)
	assertEqual(t, "default", result.Variant)
}

func TestPreEvaluatedCache(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"static-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false }
			},
			"disabled-flag": {
				"state": "DISABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false }
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	// These should be served from pre-evaluated cache
	ctx := map[string]interface{}{
		"targetingKey": "user-1",
		"anything":     "value",
	}

	result := e.EvaluateFlag("static-flag", ctx)
	assertEqual(t, true, result.Value)
	assertEqual(t, "STATIC", result.Reason)

	result = e.EvaluateFlag("disabled-flag", ctx)
	if result.Value != nil {
		t.Errorf("expected nil value for disabled flag, got %v", result.Value)
	}
	assertEqual(t, "DISABLED", result.Reason)
}

func TestConcurrentAccess(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"concurrent-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "==": [{ "var": "user" }, "admin"] },
						"on", "off"
					]
				}
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 20)

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := map[string]interface{}{"user": "admin"}
			result := e.EvaluateFlag("concurrent-flag", ctx)
			if result.Value != true {
				errs <- fmt.Errorf("goroutine %d: expected true, got %v", i, result.Value)
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent error: %v", err)
	}
}

func TestTypedEvaluators(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
		"flags": {
			"bool-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false }
			},
			"string-flag": {
				"state": "ENABLED",
				"defaultVariant": "hello",
				"variants": { "hello": "world" }
			},
			"int-flag": {
				"state": "ENABLED",
				"defaultVariant": "val",
				"variants": { "val": 42 }
			},
			"float-flag": {
				"state": "ENABLED",
				"defaultVariant": "val",
				"variants": { "val": 3.14 }
			}
		}
	}`

	upd := e.UpdateState(config)
	if !upd.Success {
		t.Fatalf("UpdateState failed: %v", upd.Error)
	}

	ctx := map[string]interface{}{}

	bg := context.Background()
	if v, _, _, _, err := e.ResolveBooleanValue(bg, "bool-flag", ctx); err != nil || v != true {
		t.Errorf("ResolveBooleanValue: expected true, got %v %v", v, err)
	}
	if v, _, _, _, err := e.ResolveStringValue(bg, "string-flag", ctx); err != nil || v != "world" {
		t.Errorf("ResolveStringValue: expected 'world', got %v %v", v, err)
	}
	if v, _, _, _, err := e.ResolveIntValue(bg, "int-flag", ctx); err != nil || v != 42 {
		t.Errorf("ResolveIntValue: expected 42, got %v %v", v, err)
	}
	if v, _, _, _, err := e.ResolveFloatValue(bg, "float-flag", ctx); err != nil || v != 3.14 {
		t.Errorf("ResolveFloatValue: expected 3.14, got %v %v", v, err)
	}

	// Missing flags are FLAG_NOT_FOUND: the caller applies its default.
	var re *ResolutionError
	if _, _, _, _, err := e.ResolveBooleanValue(bg, "missing", ctx); !errors.As(err, &re) || re.ErrorCode() != ErrorFlagNotFound {
		t.Errorf("ResolveBooleanValue missing: %v", err)
	}
	if _, _, _, _, err := e.ResolveIntValue(bg, "missing", ctx); !errors.As(err, &re) || re.ErrorCode() != ErrorFlagNotFound {
		t.Errorf("ResolveIntValue missing: %v", err)
	}
}

// TestGenerationGuard exercises the race between cache.Load() and pool acquire.
//
// Without the generation check, this sequence causes wrong results:
//  1. Goroutine loads cache snap V1 (flag indices: probe=0, padA=1, padB=2)
//  2. UpdateState swaps to V2 (flag indices shift: padC=0, padD=1, probe=2)
//  3. Goroutine gets V2 instance but uses V1 index 0 → evaluates padC instead of probe
//
// The test alternates between two configs with different flag sets, causing
// indices to shift. Evaluator goroutines verify the result is always valid
// for the "probe" flag and never a value leaked from a padding flag.
func TestGenerationGuard(t *testing.T) {
	// Small pool to increase contention window; flag indices are stateful mode.
	e, err := NewFlagEvaluator(WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(2), WithCompileCache(false))
	if err != nil {
		t.Fatalf("failed to create evaluator: %v", err)
	}
	t.Cleanup(func() { e.Close() })

	// Config A: padA and padB occupy low indices, probe is at a higher index.
	// probe targets on "tier" == "premium" → variant "yes" (value "AAA")
	configA := `{
		"flags": {
			"aaa-pad-1": {
				"state": "ENABLED",
				"defaultVariant": "v",
				"variants": { "v": "PADDING_A1" }
			},
			"aaa-pad-2": {
				"state": "ENABLED",
				"defaultVariant": "v",
				"variants": { "v": "PADDING_A2" }
			},
			"probe": {
				"state": "ENABLED",
				"defaultVariant": "no",
				"variants": { "yes": "AAA", "no": "default-A" },
				"targeting": {
					"if": [{ "==": [{ "var": "tier" }, "premium"] }, "yes", null]
				}
			}
		}
	}`

	// Config B: different padding flags shift indices. probe should return "BBB".
	configB := `{
		"flags": {
			"zzz-pad-3": {
				"state": "ENABLED",
				"defaultVariant": "v",
				"variants": { "v": "PADDING_B3" }
			},
			"zzz-pad-4": {
				"state": "ENABLED",
				"defaultVariant": "v",
				"variants": { "v": "PADDING_B4" }
			},
			"zzz-pad-5": {
				"state": "ENABLED",
				"defaultVariant": "v",
				"variants": { "v": "PADDING_B5" }
			},
			"probe": {
				"state": "ENABLED",
				"defaultVariant": "no",
				"variants": { "yes": "BBB", "no": "default-B" },
				"targeting": {
					"if": [{ "==": [{ "var": "tier" }, "premium"] }, "yes", null]
				}
			}
		}
	}`

	// Valid results for "probe" across either config
	validValues := map[interface{}]bool{
		"AAA":       true,
		"BBB":       true,
		"default-A": true,
		"default-B": true,
	}

	// Initialize with config A
	if upd := e.UpdateState(configA); !upd.Success {
		t.Fatalf("initial UpdateState failed: %v", upd.Error)
	}

	const (
		numEvaluators  = 8
		numUpdates     = 50
		evalsPerUpdate = 20
	)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	errs := make(chan string, numEvaluators*numUpdates*evalsPerUpdate)

	// Evaluator goroutines: continuously evaluate "probe" and verify results
	for g := 0; g < numEvaluators; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ctx := map[string]interface{}{"tier": "premium", "targetingKey": "user-1"}
			for {
				select {
				case <-stop:
					return
				default:
				}
				result := e.EvaluateFlag("probe", ctx)
				if !validValues[result.Value] {
					errs <- fmt.Sprintf(
						"goroutine %d: INVALID value %q (variant=%s reason=%s) — possible stale index",
						id, result.Value, result.Variant, result.Reason,
					)
				}
			}
		}(g)
	}

	// Updater: rapidly alternate configs to maximize the race window
	for i := 0; i < numUpdates; i++ {
		if i%2 == 0 {
			e.UpdateState(configB)
		} else {
			e.UpdateState(configA)
		}
	}

	close(stop)
	wg.Wait()
	close(errs)

	for msg := range errs {
		t.Error(msg)
	}
}

// ---- Test helpers ----

func assertEqual(t *testing.T, expected, actual interface{}) {
	t.Helper()
	if expected != actual {
		t.Errorf("expected %v (%T), got %v (%T)", expected, expected, actual, actual)
	}
}

func assertContains(t *testing.T, slice interface{}, item interface{}) {
	t.Helper()
	switch s := slice.(type) {
	case []string:
		for _, v := range s {
			if v == item {
				return
			}
		}
		t.Errorf("expected %v to contain %v", s, item)
	default:
		t.Errorf("assertContains: unsupported slice type %T", slice)
	}
}

func TestFlagSetMetadata(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
"metadata": {
"flagSet": "my-flag-set",
"version": "1.0.0",
"environment": "production"
},
"flags": {
"someFlag": {
"state": "ENABLED",
"defaultVariant": "on",
"variants": { "on": true, "off": false }
}
}
}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful")
	}
	meta := e.FlagSetMetadata()
	if meta["flagSet"] != "my-flag-set" {
		t.Errorf("expected flagSet = 'my-flag-set', got %v", meta["flagSet"])
	}
	if meta["version"] != "1.0.0" {
		t.Errorf("expected version = '1.0.0', got %v", meta["version"])
	}
}

func TestFlagSetMetadataAbsent(t *testing.T) {
	e := newTestEvaluator(t)

	config := `{
"flags": {
"someFlag": {
"state": "ENABLED",
"defaultVariant": "on",
"variants": { "on": true }
}
}
}`

	result := e.UpdateState(config)
	if !result.Success {
		t.Fatalf("UpdateState failed: %v", result.Error)
	}
	if !result.Success {
		t.Fatalf("UpdateState not successful")
	}
	if md := e.FlagSetMetadata(); md == nil || len(md) != 0 {
		t.Errorf("expected FlagSetMetadata() to be an empty map, got %#v", md)
	}
}

// set_validation_mode returns a status: 0 for a valid mode, 1 for an invalid
// one, which setValidationMode reports as an error.
func TestSetValidationModeStatus(t *testing.T) {
	e := newTestEvaluator(t)
	inst, err := e.instantiate()
	if err != nil {
		t.Fatal(err)
	}
	defer inst.module.Close(e.ctx)
	fn := inst.module.ExportedFunction("set_validation_mode")
	for _, mode := range []uint64{0, 1, 2} {
		if err := setValidationMode(e.ctx, fn, mode); err != nil {
			t.Errorf("mode %d: %v", mode, err)
		}
	}
	if err := setValidationMode(e.ctx, fn, 3); err == nil {
		t.Error("mode 3: no error, want an invalid mode error")
	}
}

// Close is idempotent; afterwards every evaluation, also of flags answered on
// the host, is an ERROR/GENERAL result and every update a rejected one, in
// both modes (wrapper API contract, Lifecycle).
func TestCloseSemantics(t *testing.T) {
	const config = `{"metadata": {"flagSetId": "set"}, "flags": {
		"static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
		"off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
		"targeted": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
			"targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", null]}}
	}}`
	for _, cache := range []bool{false, true} {
		t.Run(fmt.Sprintf("compileCache=%v", cache), func(t *testing.T) {
			e, err := NewFlagEvaluator(WithCompileCache(cache))
			if err != nil {
				t.Fatal(err)
			}
			if r := e.UpdateState(config); !r.Success {
				t.Fatal(r.Error)
			}
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
			if err := e.Close(); err != nil {
				t.Fatalf("second Close: %v", err)
			}
			ctx := map[string]interface{}{"tier": "gold"}
			for _, key := range []string{"static", "off", "targeted", "missing"} {
				r := e.EvaluateFlag(key, ctx)
				if r.Reason != ReasonError || r.ErrorCode != ErrorGeneral || !strings.Contains(r.ErrorMessage, "closed") || r.Variant != "" {
					t.Errorf("%s after Close: %+v", key, r)
				}
				var re *ResolutionError
				if _, _, reason, md, err := e.ResolveBooleanValue(context.Background(), key, ctx); !errors.As(err, &re) ||
					re.ErrorCode() != ErrorGeneral || reason != ReasonError || md == nil {
					t.Errorf("%s: flagd-api after Close: %q %v %v", key, reason, md, err)
				}
			}
			if r := e.UpdateState(config); r.Success || !strings.Contains(r.Error, "closed") || r.ChangedFlags == nil {
				t.Errorf("UpdateState after Close: %+v", r)
			}
			if err := e.SetFlags(config); err == nil || err.Error() != "flag configuration not applied: evaluator is closed" {
				t.Errorf("SetFlags after Close: %v", err)
			}
		})
	}
}

// A getter waiting for an instance stops waiting when the evaluator closes.
func TestCloseWakesWaitingEvaluation(t *testing.T) {
	e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1))
	if err != nil {
		t.Fatal(err)
	}
	if r := e.UpdateState(`{"flags": {"t": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
		"targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", null]}}}}`); !r.Success {
		t.Fatal(r.Error)
	}
	held := e.pool.takeIdle() // every instance busy
	done := make(chan *EvaluationResult, 1)
	go func() { done <- e.EvaluateFlag("t", map[string]interface{}{"tier": "gold"}) }()
	for e.pool.waiting.Load() == 0 {
		runtime.Gosched()
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.ErrorCode != ErrorGeneral || !strings.Contains(r.ErrorMessage, "closed") {
			t.Fatalf("waiting evaluation: %+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("evaluation still blocked after Close")
	}
	for _, inst := range held {
		e.pool.put(inst)
	}
}

// EvaluateFlag's FlagMetadata is an empty map when there is none, never nil
// (wrapper API contract, Result shape), on every path.
func TestEvaluateFlagMetadataNeverNil(t *testing.T) {
	for _, cache := range []bool{false, true} {
		e, err := NewFlagEvaluator(WithCompileCache(cache))
		if err != nil {
			t.Fatal(err)
		}
		check := func(what string, r *EvaluationResult) {
			t.Helper()
			if r.FlagMetadata == nil || len(r.FlagMetadata) != 0 {
				t.Errorf("compileCache=%v, %s: metadata %#v", cache, what, r.FlagMetadata)
			}
		}
		check("before configuration", e.EvaluateFlag("f", nil))
		if r := e.UpdateState(`{"flags": {
			"static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true}},
			"t": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true},
				"targeting": {"if": [{"var": "x"}, "on", null]}}}}`); !r.Success {
			t.Fatal(r.Error)
		}
		check("unknown flag", e.EvaluateFlag("missing", nil))
		check("static flag", e.EvaluateFlag("static", nil))
		check("targeting flag", e.EvaluateFlag("t", map[string]interface{}{"x": true}))
		check("invalid context", e.EvaluateFlag("t", map[string]interface{}{"x": make(chan int)}))
		e.Close()
		check("after Close", e.EvaluateFlag("t", nil))
	}
}

// A panic in a loader step of an update (before anything is stored) is an
// error that marks the loader trapped, so UpdateState fails and retires it;
// steps after the store are not recovered (the update has applied).
func TestLoaderStepRecoversPanic(t *testing.T) {
	loader := &wasmInstance{}
	err := loaderStep(loader, func() error { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") || !loader.trapped {
		t.Fatalf("panic: err %v, trapped %v", err, loader.trapped)
	}
	loader = &wasmInstance{}
	want := errors.New("plain")
	if err := loaderStep(loader, func() error { return want }); err != want || loader.trapped {
		t.Fatalf("error: err %v, trapped %v", err, loader.trapped)
	}
}

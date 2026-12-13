package evaluator_test

import (
	"context"
	"math"
	"reflect"
	"strings"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// Edge cases of the host<->WASM boundary (#135): bounded buffers, the
// hand-written context writer and reused per-instance scratch.

const boundaryConfig = `{
  "metadata": {"flagSetId": "set"},
  "flags": {
    "eq": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": "ON", "off": "OFF"},
           "metadata": {"owner": "team", "rank": 3},
           "targeting": {"if": [{"==": [{"var": "attr"}, {"var": "want"}]}, "on", null]}},
    "ab": {"state": "ENABLED", "defaultVariant": "control", "variants": {"control": "c", "treatment": "t"},
           "targeting": {"fractional": [{"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]}, ["control", 50], ["treatment", 50]]}}
  }
}`

// boundarySetMetadata is boundaryConfig's flag-set metadata: what error
// results that are not the flag's carry (FLAG_NOT_FOUND, GENERAL,
// INVALID_CONTEXT), on both surfaces.
var boundarySetMetadata = map[string]any{"flagSetId": "set"}

func newBoundaryEvaluator(t *testing.T, opts []evaluator.Option) *evaluator.FlagEvaluator {
	t.Helper()
	e := newAPIEvaluator(t, opts...)
	if err := e.SetFlags(boundaryConfig); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestBoundaryOversizedContext(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			big := strings.Repeat("x", 1024*1024+1) // > the 1 MiB context buffer
			res := e.EvaluateFlag("eq", map[string]any{"attr": big, "want": "y"})
			if res.ErrorCode != evaluator.ErrorInvalidContext || res.Reason != evaluator.ReasonError ||
				!strings.Contains(res.ErrorMessage, "exceeds the maximum") || !reflect.DeepEqual(res.FlagMetadata, boundarySetMetadata) {
				t.Fatalf("oversized context: want an INVALID_CONTEXT result with the flag-set metadata, got %+v", res)
			}
			_, _, reason, md, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": big, "want": "y"})
			if code(err) != evaluator.ErrorInvalidContext || reason != evaluator.ReasonError || !reflect.DeepEqual(md, boundarySetMetadata) {
				t.Fatalf("flagd-api oversized context: want INVALID_CONTEXT/ERROR, got %q/%q %v", code(err), reason, md)
			}
			// The limit applies to what is sent: "ab" needs targetingKey
			// alone, so an oversized value under another key is filtered out.
			if res := e.EvaluateFlag("ab", map[string]any{"attr": big, "targetingKey": "u"}); res.ErrorCode != "" {
				t.Fatalf("oversized value in a filtered-out key: got %+v", res)
			}
			// The instance stays usable, and the next (small) context is not
			// polluted by the oversized one.
			for i := 0; i < 8; i++ { // cycle through the pool
				v, variant, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": "y", "want": "y"})
				if err != nil || v != "ON" || variant != "on" {
					t.Fatalf("after oversized context: got %q/%q/%v", v, variant, err)
				}
			}
		})
	}
}

// Contexts larger than an instance's initial context buffer (16 KiB) grow
// it, up to the 1 MiB limit; small contexts after a large one still
// evaluate correctly (#277).
func TestBoundaryContextBufferGrows(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			// The serialized context is the value twice plus a few bytes of JSON.
			for _, size := range []int{100, 16 << 10, 40 << 10, 300 << 10, 1024*1024 - 64} {
				big := strings.Repeat("y", size/2)
				v, variant, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": big, "want": big})
				if err != nil || v != "ON" || variant != "on" {
					t.Fatalf("context of %d bytes: got %q/%q/%v", size, v, variant, err)
				}
				v, _, _, _, err = e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": "a", "want": "b"})
				if err != nil || v != "OFF" {
					t.Fatalf("small context after %d bytes: got %q/%v", size, v, err)
				}
			}
		})
	}
}

// A context value JSON cannot represent is an INVALID_CONTEXT result, never a
// silent null (wrapper API contract, Error signalling); the instance stays
// usable.
func TestBoundaryUnserializableContext(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	values := map[string]any{
		"NaN":     math.NaN(),
		"+Inf":    math.Inf(1),
		"float32": float32(math.Inf(-1)),
		"chan":    make(chan int),
		"func":    func() {},
		"cycle":   cyclic,
		"nested":  []any{1.0, math.NaN()},
	}
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			for name, v := range values {
				res := e.EvaluateFlag("eq", map[string]any{"attr": v, "want": "y"})
				if res.ErrorCode != evaluator.ErrorInvalidContext || res.Reason != evaluator.ReasonError || res.ErrorMessage == "" ||
					!reflect.DeepEqual(res.FlagMetadata, boundarySetMetadata) {
					t.Errorf("%s: got %+v, want INVALID_CONTEXT with the flag-set metadata", name, res)
				}
				res.FlagMetadata["injected"] = true // a copy: the next result is unchanged
				// Only what is sent counts: "ab" needs targetingKey alone.
				if res := e.EvaluateFlag("ab", map[string]any{"attr": v, "targetingKey": "u"}); res.ErrorCode != "" {
					t.Errorf("%s: a filtered-out value failed the evaluation: %+v", name, res)
				}
				_, _, reason, md, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": v})
				if code(err) != evaluator.ErrorInvalidContext || reason != evaluator.ReasonError || !reflect.DeepEqual(md, boundarySetMetadata) {
					t.Errorf("%s: flagd-api got %q/%q %v, want INVALID_CONTEXT/ERROR with the flag-set metadata", name, code(err), reason, md)
				}
			}
			if v, _, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": "y", "want": "y"}); err != nil || v != "ON" {
				t.Fatalf("after an unserializable context: got %q/%v", v, err)
			}
		})
	}
}

// A configuration over the size limit is a rejected update, not an error;
// the current configuration keeps serving.
func TestBoundaryOversizedConfig(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			res := e.UpdateState(strings.Repeat(" ", 100*1024*1024+1))
			if res.Success || !strings.Contains(res.Error, "exceeds the maximum") || res.ChangedFlags == nil || len(res.ChangedFlags) != 0 {
				t.Fatalf("got %+v, want a rejected update", res)
			}
			if v, _, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": 1, "want": 1}); err != nil || v != "ON" {
				t.Fatalf("after an oversized configuration: got %q/%v", v, err)
			}
		})
	}
}

func TestBoundaryOversizedFlagKey(t *testing.T) {
	long := strings.Repeat("k", 300) // > 256 bytes
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			// Both modes answer unknown flags on the host, whatever the key length.
			res := e.EvaluateFlag(long, map[string]any{"targetingKey": "u"})
			if res.ErrorCode != evaluator.ErrorFlagNotFound {
				t.Fatalf("want FLAG_NOT_FOUND, got %+v / %v", res, res.ErrorMessage)
			}
			if v, _, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": 1, "want": 1}); err != nil || v != "ON" {
				t.Fatalf("after oversized key: got %q/%v", v, err)
			}
		})
	}
}

// Context values that need JSON escaping reach the rule unchanged.
func TestBoundaryContextEscaping(t *testing.T) {
	values := []any{
		`quote " backslash \ slash /`,
		"ctl \n\r\t \x01\x1f end",
		"unicode äöü € 🚀",
		"",
		true, false, nil,
		float64(1.5), float32(2.5), 42, int64(-7),
		[]any{"a", 1.0},
	}
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			for _, v := range values {
				got, _, _, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": v, "want": v})
				if err != nil || got != "ON" {
					t.Errorf("value %#v: got %q/%v, want ON", v, got, err)
				}
			}
			// A mismatch must not match (the writer does not drop values).
			got, _, _, _, _ := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": `a"b`, "want": `a\"b`})
			if got != "OFF" {
				t.Errorf("distinct values matched: got %q", got)
			}
		})
	}
}

// Results stay correct and caller-owned across repeated evaluations and
// configuration changes (reused scratch, metadata maps).
func TestBoundaryRepeatedEvaluations(t *testing.T) {
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			ctx := context.Background()
			for i := 0; i < 50; i++ {
				ec := map[string]any{"attr": i % 2, "want": 0, "targetingKey": "user-" + strings.Repeat("x", i)}
				v, variant, reason, md, err := e.ResolveStringValue(ctx, "eq", ec)
				wantV, wantVariant := "OFF", "off"
				if i%2 == 0 {
					wantV, wantVariant = "ON", "on"
				}
				if err != nil || v != wantV || variant != wantVariant {
					t.Fatalf("iteration %d: got %q/%q/%q/%v", i, v, variant, reason, err)
				}
				if md["owner"] != "team" || md["rank"] != float64(3) {
					t.Fatalf("iteration %d: metadata %v", i, md)
				}
				md["owner"] = "mutated"
				md["injected"] = i
				full := e.EvaluateFlag("eq", ec)
				if full.FlagMetadata["owner"] != "team" || full.FlagMetadata["injected"] != nil {
					t.Fatalf("iteration %d: metadata shared between calls: %+v / %v", i, full, full.ErrorMessage)
				}
				full.FlagMetadata["owner"] = "mutated too"
			}
			// Same variant names, different values after an update.
			if err := e.SetFlags(strings.ReplaceAll(boundaryConfig, `"ON"`, `"ON2"`)); err != nil {
				t.Fatal(err)
			}
			if v, _, _, _, err := e.ResolveStringValue(ctx, "eq", map[string]any{"attr": 1, "want": 1}); err != nil || v != "ON2" {
				t.Fatalf("after update: got %q/%v", v, err)
			}
		})
	}
}

// Allocation budget of a targeted evaluation (U2-like), to keep the boundary
// allocation-lean. Logged; the budget leaves headroom over today's counts.
func TestBoundaryAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	const cfg = `{"flags": {"t": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
	  "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "granted", null]}}}}`
	ctx := map[string]any{"targetingKey": "user-123", "role": "admin", "tier": "premium", "environment": "production"}
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(cfg); err != nil {
				t.Fatal(err)
			}
			eval := testing.AllocsPerRun(200, func() {
				if res := e.EvaluateFlag("t", ctx); res.ErrorCode != "" {
					t.Fatal(res.ErrorMessage)
				}
			})
			api := testing.AllocsPerRun(200, func() {
				if v, _, _, _, err := e.ResolveBooleanValue(context.Background(), "t", ctx); err != nil || !v {
					t.Fatal(v, err)
				}
			})
			t.Logf("allocs/op: EvaluateFlag %.1f, ResolveBooleanValue %.1f", eval, api)
			if eval > 4 || api > 4 {
				t.Errorf("allocation budget exceeded: EvaluateFlag %.1f, ResolveBooleanValue %.1f (want <= 4)", eval, api)
			}
		})
	}
}

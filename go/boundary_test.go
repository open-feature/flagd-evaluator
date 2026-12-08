package evaluator_test

import (
	"context"
	"strings"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// Edge cases of the host<->WASM boundary (#135): bounded buffers, the
// hand-written context writer, reused per-instance scratch and interned
// result strings.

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
			_, err := e.EvaluateFlag("eq", map[string]any{"attr": big, "want": "y"})
			if err == nil || !strings.Contains(err.Error(), "context too large") {
				t.Fatalf("oversized context: want a 'context too large' error, got %v", err)
			}
			_, _, reason, _, err := e.ResolveStringValue(context.Background(), "eq", map[string]any{"attr": big, "want": "y"})
			if code(err) != evaluator.ErrorGeneral || reason != evaluator.ReasonError {
				t.Fatalf("flagd-api oversized context: want GENERAL/ERROR, got %q/%q", code(err), reason)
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

func TestBoundaryOversizedFlagKey(t *testing.T) {
	long := strings.Repeat("k", 300) // > the 256-byte flag key buffer
	for _, m := range apiModes {
		t.Run(m.name, func(t *testing.T) {
			e := newBoundaryEvaluator(t, m.opts)
			res, err := e.EvaluateFlag(long, map[string]any{"targetingKey": "u"})
			switch {
			case err != nil:
				// Stateful mode asks WASM; the key does not fit its buffer.
				if !strings.Contains(err.Error(), "flag key too large") {
					t.Fatalf("want a 'flag key too large' error, got %v", err)
				}
			case res.ErrorCode != evaluator.ErrorFlagNotFound:
				// Compile-cache mode answers unknown flags on the host.
				t.Fatalf("want FLAG_NOT_FOUND, got %+v", res)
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
// configuration changes (reused scratch, interned strings, metadata maps).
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
				full, err := e.EvaluateFlag("eq", ec)
				if err != nil || full.FlagMetadata["owner"] != "team" || full.FlagMetadata["injected"] != nil {
					t.Fatalf("iteration %d: metadata shared between calls: %+v / %v", i, full, err)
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
				if _, err := e.EvaluateFlag("t", ctx); err != nil {
					t.Fatal(err)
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

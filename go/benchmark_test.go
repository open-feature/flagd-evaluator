package evaluator

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// Standard context definitions from BENCHMARKS.md

var emptyCtx = map[string]interface{}{}

var smallCtx = map[string]interface{}{
	"targetingKey": "user-123",
	"tier":         "premium",
	"role":         "admin",
	"region":       "us-east",
	"score":        85,
}

func makeLargeCtx() map[string]interface{} {
	ctx := map[string]interface{}{
		"targetingKey": "user-123",
		"tier":         "premium",
		"role":         "admin",
		"region":       "us-east",
		"score":        85,
	}
	for i := 0; i < 100; i++ {
		switch i % 3 {
		case 0:
			ctx[fmt.Sprintf("attr_%d", i)] = fmt.Sprintf("value-%d", i)
		case 1:
			ctx[fmt.Sprintf("attr_%d", i)] = i * 42
		case 2:
			ctx[fmt.Sprintf("attr_%d", i)] = i%2 == 0
		}
	}
	return ctx
}

// Flag configurations from BENCHMARKS.md

const (
	simpleFlagConfig = `{
		"flags": {
			"simple-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false }
			}
		}
	}`

	simpleTargetingConfig = `{
		"flags": {
			"targeting-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [{ "==": [{ "var": "tier" }, "premium"] }, "on", "off"]
				}
			}
		}
	}`

	complexTargetingConfig = `{
		"flags": {
			"complex-flag": {
				"state": "ENABLED",
				"defaultVariant": "basic",
				"variants": { "premium": "premium-tier", "standard": "standard-tier", "basic": "basic-tier" },
				"targeting": {
					"if": [
						{ "and": [
							{ "==": [{ "var": "tier" }, "premium"] },
							{ ">": [{ "var": "score" }, 90] }
						]},
						"premium",
						{ "if": [
							{ "or": [
								{ "==": [{ "var": "tier" }, "standard"] },
								{ ">": [{ "var": "score" }, 50] }
							]},
							"standard",
							"basic"
						]}
					]
				}
			}
		}
	}`

	disabledFlagConfig = `{
		"flags": {
			"disabled-flag": {
				"state": "DISABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false }
			}
		}
	}`

	// Custom operator configs
	fractional2Config = `{
		"flags": {
			"frac2-flag": {
				"state": "ENABLED",
				"defaultVariant": "control",
				"variants": { "control": "control", "treatment": "treatment" },
				"targeting": {
					"fractional": [
						[{ "var": "targetingKey" }],
						["control", 50],
						["treatment", 50]
					]
				}
			}
		}
	}`

	fractional8Config = `{
		"flags": {
			"frac8-flag": {
				"state": "ENABLED",
				"defaultVariant": "v1",
				"variants": { "v1":"v1","v2":"v2","v3":"v3","v4":"v4","v5":"v5","v6":"v6","v7":"v7","v8":"v8" },
				"targeting": {
					"fractional": [
						[{ "var": "targetingKey" }],
						["v1", 12], ["v2", 13], ["v3", 12], ["v4", 13],
						["v5", 12], ["v6", 13], ["v7", 12], ["v8", 13]
					]
				}
			}
		}
	}`

	semverEqConfig = `{
		"flags": {
			"semver-eq-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "sem_ver": [{ "var": "version" }, "=", "1.2.3"] },
						"on", "off"
					]
				}
			}
		}
	}`

	semverRangeConfig = `{
		"flags": {
			"semver-range-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "sem_ver": [{ "var": "version" }, "^", "1.2.0"] },
						"on", "off"
					]
				}
			}
		}
	}`

	startsWithConfig = `{
		"flags": {
			"starts-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "starts_with": [{ "var": "email" }, "admin"] },
						"on", "off"
					]
				}
			}
		}
	}`

	endsWithConfig = `{
		"flags": {
			"ends-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "ends_with": [{ "var": "email" }, "@example.com"] },
						"on", "off"
					]
				}
			}
		}
	}`
)

func newBenchEvaluator(b *testing.B) *FlagEvaluator {
	b.Helper()
	e, err := NewFlagEvaluator(WithPermissiveValidation())
	if err != nil {
		b.Fatalf("failed to create evaluator: %v", err)
	}
	b.Cleanup(func() { e.Close() })
	return e
}

// ====================================================================
// E1-E11: Core Evaluation Matrix
// ====================================================================

// E1: Simple flag, empty context (baseline)
func BenchmarkE1_SimpleFlag_EmptyContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("simple-flag", emptyCtx)
	}
}

// E2: Simple flag, small context (serialization overhead)
func BenchmarkE2_SimpleFlag_SmallContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("simple-flag", smallCtx)
	}
}

// E3: Simple flag, large context (serialization cost dominance)
func BenchmarkE3_SimpleFlag_LargeContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)
	ctx := makeLargeCtx()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("simple-flag", ctx)
	}
}

// E4: Simple targeting, small context
func BenchmarkE4_SimpleTargeting_SmallContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleTargetingConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("targeting-flag", smallCtx)
	}
}

// E5: Simple targeting, large context
func BenchmarkE5_SimpleTargeting_LargeContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleTargetingConfig)
	ctx := makeLargeCtx()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("targeting-flag", ctx)
	}
}

// E6: Complex targeting, small context
func BenchmarkE6_ComplexTargeting_SmallContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(complexTargetingConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("complex-flag", smallCtx)
	}
}

// E7: Complex targeting, large context
func BenchmarkE7_ComplexTargeting_LargeContext(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(complexTargetingConfig)
	ctx := makeLargeCtx()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("complex-flag", ctx)
	}
}

// E8: Targeting match
func BenchmarkE8_TargetingMatch(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleTargetingConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("targeting-flag", smallCtx) // tier=premium matches
	}
}

// E9: Targeting no-match (default)
func BenchmarkE9_TargetingNoMatch(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleTargetingConfig)
	ctx := map[string]interface{}{
		"targetingKey": "user-123",
		"tier":         "free",
		"role":         "user",
		"region":       "eu-west",
		"score":        10,
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("targeting-flag", ctx)
	}
}

// wideConfig is one flag whose rule reads k0..k<n-1>: a flat if chain whose
// branch i matches when k<i> is "v" (as in #336).
func wideConfig(n int) string {
	var sb strings.Builder
	sb.WriteString(`{"flags":{"wide":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"if":[`)
	for i := 0; i < n; i++ {
		fmt.Fprintf(&sb, `{"==":[{"var":"k%d"},"v"]},"on",`, i)
	}
	sb.WriteString(`"off"]}}}}`)
	return sb.String()
}

// E14: a 4,096-key rule with a 2-key context (#343), matching the first and
// the last branch. Filtering the context costs the context, not the rule.
func BenchmarkE14_WideRule_SmallContext(b *testing.B) {
	e := newBenchEvaluator(b)
	if res := e.UpdateState(wideConfig(4096)); !res.Success {
		b.Fatal(res.Error)
	}
	for _, c := range []struct{ name, key string }{{"first", "k0"}, {"last", "k4095"}} {
		ctx := map[string]interface{}{"targetingKey": "user-1", c.key: "v"}
		b.Run(c.name, func(b *testing.B) {
			if r := e.EvaluateFlag("wide", ctx); r.Value != true {
				b.Fatalf("unexpected result %+v", r)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e.EvaluateFlag("wide", ctx)
			}
		})
	}
}

// E10: Disabled flag
func BenchmarkE10_DisabledFlag(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(disabledFlagConfig)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("disabled-flag", emptyCtx)
	}
}

// E13: Static and disabled flags with flag metadata and an object value: the
// most a host-answered result has to copy for the caller.
func BenchmarkE13_PreEvaluatedWithMetadata(b *testing.B) {
	const config = `{
		"flags": {
			"static-object": {
				"state": "ENABLED",
				"defaultVariant": "a",
				"variants": { "a": {"nested": {"k": 1}, "list": [1, 2]}, "b": {} },
				"metadata": { "owner": "team-a", "version": 1 }
			},
			"static-bool": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false },
				"metadata": { "owner": "team-a", "version": 1 }
			},
			"disabled": {
				"state": "DISABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false },
				"metadata": { "owner": "team-a", "version": 1 }
			}
		}
	}`
	e := newBenchEvaluator(b)
	e.UpdateState(config)
	for _, key := range []string{"static-bool", "static-object", "disabled"} {
		b.Run(key, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				e.EvaluateFlag(key, emptyCtx)
			}
		})
	}
	// The typed methods only read the result.
	b.Run("ResolveBooleanValue", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			e.ResolveBooleanValue(context.Background(), "static-bool", emptyCtx)
		}
	})
}

// E11: Missing flag
func BenchmarkE11_MissingFlag(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(`{"flags": {}}`)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("nonexistent", emptyCtx)
	}
}

// E12: Unknown flag key with a configuration loaded, in both modes, through
// EvaluateFlag and the flagd-api; "long" is a key over 256 bytes.
// Unknown keys are answered on the host, without WASM.
func BenchmarkE12_UnknownFlag(b *testing.B) {
	keys := []struct{ name, key string }{
		{"short", "nonexistent"},
		{"long", strings.Repeat("k", 300)},
	}
	modes := []struct {
		name string
		opts []Option
	}{
		{"stateful", []Option{WithPermissiveValidation(), WithCompileCache(false)}},
		{"compile-cache", []Option{WithPermissiveValidation(), WithCompileCache(true)}},
	}
	for _, m := range modes {
		e, err := NewFlagEvaluator(m.opts...)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { e.Close() })
		if upd := e.UpdateState(simpleTargetingConfig); !upd.Success {
			b.Fatal(upd.Error)
		}
		for _, k := range keys {
			b.Run(m.name+"/"+k.name+"/EvaluateFlag", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					e.EvaluateFlag(k.key, smallCtx)
				}
			})
			b.Run(m.name+"/"+k.name+"/ResolveBooleanValue", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					e.ResolveBooleanValue(context.Background(), k.key, smallCtx)
				}
			})
		}
		// With flag-set metadata, which a FLAG_NOT_FOUND result carries: a
		// copy for EvaluateFlag and the flagd-api, none for the typed methods.
		if upd := e.UpdateState(`{"metadata": {"flagSetId": "set-1", "version": "v1"}, "flags": {}}`); !upd.Success {
			b.Fatal(upd.Error)
		}
		b.Run(m.name+"/metadata/EvaluateFlag", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				e.EvaluateFlag("nonexistent", smallCtx)
			}
		})
		b.Run(m.name+"/metadata/ResolveBooleanValue", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				e.ResolveBooleanValue(context.Background(), "nonexistent", smallCtx)
			}
		})
	}
}

// ====================================================================
// O1-O6: Custom Operator Benchmarks
// ====================================================================

// O1: Fractional (2 buckets)
func BenchmarkO1_Fractional2(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(fractional2Config)
	ctx := map[string]interface{}{"targetingKey": "user-123"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("frac2-flag", ctx)
	}
}

// O2: Fractional (8 buckets)
func BenchmarkO2_Fractional8(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(fractional8Config)
	ctx := map[string]interface{}{"targetingKey": "user-123"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("frac8-flag", ctx)
	}
}

// O3: Semver equality
func BenchmarkO3_SemverEquality(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(semverEqConfig)
	ctx := map[string]interface{}{"version": "1.2.3"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("semver-eq-flag", ctx)
	}
}

// O4: Semver range
func BenchmarkO4_SemverRange(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(semverRangeConfig)
	ctx := map[string]interface{}{"version": "1.5.0"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("semver-range-flag", ctx)
	}
}

// O5: starts_with
func BenchmarkO5_StartsWith(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(startsWithConfig)
	ctx := map[string]interface{}{"email": "admin@example.com"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("starts-flag", ctx)
	}
}

// O6: ends_with
func BenchmarkO6_EndsWith(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(endsWithConfig)
	ctx := map[string]interface{}{"email": "user@example.com"}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("ends-flag", ctx)
	}
}

// ====================================================================
// S1-S5: State Management Benchmarks
// ====================================================================

// S1: Update state (5 flags)
func BenchmarkS1_UpdateState_5Flags(b *testing.B) {
	e := newBenchEvaluator(b)
	config := generateFlagConfig(5)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.UpdateState(config)
	}
}

// S2: Update state (50 flags)
func BenchmarkS2_UpdateState_50Flags(b *testing.B) {
	e := newBenchEvaluator(b)
	config := generateFlagConfig(50)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.UpdateState(config)
	}
}

// S3: Update state (200 flags)
func BenchmarkS3_UpdateState_200Flags(b *testing.B) {
	e := newBenchEvaluator(b)
	config := generateFlagConfig(200)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.UpdateState(config)
	}
}

// S4: Update state (no change — same config twice)
func BenchmarkS4_UpdateState_NoChange(b *testing.B) {
	e := newBenchEvaluator(b)
	config := generateFlagConfig(100)
	e.UpdateState(config) // first call
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.UpdateState(config) // no changes
	}
}

// S5: Update state (1 flag changed in 100)
func BenchmarkS5_UpdateState_1Changed(b *testing.B) {
	e := newBenchEvaluator(b)
	config1 := generateFlagConfig(100)
	e.UpdateState(config1)
	// Change just one flag's variant value
	config2 := generateFlagConfigWithVariant(100, 50, "modified")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i%2 == 0 {
			e.UpdateState(config2)
		} else {
			e.UpdateState(config1)
		}
	}
}

// S6: Update state with 10k flags (the #309 footprint configs), per mode:
// "mixed" repeats rules, "distinct" has no two rules alike.
func BenchmarkS6_UpdateState_10kFlags(b *testing.B) {
	configs := []struct{ name, config string }{
		{"mixed", footprintConfig(10000)},
		{"distinct", footprintConfigDistinct(10000, 0)},
	}
	for _, mode := range []struct {
		name  string
		cache bool
	}{{"stateful", false}, {"cache", true}} {
		for _, c := range configs {
			b.Run(mode.name+"/"+c.name, func(b *testing.B) {
				e, err := NewFlagEvaluator(WithPermissiveValidation(), WithCompileCache(mode.cache))
				if err != nil {
					b.Fatalf("failed to create evaluator: %v", err)
				}
				b.Cleanup(func() { e.Close() })
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if res := e.UpdateState(c.config); !res.Success {
						b.Fatalf("update failed: %s", res.Error)
					}
				}
			})
		}
	}
}

// ====================================================================
// C1-C6: Concurrency Benchmarks
// ====================================================================

// C1: Simple flag, single goroutine (baseline)
func BenchmarkC1_SingleGoroutine(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("simple-flag", emptyCtx)
	}
}

// C2: Simple flag, 4 goroutines
func BenchmarkC2_4Goroutines(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			e.EvaluateFlag("simple-flag", emptyCtx)
		}
	})
}

// C3: Simple flag, 8 goroutines
func BenchmarkC3_8Goroutines(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleFlagConfig)
	b.SetParallelism(8)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			e.EvaluateFlag("simple-flag", emptyCtx)
		}
	})
}

// C4: Targeting flag, 4 goroutines
func BenchmarkC4_Targeting_4Goroutines(b *testing.B) {
	e := newBenchEvaluator(b)
	e.UpdateState(simpleTargetingConfig)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			e.EvaluateFlag("targeting-flag", smallCtx)
		}
	})
}

// C5: Mixed workload, 4 goroutines (realistic production mix)
func BenchmarkC5_MixedWorkload(b *testing.B) {
	config := `{
		"flags": {
			"static-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false }
			},
			"targeting-flag": {
				"state": "ENABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false },
				"targeting": { "if": [{ "==": [{ "var": "tier" }, "premium"] }, "on", "off"] }
			},
			"disabled-flag": {
				"state": "DISABLED",
				"defaultVariant": "off",
				"variants": { "on": true, "off": false }
			}
		}
	}`

	e := newBenchEvaluator(b)
	e.UpdateState(config)
	flags := []string{"static-flag", "targeting-flag", "disabled-flag"}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			e.EvaluateFlag(flags[i%3], smallCtx)
			i++
		}
	})
}

// C6: Read/write contention (evaluate + update_state concurrently)
func BenchmarkC6_ReadWriteContention(b *testing.B) {
	config1 := `{
		"flags": {
			"flag-a": { "state": "ENABLED", "defaultVariant": "on", "variants": { "on": true } }
		}
	}`
	config2 := `{
		"flags": {
			"flag-a": { "state": "ENABLED", "defaultVariant": "off", "variants": { "off": false } }
		}
	}`

	e := newBenchEvaluator(b)
	e.UpdateState(config1)

	// Writer goroutine
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		i := 0
		for {
			select {
			case <-done:
				return
			default:
				if i%2 == 0 {
					e.UpdateState(config1)
				} else {
					e.UpdateState(config2)
				}
				i++
			}
		}
	}()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.EvaluateFlag("flag-a", emptyCtx)
	}
	b.StopTimer()

	close(done)
	wg.Wait()
}

// ====================================================================
// T: Throughput benchmarks — 1000 evaluations per op across N goroutines.
// Exposes mutex contention by measuring aggregate throughput scaling.
// ====================================================================

const throughputOps = 1000

// T1: Pre-evaluated (static) flag, 1 goroutine baseline
func BenchmarkT1_PreEval_1G(b *testing.B) {
	benchThroughput(b, 1, "static-flag", emptyCtx, mixedConfig)
}

// T2: Pre-evaluated (static) flag, 4 goroutines
func BenchmarkT2_PreEval_4G(b *testing.B) {
	benchThroughput(b, 4, "static-flag", emptyCtx, mixedConfig)
}

// T3: Pre-evaluated (static) flag, 16 goroutines
func BenchmarkT3_PreEval_16G(b *testing.B) {
	benchThroughput(b, 16, "static-flag", emptyCtx, mixedConfig)
}

// T4: Targeting flag, 1 goroutine baseline
func BenchmarkT4_Targeting_1G(b *testing.B) {
	benchThroughput(b, 1, "targeting-flag", smallCtx, mixedConfig)
}

// T5: Targeting flag, 4 goroutines
func BenchmarkT5_Targeting_4G(b *testing.B) {
	benchThroughput(b, 4, "targeting-flag", smallCtx, mixedConfig)
}

// T6: Targeting flag, 16 goroutines
func BenchmarkT6_Targeting_16G(b *testing.B) {
	benchThroughput(b, 16, "targeting-flag", smallCtx, mixedConfig)
}

// T7: Mixed workload (static + targeting + disabled), 1 goroutine
func BenchmarkT7_Mixed_1G(b *testing.B) {
	benchThroughputMixed(b, 1)
}

// T8: Mixed workload, 4 goroutines
func BenchmarkT8_Mixed_4G(b *testing.B) {
	benchThroughputMixed(b, 4)
}

// T9: Mixed workload, 16 goroutines
func BenchmarkT9_Mixed_16G(b *testing.B) {
	benchThroughputMixed(b, 16)
}

const mixedConfig = `{
	"flags": {
		"static-flag": {
			"state": "ENABLED",
			"defaultVariant": "on",
			"variants": { "on": true, "off": false }
		},
		"targeting-flag": {
			"state": "ENABLED",
			"defaultVariant": "off",
			"variants": { "on": true, "off": false },
			"targeting": { "if": [{ "==": [{ "var": "tier" }, "premium"] }, "on", "off"] }
		},
		"disabled-flag": {
			"state": "DISABLED",
			"defaultVariant": "off",
			"variants": { "on": true, "off": false }
		}
	}
}`

// benchThroughput runs throughputOps evaluations split across n goroutines per b.N op.
func benchThroughput(b *testing.B, goroutines int, flagKey string, ctx map[string]interface{}, config string) {
	b.Helper()
	e := newBenchEvaluator(b)
	e.UpdateState(config)

	opsPerG := throughputOps / goroutines

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for g := 0; g < goroutines; g++ {
			go func() {
				defer wg.Done()
				for j := 0; j < opsPerG; j++ {
					e.EvaluateFlag(flagKey, ctx)
				}
			}()
		}
		wg.Wait()
	}
}

// benchThroughputMixed runs throughputOps evaluations of mixed flag types across n goroutines.
func benchThroughputMixed(b *testing.B, goroutines int) {
	b.Helper()
	e := newBenchEvaluator(b)
	e.UpdateState(mixedConfig)

	flags := []struct {
		key string
		ctx map[string]interface{}
	}{
		{"static-flag", emptyCtx},
		{"targeting-flag", smallCtx},
		{"disabled-flag", emptyCtx},
	}

	opsPerG := throughputOps / goroutines

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var wg sync.WaitGroup
		wg.Add(goroutines)
		for g := 0; g < goroutines; g++ {
			go func(gIdx int) {
				defer wg.Done()
				for j := 0; j < opsPerG; j++ {
					f := flags[(gIdx+j)%3]
					e.EvaluateFlag(f.key, f.ctx)
				}
			}(g)
		}
		wg.Wait()
	}
}

// ====================================================================
// Helpers
// ====================================================================

func generateFlagConfig(n int) string {
	var buf []byte
	buf = append(buf, `{"flags":{`...)
	for i := 0; i < n; i++ {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, fmt.Sprintf(`"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}`, i)...)
	}
	buf = append(buf, `}}`...)
	return string(buf)
}

func generateFlagConfigWithVariant(n, changedIdx int, variant string) string {
	var buf []byte
	buf = append(buf, `{"flags":{`...)
	for i := 0; i < n; i++ {
		if i > 0 {
			buf = append(buf, ',')
		}
		if i == changedIdx {
			buf = append(buf, fmt.Sprintf(`"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":"%s","off":false}}`, i, variant)...)
		} else {
			buf = append(buf, fmt.Sprintf(`"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}`, i)...)
		}
	}
	buf = append(buf, `}}`...)
	return string(buf)
}

// BenchmarkPrepareFlagsOne measures the fixed cost of a PrepareFlags call:
// a one-flag configuration, as a host preparing one changed flag sends.
func BenchmarkPrepareFlagsOne(b *testing.B) {
	for _, compileCache := range []bool{true, false} {
		b.Run(fmt.Sprintf("compileCache=%v", compileCache), func(b *testing.B) {
			e, err := NewFlagEvaluator(WithCompileCache(compileCache))
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			cfg := generationConfig(0, 1)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := e.PrepareFlags(cfg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkEvaluatePrepared measures EvaluatePrepared on a targeting flag
// and on a static one (answered from the value).
func BenchmarkEvaluatePrepared(b *testing.B) {
	e, err := NewFlagEvaluator()
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()
	prepared, err := e.PrepareFlags(`{"flags": {
	  "static": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
	  "targeted": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
	    "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", "off"]}}}}`)
	if err != nil {
		b.Fatal(err)
	}
	for _, key := range []string{"static", "targeted"} {
		b.Run(key, func(b *testing.B) {
			p := prepared[key]
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				e.EvaluatePrepared(p, smallCtx)
			}
		})
	}
}

// ====================================================================
// Bulk evaluation (#275): every flag of a configuration against one
// context, as an OFREP bulk request or flagd's ResolveAll does, per flag
// (EvaluateFlag / EvaluatePrepared in a loop) and as one batch
// (EvaluateAll / EvaluatePreparedFlags). serial is one goroutine; parallel
// is GOMAXPROCS goroutines on the default pool (GOMAXPROCS instances);
// oversubscribed is 4×GOMAXPROCS goroutines on the same pool.
// ====================================================================

// bulkConfig is a configuration of n flags of mixed kinds: static,
// disabled, and targeting with the common operators.
func bulkConfig(n int) string {
	kinds := []string{
		`"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}`,
		`"state":"ENABLED","defaultVariant":"b","variants":{"a":"a","b":"b"}`,
		`"state":"DISABLED","defaultVariant":"on","variants":{"on":true,"off":false}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"==":[{"var":"tier"},"premium"]},"on","off"]}`,
		`"state":"ENABLED","defaultVariant":"a","variants":{"a":"a","b":"b","c":"c"},"targeting":{"fractional":[["a",34],["b",33],["c",33]]}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.0.0"]},"on","off"]}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"starts_with":[{"var":"email"},"admin"]},"on","off"]}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":1,"off":0},"targeting":{"if":[{"in":[{"var":"country"},["at","de","ch"]]},"on","off"]}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"premium"]},{"ends_with":[{"var":"email"},".com"]}]},"on",null]}`,
		`"state":"ENABLED","defaultVariant":"off","variants":{"on":{"color":"red"},"off":{"color":"blue"}},"targeting":{"if":[{">":[{"var":"age"},21]},"on","off"]}`,
	}
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"bulk-%d":{%s}`, i, kinds[i%len(kinds)])
	}
	b.WriteString(`}}`)
	return b.String()
}

// bulkCtx is an OFREP-like context: the attributes the rules read and some
// they don't.
var bulkCtx = map[string]interface{}{
	"targetingKey": "user-123", "tier": "premium", "version": "2.3.1",
	"email": "admin@example.com", "country": "at", "age": 34.0,
	"locale": "de-AT", "platform": "web", "appVersion": "5.2.0",
	"sessionId": "8c1f0f4e-5c43-4f3e-9b1e-0f6c1e2a9d77", "plan": "team",
	"beta": true, "seats": 12.0,
}

func BenchmarkBulk(b *testing.B) {
	procs := runtime.GOMAXPROCS(0)
	loads := []struct {
		name        string
		parallelism int // 0: serial
	}{{"serial", 0}, {"parallel", 1}, {"oversubscribed", 4}}
	for _, n := range []int{56, 1006} {
		cfg := bulkConfig(n)
		e, err := NewFlagEvaluator()
		if err != nil {
			b.Fatal(err)
		}
		if r := e.UpdateState(cfg); !r.Success {
			b.Fatal(r.Error)
		}
		prepared, err := e.PrepareFlags(cfg)
		if err != nil {
			b.Fatal(err)
		}
		for k, r := range e.EvaluateAll(bulkCtx) {
			if r.IsError() {
				b.Fatalf("%s: %+v", k, r)
			}
		}
		keys := make([]string, 0, n)
		flags := make([]PreparedFlag, 0, n)
		for i := range n {
			k := fmt.Sprintf("bulk-%d", i)
			keys = append(keys, k)
			flags = append(flags, prepared[k])
		}
		ways := []struct {
			name string
			run  func()
		}{
			{"state/perflag", func() {
				for _, k := range keys {
					e.EvaluateFlag(k, bulkCtx)
				}
			}},
			{"state/batch", func() { e.EvaluateAll(bulkCtx) }},
			{"prepared/perflag", func() {
				for _, p := range flags {
					e.EvaluatePrepared(p, bulkCtx)
				}
			}},
			{"prepared/batch", func() { e.EvaluatePreparedFlags(flags, bulkCtx) }},
		}
		for _, w := range ways {
			for _, load := range loads {
				b.Run(fmt.Sprintf("flags=%d/%s/%s", n, w.name, load.name), func(b *testing.B) {
					// Warm every instance's compile cache.
					var wg sync.WaitGroup
					for range procs {
						wg.Add(1)
						go func() { defer wg.Done(); w.run() }()
					}
					wg.Wait()
					b.ReportAllocs()
					b.ResetTimer()
					if load.parallelism == 0 {
						for i := 0; i < b.N; i++ {
							w.run()
						}
						return
					}
					b.SetParallelism(load.parallelism)
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							w.run()
						}
					})
				})
			}
		}
		e.Close()
	}
}

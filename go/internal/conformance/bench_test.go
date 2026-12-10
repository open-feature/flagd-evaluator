package conformance

// Adapter overhead benchmark: the unified harness scenarios U2 (targeted
// boolean flag, small context) and U3 (same flag, ~100 extra attributes) from
// benchmarks/shared/SPEC.md, through
//   - flagd-core: evaluator.NewJSON.ResolveBooleanValue (today's provider path)
//   - wrapper:    FlagEvaluator.EvaluateFlag with the compile cache
//   - flagd-api:  FlagEvaluator.ResolveBooleanValue with the compile cache (the
//                 injected-evaluator provider path)
// Single goroutine, default pool size, like the unified harness.

import (
	"context"
	"io"
	"strconv"
	"testing"

	"github.com/open-feature/flagd/core/pkg/evaluator"
	"github.com/open-feature/flagd/core/pkg/logger"
	"github.com/open-feature/flagd/core/pkg/store"
	"github.com/open-feature/flagd/core/pkg/sync"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
)

const benchFlag = "targeted-access"

func smallCtx() map[string]any {
	return map[string]any{
		"environment": "production", "service": "checkout",
		"targetingKey": "user-123", "tier": "premium", "role": "admin", "region": "us-east", "score": 85,
	}
}

func largeCtx() map[string]any {
	c := smallCtx()
	for i := 0; i < 100; i++ {
		k := "attr_" + strconv.Itoa(i)
		switch i % 4 {
		case 0:
			c[k] = "value-" + strconv.Itoa(i)
		case 1:
			c[k] = i * 7
		case 2:
			c[k] = i%2 == 0
		case 3:
			c[k] = float64(i) * 1.5
		}
	}
	return c
}

func benchFlags(b *testing.B) string { return readFile(b, "../../../benchmarks/shared/flags.json") }

func benchScenario(b *testing.B, evalCtx map[string]any) {
	flags := benchFlags(b)
	b.Run("flagd-core", func(b *testing.B) {
		zl := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
			zapcore.AddSync(io.Discard), zap.NewAtomicLevelAt(zap.InfoLevel)))
		s := store.NewFlags()
		ev := evaluator.NewJSON(logger.NewLogger(zl, false), s)
		if err := ev.SetState(sync.DataSync{FlagData: flags, Source: "bench"}); err != nil {
			b.Fatal(err)
		}
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if v, _, _, _, err := ev.ResolveBooleanValue(ctx, "", benchFlag, evalCtx); err != nil || !v {
				b.Fatal(v, err)
			}
		}
	})
	b.Run("wrapper", func(b *testing.B) {
		e, err := flagdevaluator.NewFlagEvaluator(flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(true))
		if err != nil {
			b.Fatal(err)
		}
		defer e.Close()
		if _, err := e.UpdateState(flags); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if r, err := e.EvaluateFlag(benchFlag, evalCtx); err != nil || r.Value != true {
				b.Fatal(r, err)
			}
		}
	})
	b.Run("flagd-api", func(b *testing.B) {
		e, err := flagdevaluator.NewFlagEvaluator(flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(true))
		if err != nil {
			b.Fatal(err)
		}
		defer e.Close()
		if err := e.SetFlags(flags); err != nil {
			b.Fatal(err)
		}
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if v, _, _, _, err := e.ResolveBooleanValue(ctx, benchFlag, evalCtx); err != nil || !v {
				b.Fatal(v, err)
			}
		}
	})
}

func BenchmarkU2(b *testing.B) { benchScenario(b, smallCtx()) }
func BenchmarkU3(b *testing.B) { benchScenario(b, largeCtx()) }

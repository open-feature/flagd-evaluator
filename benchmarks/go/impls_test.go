package unified

import (
	"context"
	"fmt"
	"io"
	"runtime"

	"github.com/open-feature/flagd/core/pkg/evaluator"
	"github.com/open-feature/flagd/core/pkg/logger"
	"github.com/open-feature/flagd/core/pkg/model"
	"github.com/open-feature/flagd/core/pkg/store"
	"github.com/open-feature/flagd/core/pkg/sync"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
)

// impl is the minimal surface every implementation exposes to the unified
// scenarios. Each method maps 1:1 onto the call a flagd in-process provider
// makes for an OpenFeature evaluation / a sync payload.
type impl interface {
	// load replaces the flag state with the given flagd JSON config.
	load(config string) error
	// evalBool / evalString return the resolved value plus the variant, and
	// an error when the implementation reports an evaluation error.
	evalBool(flagKey string, ctx map[string]any) (bool, string, error)
	evalString(flagKey string, ctx map[string]any) (string, string, error)
	close()
}

type implFactory struct {
	name string
	new  func() (impl, error)
}

var implFactories = []implFactory{
	{name: "evaluator", new: newEvaluatorImpl},
	{name: "evaluator-cache", new: newEvaluatorCacheImpl},
	{name: "flagd-core", new: newFlagdCoreImpl},
}

// evaluator-cache: same wrapper in compile-cache mode (the default).
// Pool set explicitly to the defaults the result notes quote: min 2, max GOMAXPROCS.
func benchPoolOptions() []flagdevaluator.Option {
	return []flagdevaluator.Option{flagdevaluator.WithPoolMin(2), flagdevaluator.WithPoolMax(runtime.GOMAXPROCS(0))}
}

func newEvaluatorCacheImpl() (impl, error) {
	e, err := flagdevaluator.NewFlagEvaluator(append(benchPoolOptions(), flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(true))...)
	if err != nil {
		return nil, err
	}
	return &evaluatorImpl{e: e}, nil
}

// ---------------------------------------------------------------------------
// evaluator: this repo's wazero-based flagd-evaluator wrapper in stateful mode
// (WithCompileCache(false)).
// Production API path: NewFlagEvaluator with pool min 2 / max GOMAXPROCS (set explicitly) and
// permissive validation (matches flagd-core, which only warns on schema
// errors), then UpdateState + EvaluateFlag. EvaluateFlag is the full-detail
// path a provider uses (value + variant + reason), and it internally applies
// the pre-evaluated cache, context-key filtering and evaluate_by_index_bin.
// ---------------------------------------------------------------------------

type evaluatorImpl struct {
	e *flagdevaluator.FlagEvaluator
}

func newEvaluatorImpl() (impl, error) {
	e, err := flagdevaluator.NewFlagEvaluator(append(benchPoolOptions(), flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithCompileCache(false))...)
	if err != nil {
		return nil, err
	}
	return &evaluatorImpl{e: e}, nil
}

func (i *evaluatorImpl) load(config string) error {
	res, err := i.e.UpdateState(config)
	if err != nil {
		return err
	}
	if !res.Success {
		return fmt.Errorf("update_state failed: %s", res.Error)
	}
	return nil
}

func (i *evaluatorImpl) eval(flagKey string, ctx map[string]any) (any, string, error) {
	res, err := i.e.EvaluateFlag(flagKey, ctx)
	if err != nil {
		return nil, "", err
	}
	if res.IsError() {
		return nil, res.Variant, fmt.Errorf("%s: %s", res.ErrorCode, res.ErrorMessage)
	}
	return res.Value, res.Variant, nil
}

func (i *evaluatorImpl) evalBool(flagKey string, ctx map[string]any) (bool, string, error) {
	v, variant, err := i.eval(flagKey, ctx)
	if err != nil {
		return false, variant, err
	}
	b, ok := v.(bool)
	if !ok {
		return false, variant, fmt.Errorf("type mismatch: %T", v)
	}
	return b, variant, nil
}

func (i *evaluatorImpl) evalString(flagKey string, ctx map[string]any) (string, string, error) {
	v, variant, err := i.eval(flagKey, ctx)
	if err != nil {
		return "", variant, err
	}
	s, ok := v.(string)
	if !ok {
		return "", variant, fmt.Errorf("type mismatch: %T", v)
	}
	return s, variant, nil
}

func (i *evaluatorImpl) close() { _ = i.e.Close() }

// ---------------------------------------------------------------------------
// flagd-core: published github.com/open-feature/flagd/core, wired exactly as
// go-sdk-contrib/providers/flagd/pkg/service/in_process.NewInProcessService
// does it: store.NewFlags() + evaluator.NewJSON(logger, store), state pushed
// via SetState(sync.DataSync{...}), evaluation via Resolve<Type>Value with an
// empty reqID and the flattened OpenFeature context.
// The provider's zap logger is Info-level JSON to stderr; we keep the same
// level (so Debug calls short-circuit identically) but write to io.Discard.
// ---------------------------------------------------------------------------

const coreSource = "unified-bench"

type flagdCoreImpl struct {
	ev  *evaluator.JSON
	ctx context.Context
}

func newFlagdCoreImpl() (impl, error) {
	encCfg := zap.NewProductionEncoderConfig()
	encCfg.EncodeTime = zapcore.RFC3339TimeEncoder
	zl := zap.New(zapcore.NewCore(
		zapcore.NewJSONEncoder(encCfg),
		zapcore.AddSync(io.Discard),
		zap.NewAtomicLevelAt(zap.InfoLevel),
	))
	log := logger.NewLogger(zl, false)

	flagStore := store.NewFlags()
	flagStore.FlagSources = append(flagStore.FlagSources, coreSource)
	return &flagdCoreImpl{
		ev:  evaluator.NewJSON(log, flagStore),
		ctx: context.Background(),
	}, nil
}

func (i *flagdCoreImpl) load(config string) error {
	return i.ev.SetState(sync.DataSync{FlagData: config, Source: coreSource})
}

func coreErr(reason string, err error) error {
	if err != nil {
		return err
	}
	if reason == model.DisabledReason || reason == model.FallbackReason {
		return fmt.Errorf("reason %s", reason)
	}
	return nil
}

func (i *flagdCoreImpl) evalBool(flagKey string, ctx map[string]any) (bool, string, error) {
	v, variant, reason, _, err := i.ev.ResolveBooleanValue(i.ctx, "", flagKey, ctx)
	return v, variant, coreErr(reason, err)
}

func (i *flagdCoreImpl) evalString(flagKey string, ctx map[string]any) (string, string, error) {
	v, variant, reason, _, err := i.ev.ResolveStringValue(i.ctx, "", flagKey, ctx)
	return v, variant, coreErr(reason, err)
}

func (i *flagdCoreImpl) close() {}

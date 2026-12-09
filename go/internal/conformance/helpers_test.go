package conformance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/open-feature/flagd/core/pkg/evaluator"
	"github.com/open-feature/flagd/core/pkg/logger"
	"github.com/open-feature/flagd/core/pkg/model"
	"github.com/open-feature/flagd/core/pkg/store"
	"github.com/open-feature/flagd/core/pkg/sync"
	"go.uber.org/zap"

	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
)

const testSource = "testbed"

// pair is flagd/core's evaluator.NewJSON (wired like the in-process provider:
// a store plus NewJSON) next to the flagd-api methods of FlagEvaluator.
type pair struct {
	store *store.Store
	json  *evaluator.JSON
	ad    *flagdevaluator.FlagEvaluator
}

func newPair(t testing.TB, opts ...flagdevaluator.Option) *pair {
	t.Helper()
	log := logger.NewLogger(zap.NewNop(), false)
	s, err := store.NewStore(log, []string{testSource})
	if err != nil {
		t.Fatal(err)
	}
	ad, err := flagdevaluator.NewFlagEvaluator(append(opts, flagdevaluator.WithPoolMin(4), flagdevaluator.WithPoolMax(4))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ad.Close() })
	return &pair{store: s, json: evaluator.NewJSON(log, s), ad: ad}
}

// load applies a configuration to both; it reports each side's error.
func (p *pair) load(cfg string) (jsonErr, adErr error) {
	return p.json.SetState(sync.DataSync{FlagData: cfg, Source: testSource}), p.ad.SetFlags(cfg)
}

func (p *pair) keys(t testing.TB) []string {
	flags, _, err := p.store.GetAll(context.Background(), &store.Selector{})
	if err != nil {
		t.Fatal(err)
	}
	keys := []string{"no-such-flag"}
	for _, f := range flags {
		keys = append(keys, f.Key)
	}
	sort.Strings(keys)
	return keys
}

func testbedFiles(t testing.TB) []string {
	t.Helper()
	files, _ := filepath.Glob("../../../testbed/flags/*.json")
	evalFiles, _ := filepath.Glob("../../../testbed/evaluator/flags/*.json")
	files = append(files, evalFiles...)
	if len(files) == 0 {
		t.Fatal("testbed submodule missing (git submodule update --init testbed)")
	}
	sort.Strings(files)
	return files
}

func readFile(t testing.TB, f string) string {
	t.Helper()
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// outcome is what the provider ends up with for one resolution.
type outcome struct {
	Value    any
	Variant  string
	Reason   string
	Metadata model.Metadata
	Code     string
}

func (o outcome) String() string {
	return fmt.Sprintf("value=%#v variant=%q reason=%s code=%q metadata=%v", o.Value, o.Variant, o.Reason, o.Code, o.Metadata)
}

var kinds = []string{"bool", "string", "int", "float", "object"}

var defaults = map[string]any{
	"bool": true, "string": "code-default", "int": int64(-1), "float": -1.5, "object": map[string]any{"code": "default"},
}

// resolveJSON resolves with evaluator.JSON and applies what the in-process
// provider does with the result (go-sdk-contrib providers/flagd/pkg/service/
// in_process/service.go): the code default on errors, DISABLED and FALLBACK
// (reported as DEFAULT), and the error's text as the code (mapError).
func resolveJSON(p *pair, kind, key string, evalCtx map[string]any) outcome {
	ctx := context.Background()
	var (
		o   outcome
		err error
	)
	switch kind {
	case "bool":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.json.ResolveBooleanValue(ctx, "", key, evalCtx)
	case "string":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.json.ResolveStringValue(ctx, "", key, evalCtx)
	case "int":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.json.ResolveIntValue(ctx, "", key, evalCtx)
	case "float":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.json.ResolveFloatValue(ctx, "", key, evalCtx)
	case "object":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.json.ResolveObjectValue(ctx, "", key, evalCtx)
	}
	if err != nil {
		o.Code = err.Error()
	}
	return providerView(o, kind)
}

func resolveAdapter(p *pair, kind, key string, evalCtx map[string]any) outcome {
	ctx := context.Background()
	var (
		o   outcome
		err error
	)
	switch kind {
	case "bool":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.ad.ResolveBooleanValue(ctx, key, evalCtx)
	case "string":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.ad.ResolveStringValue(ctx, key, evalCtx)
	case "int":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.ad.ResolveIntValue(ctx, key, evalCtx)
	case "float":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.ad.ResolveFloatValue(ctx, key, evalCtx)
	case "object":
		o.Value, o.Variant, o.Reason, o.Metadata, err = p.ad.ResolveObjectValue(ctx, key, evalCtx)
	}
	var re *flagdevaluator.ResolutionError
	if errors.As(err, &re) {
		o.Code = re.ErrorCode()
	} else if err != nil {
		o.Code = "untyped: " + err.Error()
	}
	return providerView(o, kind)
}

// providerView applies what the in-process provider does with a resolution
// (go-sdk-contrib providers/flagd/pkg/service/in_process/service.go): the
// code default on errors, DISABLED and FALLBACK (reported as DEFAULT, no
// variant). It deliberately mirrors the provider, for both flagd/core and the
// evaluator, so the comparison is like for like; the evaluator itself reports
// FALLBACK.
func providerView(o outcome, kind string) outcome {
	switch {
	case o.Code != "":
		o.Value = defaults[kind]
	case o.Reason == model.DisabledReason:
		o.Value, o.Variant = defaults[kind], ""
	case o.Reason == model.FallbackReason:
		o.Value, o.Variant, o.Reason = defaults[kind], "", model.DefaultReason
	}
	return o
}

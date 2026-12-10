package conformance

import (
	"testing"

	flagdapi "github.com/open-feature/flagd/api"
	testkit "github.com/open-feature/flagd/api-testkit"

	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
)

// FlagEvaluator implements flagd-api's Evaluator: every method signature uses
// builtin and standard-library types only, so it satisfies the interface
// structurally and the wrapper module does not import flagd/api.
var _ flagdapi.Evaluator = (*flagdevaluator.FlagEvaluator)(nil)

// testkitExcludedTags are the testbed tags whose scenarios do not run, with
// the reason (the same list as tests/gherkin_tests.rs, the Java
// FlagdEvaluatorComplianceTest and flagd/core's own testkit run).
var testkitExcludedTags = map[string]string{
	"fractional-v1": "superseded fractional bucketing (v1); the core implements v3 (CBOR, flagd#2011)",
	"fractional-v2": "superseded fractional bucketing (v2); the core implements v3 (CBOR, flagd#2011)",
}

// TestFlagdAPITestkit runs flagd's api-testkit (the flagd testbed's evaluator
// features, github.com/open-feature/flagd/api-testkit) against FlagEvaluator,
// as flagd/core runs it against its own APIEvaluator.
func TestFlagdAPITestkit(t *testing.T) {
	tags := make([]string, 0, len(testkitExcludedTags))
	for tag := range testkitExcludedTags {
		tags = append(tags, tag)
	}
	modes := []struct {
		name string
		opts []flagdevaluator.Option
	}{
		{"compile-cache", []flagdevaluator.Option{flagdevaluator.WithCompileCache(true)}},
		{"stateful", []flagdevaluator.Option{flagdevaluator.WithCompileCache(false)}},
	}
	// The testbed's flag files contain flags that break the flagd schema on
	// purpose (operators with wrong arguments, a negative fractional weight)
	// to test errors at evaluation time; flagd/core loads them too.
	common := []flagdevaluator.Option{flagdevaluator.WithPermissiveValidation(), flagdevaluator.WithPoolMin(1), flagdevaluator.WithPoolMax(1)}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			// The testkit calls the factory once per scenario. Compiling the
			// WASM module dominates the cost of a new FlagEvaluator, and no
			// step changes the evaluator's state, so the scenarios share one
			// evaluator and the factory loads each scenario's flags into it.
			e, err := flagdevaluator.NewFlagEvaluator(append(common, mode.opts...)...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { e.Close() })
			testkit.Run(t, func(flagsJSON string) (testkit.Evaluator, error) {
				return e, e.SetFlags(flagsJSON)
			}, testkit.WithExcludedTags(tags...))
		})
	}
}

// Package conformance tests the flagd-api methods of
// github.com/open-feature/flagd-evaluator/go's FlagEvaluator: it runs flagd's
// api-testkit (github.com/open-feature/flagd/api-testkit) against them and
// compares them with flagd/core's evaluator.NewJSON, the evaluator the Go
// flagd provider uses today.
//
// It is a separate, test-only module so that flagd/core, flagd/api and the
// testkit never enter the requirements of the main
// github.com/open-feature/flagd-evaluator/go module.
// It is not released.
package conformance

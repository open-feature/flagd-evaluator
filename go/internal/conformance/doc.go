// Package conformance compares the flagd-api methods of
// github.com/open-feature/flagd-evaluator/go's FlagEvaluator with flagd/core's
// evaluator.NewJSON, the evaluator the Go flagd provider uses today.
//
// It is a separate, test-only module so that flagd/core never enters the
// requirements of the main github.com/open-feature/flagd-evaluator/go module.
// It is not released.
package conformance

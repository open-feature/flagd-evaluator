# Gherkin Test Suite for flagd-evaluator

This directory contains a Cucumber/Gherkin test suite that runs the official flagd testbed scenarios against the flagd-evaluator.

## Overview

The Gherkin tests (`gherkin_tests.rs`) run the scenarios of the `testbed` submodule
([open-feature/flagd-testbed](https://github.com/open-feature/flagd-testbed)) against the
evaluator. The submodule is required: a missing `testbed` fails the tests.

## Feature Files Tested

| Test | Feature files | Flags |
|------|---------------|-------|
| `run_evaluator_tests` | `testbed/evaluator/gherkin/*.feature` (the testbed's evaluator suite) | `testbed/evaluator/flags/testkit-flags.json` |
| `run_evaluation_tests` | `testbed/gherkin/evaluation.feature` | all of `testbed/flags/` except `selector*` (like flagd's `allFlags.json`) |
| `run_targeting_tests` | `testbed/gherkin/targeting.feature` | as above |
| `run_context_enrichment_tests` | `testbed/gherkin/contextEnrichment.feature` (`@in-process` scenarios) | as above, plus the launchpad's `context-value` |
| `run_metadata_tests` | `testbed/gherkin/metadata.feature` | as above, or the `selector` source |

## Failures

Each suite runs with `filter_run_and_exit` and `fail_on_skipped`: a failed step, a skipped step
(an unmatched step definition is reported as skipped) or a parsing error fails the test.

## Exclusions

Scenarios are excluded by tag only. `EXCLUDED_TAGS` in `gherkin_tests.rs` lists each excluded tag
with its reason:

- `@grace`, `@reconnect`, `@events`, `@caching`: provider lifecycle and RPC caching, not evaluation
- `@fractional-v1`, `@fractional-v2`: bucketing vectors of superseded fractional algorithms; the
  evaluator implements v3 (deterministic CBOR, flagd#2011), whose `@fractional-v3` vectors run
- `@deprecated` (`@no-default`): superseded by `@no-default-variant`, which expects the opposite

## Running the Tests

```bash
cargo test --test gherkin_tests                       # all suites
cargo test --test gherkin_tests run_targeting_tests   # one suite
```


# Gherkin Test Suite for flagd-evaluator

This directory contains a Cucumber/Gherkin test suite that runs the official flagd testbed scenarios against the flagd-evaluator.

## Overview

The Gherkin tests (`gherkin_tests.rs`) run the scenarios of the `testbed` submodule
([open-feature/flagd-testbed](https://github.com/open-feature/flagd-testbed)) against the
evaluator. The submodule is required: a missing `testbed` fails the tests.

## Feature Files Tested

| Test | Feature files | Flags |
|------|---------------|-------|
| `run_evaluator_tests` | `testbed/evaluator/gherkin/*.feature` (the testbed's evaluator suite) | `testbed/evaluator/flags/<name>-flags.json` for `<name>.feature` where the testbed has one, otherwise `testkit-flags.json` |
| `run_evaluation_tests` | `testbed/tck-extensions/evaluation.feature` | all of `testbed/flags/` except `selector*` (like flagd's `allFlags.json`), plus the launchpad's `context-value` |
| `run_targeting_tests` | `testbed/tck-extensions/targeting.feature` | as above |
| `run_fractional_tests` | `testbed/tck-extensions/fractional.feature` | as above |
| `run_context_enrichment_tests` | `testbed/tck-extensions/context-enrichment.feature` (`@in-process` scenarios) | as above |
| `run_metadata_tests` | `testbed/tck-extensions/metadata.feature` | as above, or the `selector` source |

The `tck-extensions/` features are flagd's extensions for the OpenFeature Provider TCK, written in
the TCK's step vocabulary (`a stable provider`, `a context with the following keys:`).

## Failures

Each suite runs with `filter_run_and_exit` and `fail_on_skipped`: a failed step, a skipped step
(an unmatched step definition is reported as skipped) or a parsing error fails the test.

## Exclusions

Scenarios are excluded by tag. `EXCLUDED_TAGS` in `gherkin_tests.rs` lists each excluded tag with
its reason:

- `@grace`, `@metadata-change`: provider lifecycle (connection loss, change events), not evaluation
- `@fractional-v1`, `@fractional-v2`: bucketing vectors of superseded fractional algorithms; the
  evaluator implements v3 (deterministic CBOR, flagd#2011), whose `@fractional-v3` vectors run

Known deviations are excluded by feature file and scenario name. `EXCLUDED_SCENARIOS` lists each
with its reason:

- `targeting.feature`, "Resolve with a non-finite computed number in metadata falls back to the
  default variant" (2 example runs): both examples divide JSON integers by zero, which datalogic-rs
  fails regardless of its `division_by_zero` setting, so the rule errors (ERROR/PARSE_ERROR) before
  `resolve` sees a non-finite number

## Running the Tests

```bash
cargo test --test gherkin_tests                       # all suites
cargo test --test gherkin_tests run_targeting_tests   # one suite
```


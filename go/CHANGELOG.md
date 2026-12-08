# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/go/v0.1.0...go/v0.2.0) (2026-12-08)


### ⚠ BREAKING CHANGES

* **core:** rules that relied on sem_ver, starts_with or ends_with returning false (or failing with PARSE_ERROR) for invalid input now get null. As a whole rule, null resolves the default variant with reason DEFAULT instead of a "false" variant or PARSE_ERROR.
* **core:** the non-spec operators upper, lower, trim, split, length, now and preserve are no longer available. sem_ver with a missing var returns false instead of an error. With duplicate context keys the first one wins.
* **fractional:** fractional bucket assignments change for effectively all users (re-bucketing), matching flagd#2011; update all flagd components together to keep assignments consistent across runtimes. Shorthand fractional rules no longer bucket a missing or empty targetingKey (previously treated as ""); they fall back to the default variant.

### Features

* **core:** datalogic-rs 5.9.0, host-held flag state with compile cache, smaller WASM ([#106](https://github.com/open-feature/flagd-evaluator/issues/106)) ([8446dde](https://github.com/open-feature/flagd-evaluator/commit/8446dde0be2be115f64bdccf5d2ac58ec1a3ebd4))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))


### Bug Fixes

* **core:** conform to the flagd spec and testbed v3.11.0, make Gherkin failures fail ([#122](https://github.com/open-feature/flagd-evaluator/issues/122)) ([8e91b98](https://github.com/open-feature/flagd-evaluator/commit/8e91b98e5d73553fe9f4c85e3d223a3785f431ef))
* **fractional:** hash a deterministic CBOR encoding of the bucketing input ([#97](https://github.com/open-feature/flagd-evaluator/issues/97)) ([0496fe2](https://github.com/open-feature/flagd-evaluator/commit/0496fe244b8f5892e41de5f83814a1f3b329d4e0))
* **go:** make TestP99LatencyStabilityConcurrent reliable in CI ([#12](https://github.com/open-feature/flagd-evaluator/issues/12)) ([44fdd89](https://github.com/open-feature/flagd-evaluator/commit/44fdd89aadff0e30efcd1ffedabe8ad01c506e60))
* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Performance Improvements

* filter context to required keys in the native Rust API ([#101](https://github.com/open-feature/flagd-evaluator/issues/101)) ([c9bd2a9](https://github.com/open-feature/flagd-evaluator/commit/c9bd2a9d2175b4264d62781a84fab85146e3ecd6))


### Miscellaneous

* **deps:** update go dependencies ([#87](https://github.com/open-feature/flagd-evaluator/issues/87)) ([459342f](https://github.com/open-feature/flagd-evaluator/commit/459342ff571e83c4e7b6438dc5c075c9c8f37c59))
* **deps:** update rust dependencies and rebuild wasm ([#86](https://github.com/open-feature/flagd-evaluator/issues/86)) ([5afdf14](https://github.com/open-feature/flagd-evaluator/commit/5afdf141aefbd26572f6802e8afac07ec9c4937a))


### Tests

* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))


### Build System

* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

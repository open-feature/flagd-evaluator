# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/python/v0.1.0...python/v0.2.0) (2026-12-08)


### ⚠ BREAKING CHANGES

* **python:** the Python package requires Python 3.10 or newer.
* **java:** the public WasmRuntime.createInstance() now returns run.endive.runtime.Instance instead of com.dylibso.chicory.runtime.Instance, and the transitive runtime dependencies move to the run.endive groupId.

### Features

* add YAML flag configuration loading with schema validation ([#7](https://github.com/open-feature/flagd-evaluator/issues/7)) ([79b52cd](https://github.com/open-feature/flagd-evaluator/commit/79b52cd364ec89a8d7bc5eb281bf87309cb7e676))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))
* **java:** migrate from Chicory to Endive 1.3.0 and refresh dependencies ([#90](https://github.com/open-feature/flagd-evaluator/issues/90)) ([34ca963](https://github.com/open-feature/flagd-evaluator/commit/34ca9633a195705d7eae234dacdaf7032bd8fa6c))


### Performance Improvements

* filter context to required keys in the native Rust API ([#101](https://github.com/open-feature/flagd-evaluator/issues/101)) ([c9bd2a9](https://github.com/open-feature/flagd-evaluator/commit/c9bd2a9d2175b4264d62781a84fab85146e3ecd6))
* **python:** filter context to required keys before conversion ([#98](https://github.com/open-feature/flagd-evaluator/issues/98)) ([fc71f61](https://github.com/open-feature/flagd-evaluator/commit/fc71f619615f7ece82fad129553ec043f5e36707))


### Miscellaneous

* **python:** drop Python 3.9 support ([#99](https://github.com/open-feature/flagd-evaluator/issues/99)) ([3b71eca](https://github.com/open-feature/flagd-evaluator/commit/3b71ecabda050d60ac027192ee2c509ea4075b92))
* repository hygiene (stale links, tracked artefacts, Java packaging scope) ([#120](https://github.com/open-feature/flagd-evaluator/issues/120)) ([9473125](https://github.com/open-feature/flagd-evaluator/commit/9473125affffb1358e1ed6c52a712cedbcce0ceb))
* safeguard all packages as pre-release ([#15](https://github.com/open-feature/flagd-evaluator/issues/15)) ([25c232d](https://github.com/open-feature/flagd-evaluator/commit/25c232dabed753a80a085f4f32de84a236d8e838))


### Tests

* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))

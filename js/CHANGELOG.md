# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/js/v0.1.0...js/v0.2.0) (2026-12-08)


### Features

* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))


### Bug Fixes

* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Miscellaneous

* **deps:** update dependency @types/node to v20.19.37 ([#32](https://github.com/open-feature/flagd-evaluator/issues/32)) ([27e22dd](https://github.com/open-feature/flagd-evaluator/commit/27e22ddb5dcb2cfc5c72039d8b741d3b2cccc71f))
* **deps:** update dependency @types/node to v20.19.41 ([#59](https://github.com/open-feature/flagd-evaluator/issues/59)) ([b63e7b7](https://github.com/open-feature/flagd-evaluator/commit/b63e7b7592302c969b3694be3e01e8abaa2e7465))
* **deps:** update dependency json-logic-engine to v4.0.6 ([#33](https://github.com/open-feature/flagd-evaluator/issues/33)) ([c0531b2](https://github.com/open-feature/flagd-evaluator/commit/c0531b26e1c0792bf6aab1a1ec2da0f75efff3ed))
* **js:** update dependencies ([#89](https://github.com/open-feature/flagd-evaluator/issues/89)) ([e6614f2](https://github.com/open-feature/flagd-evaluator/commit/e6614f2ccb758f1001d704303fa1bf4eaa628b72))
* safeguard all packages as pre-release ([#15](https://github.com/open-feature/flagd-evaluator/issues/15)) ([25c232d](https://github.com/open-feature/flagd-evaluator/commit/25c232dabed753a80a085f4f32de84a236d8e838))


### Tests

* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))


### Continuous Integration

* lint all targets and update setup-uv and the Node engine floor ([#115](https://github.com/open-feature/flagd-evaluator/issues/115)) ([1aebc63](https://github.com/open-feature/flagd-evaluator/commit/1aebc63f06e410b03808d6fc2b73301bc8f7e63c)), closes [#82](https://github.com/open-feature/flagd-evaluator/issues/82)


### Build System

* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

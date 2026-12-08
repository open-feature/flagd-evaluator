# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/dotnet/v0.1.0...dotnet/v0.2.0) (2026-12-08)


### Features

* add YAML flag configuration loading with schema validation ([#7](https://github.com/open-feature/flagd-evaluator/issues/7)) ([79b52cd](https://github.com/open-feature/flagd-evaluator/commit/79b52cd364ec89a8d7bc5eb281bf87309cb7e676))
* **dotnet:** opt-in compile cache with host-held flag state ([#119](https://github.com/open-feature/flagd-evaluator/issues/119)) ([2b375fa](https://github.com/open-feature/flagd-evaluator/commit/2b375fa69e390c309bd202f01a8a000a5d9f4877))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))


### Bug Fixes

* **release:** bump the .NET version, publish only the Java library jar, drop the stale changelog section ([#121](https://github.com/open-feature/flagd-evaluator/issues/121)) ([3ef0dcd](https://github.com/open-feature/flagd-evaluator/commit/3ef0dcd94cbf9e157be72131923d7fd909facb63))
* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Miscellaneous

* **deps:** update dependency benchmarkdotnet to 0.15.8 ([#38](https://github.com/open-feature/flagd-evaluator/issues/38)) ([4b22135](https://github.com/open-feature/flagd-evaluator/commit/4b221356f604e2795018fd65cb64f4b33a28bf03))
* **deps:** update dependency jsonlogic to 5.5.0 ([#40](https://github.com/open-feature/flagd-evaluator/issues/40)) ([41c5227](https://github.com/open-feature/flagd-evaluator/commit/41c5227646c36418097f6bfba6cb9ea4897ab085))
* **deps:** update dependency microsoft.net.test.sdk to 17.14.1 ([#41](https://github.com/open-feature/flagd-evaluator/issues/41)) ([17f30eb](https://github.com/open-feature/flagd-evaluator/commit/17f30eb64f86bc30a8540eed41a513b79c0a1b11))
* **dotnet:** update wasmtime to 50.0.1 and dependencies ([#88](https://github.com/open-feature/flagd-evaluator/issues/88)) ([cb14f10](https://github.com/open-feature/flagd-evaluator/commit/cb14f1055c4b888233b54faa3511e11fd5b09d10))
* safeguard all packages as pre-release ([#15](https://github.com/open-feature/flagd-evaluator/issues/15)) ([25c232d](https://github.com/open-feature/flagd-evaluator/commit/25c232dabed753a80a085f4f32de84a236d8e838))


### Tests

* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))


### Build System

* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

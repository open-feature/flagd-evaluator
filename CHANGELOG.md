# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/core/v0.1.0...core/v0.2.0) (2026-12-08)


### ⚠ BREAKING CHANGES

* **core:** rules that relied on sem_ver, starts_with or ends_with returning false (or failing with PARSE_ERROR) for invalid input now get null. As a whole rule, null resolves the default variant with reason DEFAULT instead of a "false" variant or PARSE_ERROR.
* **java:** new runtime dependencies (Endive Redline runners, jffi and its native library) and a much larger jar (about 30 MB more). On Java 24+ the JVM warns about restricted native access unless --enable-native-access=ALL-UNNAMED is set.
* **core:** the non-spec operators upper, lower, trim, split, length, now and preserve are no longer available. sem_ver with a missing var returns false instead of an error. With duplicate context keys the first one wins.
* **fractional:** fractional bucket assignments change for effectively all users (re-bucketing), matching flagd#2011; update all flagd components together to keep assignments consistent across runtimes. Shorthand fractional rules no longer bucket a missing or empty targetingKey (previously treated as ""); they fall back to the default variant.
* **python:** the Python package requires Python 3.10 or newer.
* **java:** the public WasmRuntime.createInstance() now returns run.endive.runtime.Instance instead of com.dylibso.chicory.runtime.Instance, and the transitive runtime dependencies move to the run.endive groupId.

### Features

* add YAML flag configuration loading with schema validation ([#7](https://github.com/open-feature/flagd-evaluator/issues/7)) ([79b52cd](https://github.com/open-feature/flagd-evaluator/commit/79b52cd364ec89a8d7bc5eb281bf87309cb7e676))
* **core:** datalogic-rs 5.9.0, host-held flag state with compile cache, smaller WASM ([#106](https://github.com/open-feature/flagd-evaluator/issues/106)) ([8446dde](https://github.com/open-feature/flagd-evaluator/commit/8446dde0be2be115f64bdccf5d2ac58ec1a3ebd4))
* **dotnet:** opt-in compile cache with host-held flag state ([#119](https://github.com/open-feature/flagd-evaluator/issues/119)) ([2b375fa](https://github.com/open-feature/flagd-evaluator/commit/2b375fa69e390c309bd202f01a8a000a5d9f4877))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))
* **fractional:** replace float bucketing with high-resolution integer arithmetic ([#18](https://github.com/open-feature/flagd-evaluator/issues/18)) ([67fff15](https://github.com/open-feature/flagd-evaluator/commit/67fff159c309cbd8532f8f58283475cbf87c5c32)), closes [#17](https://github.com/open-feature/flagd-evaluator/issues/17)
* **fractional:** support nested JSON Logic expressions as bucket variant names ([#31](https://github.com/open-feature/flagd-evaluator/issues/31)) ([3263743](https://github.com/open-feature/flagd-evaluator/commit/32637437e33ff5aee63222b55749e192cadda52c))
* **java:** add the opt-in compile cache ([#128](https://github.com/open-feature/flagd-evaluator/issues/128)) ([7c4b910](https://github.com/open-feature/flagd-evaluator/commit/7c4b910d4efccdd92488a7c8959c54e0e73319df))
* **java:** implement flagd-api Evaluator interface in FlagEvaluator ([#5](https://github.com/open-feature/flagd-evaluator/issues/5)) ([63b7879](https://github.com/open-feature/flagd-evaluator/commit/63b7879ad8288093ad4c29c5d88b1428204b2c02))
* **java:** migrate from Chicory to Endive 1.3.0 and refresh dependencies ([#90](https://github.com/open-feature/flagd-evaluator/issues/90)) ([34ca963](https://github.com/open-feature/flagd-evaluator/commit/34ca9633a195705d7eae234dacdaf7032bd8fa6c))
* **java:** run the evaluator on Endive Redline native code ([#112](https://github.com/open-feature/flagd-evaluator/issues/112)) ([488c255](https://github.com/open-feature/flagd-evaluator/commit/488c255eeb7a98e0c91ec476c9c55206e37e4c44))


### Bug Fixes

* **core:** add resource limits and harden production WASM safety ([#26](https://github.com/open-feature/flagd-evaluator/issues/26)) ([b141bd1](https://github.com/open-feature/flagd-evaluator/commit/b141bd1c838ea6b4ce050ac91705adc00b67958f))
* **core:** conform to the flagd spec and testbed v3.11.0, make Gherkin failures fail ([#122](https://github.com/open-feature/flagd-evaluator/issues/122)) ([8e91b98](https://github.com/open-feature/flagd-evaluator/commit/8e91b98e5d73553fe9f4c85e3d223a3785f431ef))
* **deps:** update chicory.version to v1.7.5 ([#51](https://github.com/open-feature/flagd-evaluator/issues/51)) ([0ba5fd1](https://github.com/open-feature/flagd-evaluator/commit/0ba5fd1f710067e6331643fd80b2e3fdc95bdf97))
* **deps:** update dependency dev.openfeature:sdk to v1.20.2 ([#53](https://github.com/open-feature/flagd-evaluator/issues/53)) ([f274edc](https://github.com/open-feature/flagd-evaluator/commit/f274edc4f37234d053233ccd979f99f9294b04ac))
* **deps:** update rust crate getrandom to 0.4 ([#54](https://github.com/open-feature/flagd-evaluator/issues/54)) ([a109f37](https://github.com/open-feature/flagd-evaluator/commit/a109f374f41660c5f8149f88aa33f1a638fda994))
* **fractional:** hash a deterministic CBOR encoding of the bucketing input ([#97](https://github.com/open-feature/flagd-evaluator/issues/97)) ([0496fe2](https://github.com/open-feature/flagd-evaluator/commit/0496fe244b8f5892e41de5f83814a1f3b329d4e0))
* **go:** make TestP99LatencyStabilityConcurrent reliable in CI ([#12](https://github.com/open-feature/flagd-evaluator/issues/12)) ([44fdd89](https://github.com/open-feature/flagd-evaluator/commit/44fdd89aadff0e30efcd1ffedabe8ad01c506e60))
* **release:** bump the .NET version, publish only the Java library jar, drop the stale changelog section ([#121](https://github.com/open-feature/flagd-evaluator/issues/121)) ([3ef0dcd](https://github.com/open-feature/flagd-evaluator/commit/3ef0dcd94cbf9e157be72131923d7fd909facb63))
* **release:** name components and tags after the package directory ([#129](https://github.com/open-feature/flagd-evaluator/issues/129)) ([68c8a3b](https://github.com/open-feature/flagd-evaluator/commit/68c8a3bfb53c2c69704cf08510b037e675c7190f))
* **release:** start the changelog at the move to open-feature and harden the WASM staleness check ([#118](https://github.com/open-feature/flagd-evaluator/issues/118)) ([1509dd8](https://github.com/open-feature/flagd-evaluator/commit/1509dd8b7dd580ad28a4903d2b8b2171799809f4))
* **release:** tag the Go module as go/vX.Y.Z ([#127](https://github.com/open-feature/flagd-evaluator/issues/127)) ([520ef2f](https://github.com/open-feature/flagd-evaluator/commit/520ef2f9efac980109eab8a5c91470533dcd1f99))
* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Performance Improvements

* filter context to required keys in the native Rust API ([#101](https://github.com/open-feature/flagd-evaluator/issues/101)) ([c9bd2a9](https://github.com/open-feature/flagd-evaluator/commit/c9bd2a9d2175b4264d62781a84fab85146e3ecd6))
* **python:** filter context to required keys before conversion ([#98](https://github.com/open-feature/flagd-evaluator/issues/98)) ([fc71f61](https://github.com/open-feature/flagd-evaluator/commit/fc71f619615f7ece82fad129553ec043f5e36707))


### Documentation

* align copilot-instructions with CLAUDE.md ([#4](https://github.com/open-feature/flagd-evaluator/issues/4)) ([47209a7](https://github.com/open-feature/flagd-evaluator/commit/47209a78d3f99707235bca21f34dfdbf9a862e22))
* clarify starts_with/ends_with are datalogic-rs built-ins, not custom operators ([#11](https://github.com/open-feature/flagd-evaluator/issues/11)) ([e6e6624](https://github.com/open-feature/flagd-evaluator/commit/e6e662479f4d7c02579a8a7ec6b213817c28976a))


### Miscellaneous

* **deps:** update actions/cache action to v5 ([#57](https://github.com/open-feature/flagd-evaluator/issues/57)) ([f1bba04](https://github.com/open-feature/flagd-evaluator/commit/f1bba04c2268c9a91ab233966e736d476cf77c77))
* **deps:** update actions/cache action to v6 ([#103](https://github.com/open-feature/flagd-evaluator/issues/103)) ([48d9fec](https://github.com/open-feature/flagd-evaluator/commit/48d9fec56bb162cece212a1644cd1d3c604f9e74))
* **deps:** update actions/checkout action to v6 ([#58](https://github.com/open-feature/flagd-evaluator/issues/58)) ([3c1419d](https://github.com/open-feature/flagd-evaluator/commit/3c1419db24235991f1fdc29c89723e27a82d7beb))
* **deps:** update actions/checkout action to v7 ([#104](https://github.com/open-feature/flagd-evaluator/issues/104)) ([298db62](https://github.com/open-feature/flagd-evaluator/commit/298db621a0f08bf538cc9749747386216e90edf8))
* **deps:** update actions/setup-dotnet action to v6 ([#105](https://github.com/open-feature/flagd-evaluator/issues/105)) ([d12af22](https://github.com/open-feature/flagd-evaluator/commit/d12af22159e61c5d810947ce3987ba909ce9fdbb))
* **deps:** update actions/setup-go action to v7 ([#107](https://github.com/open-feature/flagd-evaluator/issues/107)) ([30887d7](https://github.com/open-feature/flagd-evaluator/commit/30887d78b31ef63b1bd1b2bd77a76964b6271ee0))
* **deps:** update actions/setup-java action to v6 ([#108](https://github.com/open-feature/flagd-evaluator/issues/108)) ([464ee8f](https://github.com/open-feature/flagd-evaluator/commit/464ee8fcd01c955c677ac8f8b18f5c6bb03e6ec9))
* **deps:** update actions/setup-node action to v7 ([#109](https://github.com/open-feature/flagd-evaluator/issues/109)) ([e6fb260](https://github.com/open-feature/flagd-evaluator/commit/e6fb2605df34891d58cafc1057b80045ed707eb2))
* **deps:** update actions/setup-python action to v7 ([#110](https://github.com/open-feature/flagd-evaluator/issues/110)) ([84b3d91](https://github.com/open-feature/flagd-evaluator/commit/84b3d9152e415434d86658dffc93086f9b4989fc))
* **deps:** update dependency @types/node to v20.19.37 ([#32](https://github.com/open-feature/flagd-evaluator/issues/32)) ([27e22dd](https://github.com/open-feature/flagd-evaluator/commit/27e22ddb5dcb2cfc5c72039d8b741d3b2cccc71f))
* **deps:** update dependency @types/node to v20.19.41 ([#59](https://github.com/open-feature/flagd-evaluator/issues/59)) ([b63e7b7](https://github.com/open-feature/flagd-evaluator/commit/b63e7b7592302c969b3694be3e01e8abaa2e7465))
* **deps:** update dependency benchmarkdotnet to 0.15.8 ([#38](https://github.com/open-feature/flagd-evaluator/issues/38)) ([4b22135](https://github.com/open-feature/flagd-evaluator/commit/4b221356f604e2795018fd65cb64f4b33a28bf03))
* **deps:** update dependency json-logic-engine to v4.0.6 ([#33](https://github.com/open-feature/flagd-evaluator/issues/33)) ([c0531b2](https://github.com/open-feature/flagd-evaluator/commit/c0531b26e1c0792bf6aab1a1ec2da0f75efff3ed))
* **deps:** update dependency jsonlogic to 5.5.0 ([#40](https://github.com/open-feature/flagd-evaluator/issues/40)) ([41c5227](https://github.com/open-feature/flagd-evaluator/commit/41c5227646c36418097f6bfba6cb9ea4897ab085))
* **deps:** update dependency maven to v3.10.2 ([#92](https://github.com/open-feature/flagd-evaluator/issues/92)) ([4d8debf](https://github.com/open-feature/flagd-evaluator/commit/4d8debf927dead429aded4f16a1df2b67ea4f17a))
* **deps:** update dependency maven to v3.9.14 ([#35](https://github.com/open-feature/flagd-evaluator/issues/35)) ([3ab86ee](https://github.com/open-feature/flagd-evaluator/commit/3ab86eebaa22bee23cdf9d45a4eefa7a1c4dc004))
* **deps:** update dependency maven to v3.9.16 ([#60](https://github.com/open-feature/flagd-evaluator/issues/60)) ([8553f78](https://github.com/open-feature/flagd-evaluator/commit/8553f78705ff894f9fa0e4f7fbd8cb4018686429))
* **deps:** update dependency microsoft.net.test.sdk to 17.14.1 ([#41](https://github.com/open-feature/flagd-evaluator/issues/41)) ([17f30eb](https://github.com/open-feature/flagd-evaluator/commit/17f30eb64f86bc30a8540eed41a513b79c0a1b11))
* **deps:** update dependency org.apache.maven.plugins:maven-compiler-plugin to v3.15.0 ([#42](https://github.com/open-feature/flagd-evaluator/issues/42)) ([92f536a](https://github.com/open-feature/flagd-evaluator/commit/92f536af48e84a733aa4e90131587ffe4ca4c109))
* **deps:** update dependency org.apache.maven.plugins:maven-resources-plugin to v3.5.0 ([#43](https://github.com/open-feature/flagd-evaluator/issues/43)) ([aa9b7be](https://github.com/open-feature/flagd-evaluator/commit/aa9b7be989a5b749fade259dd25b38850a4ca3bc))
* **deps:** update dependency org.apache.maven.plugins:maven-shade-plugin to v3.6.2 ([#47](https://github.com/open-feature/flagd-evaluator/issues/47)) ([f10a84f](https://github.com/open-feature/flagd-evaluator/commit/f10a84ffff5c6615e11b5f5ee3d7a7673667ff28))
* **deps:** update dependency org.apache.maven.plugins:maven-surefire-plugin to v3.5.5 ([#36](https://github.com/open-feature/flagd-evaluator/issues/36)) ([0c6e8f7](https://github.com/open-feature/flagd-evaluator/commit/0c6e8f7b51e34cedf400976eb736479e8c997350))
* **deps:** update dependency org.assertj:assertj-core to v3.27.7 ([#37](https://github.com/open-feature/flagd-evaluator/issues/37)) ([76ff945](https://github.com/open-feature/flagd-evaluator/commit/76ff94524550cd25f74cf6b6272bf326d556edbc))
* **deps:** update dependency org.codehaus.mojo:exec-maven-plugin to v3.6.3 ([#48](https://github.com/open-feature/flagd-evaluator/issues/48)) ([21c43d9](https://github.com/open-feature/flagd-evaluator/commit/21c43d9b462afcfb00552630ad9bdbc50a989cc6))
* **deps:** update dependency org.junit.jupiter:junit-jupiter to v5.14.3 ([#49](https://github.com/open-feature/flagd-evaluator/issues/49)) ([4603fb4](https://github.com/open-feature/flagd-evaluator/commit/4603fb462c1360245716df19cf1ab3df1d66bdeb))
* **deps:** update go dependencies ([#87](https://github.com/open-feature/flagd-evaluator/issues/87)) ([459342f](https://github.com/open-feature/flagd-evaluator/commit/459342ff571e83c4e7b6438dc5c075c9c8f37c59))
* **deps:** update rust crate criterion to 0.8 ([#50](https://github.com/open-feature/flagd-evaluator/issues/50)) ([b31f77f](https://github.com/open-feature/flagd-evaluator/commit/b31f77fc615b37906c1b5928db60bab60295f1b5))
* **deps:** update rust crate wasm-bindgen-test to v0.3.65 ([#45](https://github.com/open-feature/flagd-evaluator/issues/45)) ([8c912f1](https://github.com/open-feature/flagd-evaluator/commit/8c912f12b0d1812819412f20a60b0ab0a9346d7d))
* **deps:** update rust dependencies and rebuild wasm ([#86](https://github.com/open-feature/flagd-evaluator/issues/86)) ([5afdf14](https://github.com/open-feature/flagd-evaluator/commit/5afdf141aefbd26572f6802e8afac07ec9c4937a))
* **dotnet:** update wasmtime to 50.0.1 and dependencies ([#88](https://github.com/open-feature/flagd-evaluator/issues/88)) ([cb14f10](https://github.com/open-feature/flagd-evaluator/commit/cb14f1055c4b888233b54faa3511e11fd5b09d10))
* **js:** update dependencies ([#89](https://github.com/open-feature/flagd-evaluator/issues/89)) ([e6614f2](https://github.com/open-feature/flagd-evaluator/commit/e6614f2ccb758f1001d704303fa1bf4eaa628b72))
* **python:** drop Python 3.9 support ([#99](https://github.com/open-feature/flagd-evaluator/issues/99)) ([3b71eca](https://github.com/open-feature/flagd-evaluator/commit/3b71ecabda050d60ac027192ee2c509ea4075b92))
* **renovate:** group minor and patch updates per ecosystem ([#113](https://github.com/open-feature/flagd-evaluator/issues/113)) ([7c4ceb0](https://github.com/open-feature/flagd-evaluator/commit/7c4ceb0a4749c77bcbdbcae72530c7cad9e69d43)), closes [#85](https://github.com/open-feature/flagd-evaluator/issues/85)
* **renovate:** never bump the requires-python range ([#117](https://github.com/open-feature/flagd-evaluator/issues/117)) ([c97d22d](https://github.com/open-feature/flagd-evaluator/commit/c97d22d1a73dfd4d4abf3e7e62abaf7aaf17ce06))
* replace remaining Chicory references with Endive ([#114](https://github.com/open-feature/flagd-evaluator/issues/114)) ([c789265](https://github.com/open-feature/flagd-evaluator/commit/c789265a73d4edc9e92275e2e68c0e32f192159e)), closes [#81](https://github.com/open-feature/flagd-evaluator/issues/81)
* repository hygiene (stale links, tracked artefacts, Java packaging scope) ([#120](https://github.com/open-feature/flagd-evaluator/issues/120)) ([9473125](https://github.com/open-feature/flagd-evaluator/commit/9473125affffb1358e1ed6c52a712cedbcce0ceb))
* safeguard all packages as pre-release ([#15](https://github.com/open-feature/flagd-evaluator/issues/15)) ([25c232d](https://github.com/open-feature/flagd-evaluator/commit/25c232dabed753a80a085f4f32de84a236d8e838))
* use the OpenFeature community Renovate preset ([#111](https://github.com/open-feature/flagd-evaluator/issues/111)) ([f39cd59](https://github.com/open-feature/flagd-evaluator/commit/f39cd596a269f02b1af024fdbdb55a1f16cb48a4))


### Tests

* **bench:** add the Go compile-cache row to the unified harness ([#126](https://github.com/open-feature/flagd-evaluator/issues/126)) ([8931822](https://github.com/open-feature/flagd-evaluator/commit/8931822cb462da089942ef70a79403a2d78745d6))
* **java:** adopt flagd-api-testkit compliance suite ([#62](https://github.com/open-feature/flagd-evaluator/issues/62)) ([d331b13](https://github.com/open-feature/flagd-evaluator/commit/d331b1344a12cb4f5fddc05e16cf6bdd72091c2c))
* **java:** run the full flagd-api-testkit suite now that the core conforms ([#124](https://github.com/open-feature/flagd-evaluator/issues/124)) ([18f823c](https://github.com/open-feature/flagd-evaluator/commit/18f823c54fcb2e3111e5d602434fdecc08ecce2d))
* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))


### Continuous Integration

* add required CI gate job for branch protection ([#6](https://github.com/open-feature/flagd-evaluator/issues/6)) ([4e2034a](https://github.com/open-feature/flagd-evaluator/commit/4e2034a090cba20edfa864991300a63a61e089ab))
* lint all targets and update setup-uv and the Node engine floor ([#115](https://github.com/open-feature/flagd-evaluator/issues/115)) ([1aebc63](https://github.com/open-feature/flagd-evaluator/commit/1aebc63f06e410b03808d6fc2b73301bc8f7e63c)), closes [#82](https://github.com/open-feature/flagd-evaluator/issues/82)
* replace pull_request_target with pull_request ([#116](https://github.com/open-feature/flagd-evaluator/issues/116)) ([746715f](https://github.com/open-feature/flagd-evaluator/commit/746715f1e97534b0af05fe0eceeee3afcbfd931a)), closes [#74](https://github.com/open-feature/flagd-evaluator/issues/74)
* use shared PR title lint and component owners workflows ([7545c75](https://github.com/open-feature/flagd-evaluator/commit/7545c75fb7bec4a2294b5392acef5f926347e137))


### Build System

* pin the Rust toolchain to 1.100.1 ([#125](https://github.com/open-feature/flagd-evaluator/issues/125)) ([7a40630](https://github.com/open-feature/flagd-evaluator/commit/7a40630fac4f4765574746f0ed06168b9a9aa1de))
* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

## Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

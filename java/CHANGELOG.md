# Changelog

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/java/v0.1.0-SNAPSHOT...java/v0.2.0) (2026-12-08)


### ⚠ BREAKING CHANGES

* **java:** new runtime dependencies (Endive Redline runners, jffi and its native library) and a much larger jar (about 30 MB more). On Java 24+ the JVM warns about restricted native access unless --enable-native-access=ALL-UNNAMED is set.
* **java:** the public WasmRuntime.createInstance() now returns run.endive.runtime.Instance instead of com.dylibso.chicory.runtime.Instance, and the transitive runtime dependencies move to the run.endive groupId.

### Features

* add YAML flag configuration loading with schema validation ([#7](https://github.com/open-feature/flagd-evaluator/issues/7)) ([79b52cd](https://github.com/open-feature/flagd-evaluator/commit/79b52cd364ec89a8d7bc5eb281bf87309cb7e676))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))
* **java:** add the opt-in compile cache ([#128](https://github.com/open-feature/flagd-evaluator/issues/128)) ([7c4b910](https://github.com/open-feature/flagd-evaluator/commit/7c4b910d4efccdd92488a7c8959c54e0e73319df))
* **java:** implement flagd-api Evaluator interface in FlagEvaluator ([#5](https://github.com/open-feature/flagd-evaluator/issues/5)) ([63b7879](https://github.com/open-feature/flagd-evaluator/commit/63b7879ad8288093ad4c29c5d88b1428204b2c02))
* **java:** migrate from Chicory to Endive 1.3.0 and refresh dependencies ([#90](https://github.com/open-feature/flagd-evaluator/issues/90)) ([34ca963](https://github.com/open-feature/flagd-evaluator/commit/34ca9633a195705d7eae234dacdaf7032bd8fa6c))
* **java:** run the evaluator on Endive Redline native code ([#112](https://github.com/open-feature/flagd-evaluator/issues/112)) ([488c255](https://github.com/open-feature/flagd-evaluator/commit/488c255eeb7a98e0c91ec476c9c55206e37e4c44))


### Bug Fixes

* **deps:** update chicory.version to v1.7.5 ([#51](https://github.com/open-feature/flagd-evaluator/issues/51)) ([0ba5fd1](https://github.com/open-feature/flagd-evaluator/commit/0ba5fd1f710067e6331643fd80b2e3fdc95bdf97))
* **deps:** update dependency dev.openfeature:sdk to v1.20.2 ([#53](https://github.com/open-feature/flagd-evaluator/issues/53)) ([f274edc](https://github.com/open-feature/flagd-evaluator/commit/f274edc4f37234d053233ccd979f99f9294b04ac))
* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Miscellaneous

* **deps:** update dependency maven to v3.10.2 ([#92](https://github.com/open-feature/flagd-evaluator/issues/92)) ([4d8debf](https://github.com/open-feature/flagd-evaluator/commit/4d8debf927dead429aded4f16a1df2b67ea4f17a))
* **deps:** update dependency maven to v3.9.14 ([#35](https://github.com/open-feature/flagd-evaluator/issues/35)) ([3ab86ee](https://github.com/open-feature/flagd-evaluator/commit/3ab86eebaa22bee23cdf9d45a4eefa7a1c4dc004))
* **deps:** update dependency maven to v3.9.16 ([#60](https://github.com/open-feature/flagd-evaluator/issues/60)) ([8553f78](https://github.com/open-feature/flagd-evaluator/commit/8553f78705ff894f9fa0e4f7fbd8cb4018686429))
* **deps:** update dependency org.apache.maven.plugins:maven-compiler-plugin to v3.15.0 ([#42](https://github.com/open-feature/flagd-evaluator/issues/42)) ([92f536a](https://github.com/open-feature/flagd-evaluator/commit/92f536af48e84a733aa4e90131587ffe4ca4c109))
* **deps:** update dependency org.apache.maven.plugins:maven-resources-plugin to v3.5.0 ([#43](https://github.com/open-feature/flagd-evaluator/issues/43)) ([aa9b7be](https://github.com/open-feature/flagd-evaluator/commit/aa9b7be989a5b749fade259dd25b38850a4ca3bc))
* **deps:** update dependency org.apache.maven.plugins:maven-shade-plugin to v3.6.2 ([#47](https://github.com/open-feature/flagd-evaluator/issues/47)) ([f10a84f](https://github.com/open-feature/flagd-evaluator/commit/f10a84ffff5c6615e11b5f5ee3d7a7673667ff28))
* **deps:** update dependency org.apache.maven.plugins:maven-surefire-plugin to v3.5.5 ([#36](https://github.com/open-feature/flagd-evaluator/issues/36)) ([0c6e8f7](https://github.com/open-feature/flagd-evaluator/commit/0c6e8f7b51e34cedf400976eb736479e8c997350))
* **deps:** update dependency org.assertj:assertj-core to v3.27.7 ([#37](https://github.com/open-feature/flagd-evaluator/issues/37)) ([76ff945](https://github.com/open-feature/flagd-evaluator/commit/76ff94524550cd25f74cf6b6272bf326d556edbc))
* **deps:** update dependency org.codehaus.mojo:exec-maven-plugin to v3.6.3 ([#48](https://github.com/open-feature/flagd-evaluator/issues/48)) ([21c43d9](https://github.com/open-feature/flagd-evaluator/commit/21c43d9b462afcfb00552630ad9bdbc50a989cc6))
* **deps:** update dependency org.junit.jupiter:junit-jupiter to v5.14.3 ([#49](https://github.com/open-feature/flagd-evaluator/issues/49)) ([4603fb4](https://github.com/open-feature/flagd-evaluator/commit/4603fb462c1360245716df19cf1ab3df1d66bdeb))
* replace remaining Chicory references with Endive ([#114](https://github.com/open-feature/flagd-evaluator/issues/114)) ([c789265](https://github.com/open-feature/flagd-evaluator/commit/c789265a73d4edc9e92275e2e68c0e32f192159e)), closes [#81](https://github.com/open-feature/flagd-evaluator/issues/81)
* repository hygiene (stale links, tracked artefacts, Java packaging scope) ([#120](https://github.com/open-feature/flagd-evaluator/issues/120)) ([9473125](https://github.com/open-feature/flagd-evaluator/commit/9473125affffb1358e1ed6c52a712cedbcce0ceb))


### Tests

* **java:** adopt flagd-api-testkit compliance suite ([#62](https://github.com/open-feature/flagd-evaluator/issues/62)) ([d331b13](https://github.com/open-feature/flagd-evaluator/commit/d331b1344a12cb4f5fddc05e16cf6bdd72091c2c))
* **java:** run the full flagd-api-testkit suite now that the core conforms ([#124](https://github.com/open-feature/flagd-evaluator/issues/124)) ([18f823c](https://github.com/open-feature/flagd-evaluator/commit/18f823c54fcb2e3111e5d602434fdecc08ecce2d))
* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))


### Build System

* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

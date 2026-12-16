# Changelog

## [0.4.0](https://github.com/open-feature/flagd-evaluator/compare/go/v0.3.0...go/v0.4.0) (2026-12-16)


### ⚠ BREAKING CHANGES

* the load response has a new per-flag field, requiredContextKeysOf, that hosts must resolve (all wrappers do); UpdateStateResponse::required_context_keys holds Arc<[String]> lists instead of Vec<String>.
* **core:** the payload of a rule that datalogic's to_json printed differently (folded constants, {"var":["x"]} as {"var":"x"}) changes, and with it its hash: hosts recompile those flags once after upgrading.
* the validator module no longer exports validate_flags_since. Strict reports the core's errors (limits, parse, $ref) before schema errors again, as before #361.
* the evaluator module no longer validates and no longer exports set_validation_mode or validate_flags; hosts validate with flagd_validator.wasm.
* **core:** the native evaluate_* methods take &Value instead of Value, and evaluate_flag_ref is removed (use evaluate_flag).

### Features

* **go:** precompile command and guide for the WASM modules ([#368](https://github.com/open-feature/flagd-evaluator/issues/368)) ([#370](https://github.com/open-feature/flagd-evaluator/issues/370)) ([cf19dc6](https://github.com/open-feature/flagd-evaluator/commit/cf19dc69cf147271e15150e4b2e1811f4f171dfa))
* validation mode Off, and background validation for Permissive ([#341](https://github.com/open-feature/flagd-evaluator/issues/341)) ([#349](https://github.com/open-feature/flagd-evaluator/issues/349)) ([dcdce64](https://github.com/open-feature/flagd-evaluator/commit/dcdce642b846e340981b80d50eba704c03e1178b))


### Bug Fixes

* **core:** reject invalid rules in the unary shorthand, document the native stack ([#316](https://github.com/open-feature/flagd-evaluator/issues/316), [#313](https://github.com/open-feature/flagd-evaluator/issues/313)) ([#351](https://github.com/open-feature/flagd-evaluator/issues/351)) ([d13773a](https://github.com/open-feature/flagd-evaluator/commit/d13773a6abf8a6ef96678efd5b25928763f08fd9))
* **schema:** check rules inside literal arrays in strict mode ([#358](https://github.com/open-feature/flagd-evaluator/issues/358)) ([14a1fa9](https://github.com/open-feature/flagd-evaluator/commit/14a1fa9b23d82c8fe31e4d98fdd99cbc2cc4df74))


### Performance Improvements

* **core,go,java,dotnet:** share compiled rules in the compile cache, byte budget ([#344](https://github.com/open-feature/flagd-evaluator/issues/344)) ([#346](https://github.com/open-feature/flagd-evaluator/issues/346)) ([a337784](https://github.com/open-feature/flagd-evaluator/commit/a33778454b40d6226c58dbd45b81df86d080c9c0))
* **core,go,js,python:** incremental stateful update_state ([#330](https://github.com/open-feature/flagd-evaluator/issues/330)) ([#332](https://github.com/open-feature/flagd-evaluator/issues/332)) ([186ebcf](https://github.com/open-feature/flagd-evaluator/commit/186ebcfb070905644b0bab6831b7351d1444ae48))
* **core,go:** incremental prepare, so a sync re-prepares only changed flags ([#274](https://github.com/open-feature/flagd-evaluator/issues/274)) ([#328](https://github.com/open-feature/flagd-evaluator/issues/328)) ([0d49f38](https://github.com/open-feature/flagd-evaluator/commit/0d49f38a1cabb079e32353a56ba86995fc217c43))
* **core:** borrow the native evaluation context and view it in the arena ([#337](https://github.com/open-feature/flagd-evaluator/issues/337)) ([0038d0f](https://github.com/open-feature/flagd-evaluator/commit/0038d0f11d304c01a0099bff9de84578db42fdc0))
* **core:** prepare payloads carry the parsed rule text, no to_json + reparse ([#365](https://github.com/open-feature/flagd-evaluator/issues/365)) ([#366](https://github.com/open-feature/flagd-evaluator/issues/366)) ([aef6261](https://github.com/open-feature/flagd-evaluator/commit/aef6261510b4a384f7901cc82a0e1b04ac73a2e2))
* **core:** sorted lookups in wide evaluation contexts ([#357](https://github.com/open-feature/flagd-evaluator/issues/357)) ([#364](https://github.com/open-feature/flagd-evaluator/issues/364)) ([2b70229](https://github.com/open-feature/flagd-evaluator/commit/2b70229377c0d77c1f7d57ac42985fecf2bd99a0))
* **core:** validate large targeting rules in a fraction of the time ([#350](https://github.com/open-feature/flagd-evaluator/issues/350)) ([69b669c](https://github.com/open-feature/flagd-evaluator/commit/69b669c4e68a41a8c11d98433267785d31c00ca3))
* **go:** lazy loader reservation for prepares with reuse tokens ([#360](https://github.com/open-feature/flagd-evaluator/issues/360)) ([#373](https://github.com/open-feature/flagd-evaluator/issues/373)) ([c4944dd](https://github.com/open-feature/flagd-evaluator/commit/c4944ddfaa9c18e495fda709eb330c2c09148709))
* **go:** reserve a loader's memory and release a large load's garbage ([#355](https://github.com/open-feature/flagd-evaluator/issues/355)) ([b4b1519](https://github.com/open-feature/flagd-evaluator/commit/b4b1519da8089016d23a551dabd736b4c8a11cda))
* **go:** return a cold compilation's garbage to the OS ([#324](https://github.com/open-feature/flagd-evaluator/issues/324)) ([#325](https://github.com/open-feature/flagd-evaluator/issues/325)) ([c82d3a1](https://github.com/open-feature/flagd-evaluator/commit/c82d3a196cf430c85a62dfacbcf71403e562f8f1))
* **go:** return Permissive's background validation garbage to the OS ([#376](https://github.com/open-feature/flagd-evaluator/issues/376)) ([#380](https://github.com/open-feature/flagd-evaluator/issues/380)) ([afdd0ce](https://github.com/open-feature/flagd-evaluator/commit/afdd0ce6f20b7d0da90e9acca10828c9c3c81977))
* **go:** share one runtime and decoded module across shared-cache evaluators ([#326](https://github.com/open-feature/flagd-evaluator/issues/326)) ([#367](https://github.com/open-feature/flagd-evaluator/issues/367)) ([eb32d9d](https://github.com/open-feature/flagd-evaluator/commit/eb32d9d9a27e2ed15c55375959527a67cbb5c600))
* split schema validation into its own WASM module ([#348](https://github.com/open-feature/flagd-evaluator/issues/348)) ([#361](https://github.com/open-feature/flagd-evaluator/issues/361)) ([27c9140](https://github.com/open-feature/flagd-evaluator/commit/27c9140604a89c5cf629b462d91809d8aef83a4f))
* Strict validates what the load loaded, no second split ([#362](https://github.com/open-feature/flagd-evaluator/issues/362)) ([#363](https://github.com/open-feature/flagd-evaluator/issues/363)) ([b24b7eb](https://github.com/open-feature/flagd-evaluator/commit/b24b7eb557cc6ac7c7e39fda558bd388ec9bd6c0))
* walk the smaller side when filtering the evaluation context ([#343](https://github.com/open-feature/flagd-evaluator/issues/343)) ([#347](https://github.com/open-feature/flagd-evaluator/issues/347)) ([9569c40](https://github.com/open-feature/flagd-evaluator/commit/9569c4060f8d86fd61c89d09ad63fb3c503ae1c3))
* write each distinct required-key list once in the load response ([#365](https://github.com/open-feature/flagd-evaluator/issues/365)) ([#369](https://github.com/open-feature/flagd-evaluator/issues/369)) ([7395acf](https://github.com/open-feature/flagd-evaluator/commit/7395acfa5b34ebaa889241465ec6f10b6d839511))

## [0.3.0](https://github.com/open-feature/flagd-evaluator/compare/go/v0.2.0...go/v0.3.0) (2026-12-13)


### ⚠ BREAKING CHANGES

* **core:** strict mode rejects targeting rules and $evaluators entries nested 21 to 40 objects deep; permissive mode still loads them.
* the WASM module exports load_flags instead of update_state and variant_table, with the response above. Hosts need the matching wrapper version.
* **core:** strict mode rejects rules nested deeper than 48 operations, including ones that used to load (e.g. and nested 49-63 deep).
* FeatureFlag::targeting is Option<Box<RawValue>> instead of Option<serde_json::Value>; FeatureFlag::targeting_value() parses it and has_targeting() tells whether there is a non-empty rule.
* **core:** one constructor and one error shape for rejected updates (T40) ([#292](https://github.com/open-feature/flagd-evaluator/issues/292))

### Features

* **core,go:** batch evaluation for bulk requests ([#293](https://github.com/open-feature/flagd-evaluator/issues/293)) ([994517b](https://github.com/open-feature/flagd-evaluator/commit/994517b062e8393566bc82c7adebc0fc7bdba9a7))


### Bug Fixes

* **core:** bound rule nesting before schema validation ([#303](https://github.com/open-feature/flagd-evaluator/issues/303)) ([#310](https://github.com/open-feature/flagd-evaluator/issues/310)) ([5d53fb4](https://github.com/open-feature/flagd-evaluator/commit/5d53fb40f4907ffaea091fbce48b68d36bdc7458))
* **core:** bound the resolved depth of $ref chains ([#304](https://github.com/open-feature/flagd-evaluator/issues/304)) ([5793e5e](https://github.com/open-feature/flagd-evaluator/commit/5793e5eec338e50973ebf6f11972ec8277348f5d))
* **core:** validate nested fractional and if in polynomial time ([#308](https://github.com/open-feature/flagd-evaluator/issues/308)) ([#315](https://github.com/open-feature/flagd-evaluator/issues/315)) ([873c5ba](https://github.com/open-feature/flagd-evaluator/commit/873c5bab8819039801fb0c7b4d469d9fb2b82a52))


### Performance Improvements

* **core:** 512 KiB WASM shadow stack, MAX_RULE_DEPTH 20 ([#309](https://github.com/open-feature/flagd-evaluator/issues/309) F) ([#319](https://github.com/open-feature/flagd-evaluator/issues/319)) ([0fac558](https://github.com/open-feature/flagd-evaluator/commit/0fac558c52051a1de4ebbfaca6f0e9af0f210425))
* **core:** smaller load peak and shared compiled rules ([#309](https://github.com/open-feature/flagd-evaluator/issues/309), part 1) ([#311](https://github.com/open-feature/flagd-evaluator/issues/311)) ([af2f18b](https://github.com/open-feature/flagd-evaluator/commit/af2f18b553270beb562662207ed236a2f3cd4da3))
* lean WASM load state and a fresh loader per update ([#309](https://github.com/open-feature/flagd-evaluator/issues/309) part 2) ([#317](https://github.com/open-feature/flagd-evaluator/issues/317)) ([d11e4bb](https://github.com/open-feature/flagd-evaluator/commit/d11e4bb1b10c64ef2099b5639ce0c6a109ae3e2a))
* smaller per-instance memory footprint ([#277](https://github.com/open-feature/flagd-evaluator/issues/277)) ([#296](https://github.com/open-feature/flagd-evaluator/issues/296)) ([17cdb2f](https://github.com/open-feature/flagd-evaluator/commit/17cdb2f33ed007b61c5aea6247a2a814aa55d9b1))


### Documentation

* fix stale statements in core docs and contributor docs (T31, T33) ([#287](https://github.com/open-feature/flagd-evaluator/issues/287)) ([281dc23](https://github.com/open-feature/flagd-evaluator/commit/281dc2393ea128ad3f7001c5fc0119317f19d19d))


### Miscellaneous

* **deps:** move off yanked serde 1.0.229 ([#314](https://github.com/open-feature/flagd-evaluator/issues/314)) ([640907b](https://github.com/open-feature/flagd-evaluator/commit/640907b4a3754d423d76838437f6064707d762be)), closes [#312](https://github.com/open-feature/flagd-evaluator/issues/312)


### Code Refactoring

* **core:** one constructor and one error shape for rejected updates (T40) ([#292](https://github.com/open-feature/flagd-evaluator/issues/292)) ([3a86bc3](https://github.com/open-feature/flagd-evaluator/commit/3a86bc30fd1dde93cc074dc4d95a443a5d8420f0))

## [0.2.0](https://github.com/open-feature/flagd-evaluator/compare/go/v0.1.0...go/v0.2.0) (2026-12-12)


### ⚠ BREAKING CHANGES

* **core:** `sem_ver` `^` now matches when the major versions are equal, and `~` when major and minor are equal. A version below the target, a pre-release, and 0.x versions now match where the npm-style range did not.
* **go:** EvaluateBool, EvaluateString, EvaluateInt and EvaluateFloat are removed. Use ResolveBooleanValue, ResolveStringValue, ResolveIntValue or ResolveFloatValue and apply the default value when they return an error or no variant.
* UpdateStateResult no longer has PreEvaluated, RequiredContextKeys, FlagIndices or FlagSetMetadata. GetFlagSetMetadata is removed; use FlagSetMetadata, which strips $-prefixed keys and returns an empty map instead of nil.
* **core:** evaluate_int no longer truncates floats; non-integral or out-of-range values return TYPE_MISMATCH. The Rust API and Python native reject configs over 100 MB (success: false) and evaluate contexts over 1 MB to INVALID_CONTEXT.
* **core:** disabled flags no longer report errorCode FLAG_NOT_FOUND or an error message; the Rust API returns FLAG_NOT_FOUND instead of GENERAL without a configuration; an oversized context is INVALID_CONTEXT instead of PARSE_ERROR, carried as the new binary error code 5.
* the contract the bindings are to implement removes the bare-value typed methods, slims the update result to {success, error, changedFlags}, strips `$` keys from the metadata getter, reports disabled flags without an error code, reports no loaded configuration as FLAG_NOT_FOUND, reports an oversized or unserializable context as INVALID_CONTEXT, and turns thrown errors into ERROR results or success:false. The code changes land in #250-#258.
* the WASM module no longer exports evaluate, evaluate_reusable, evaluate_by_index, eval_cached, eval_compile, wasm_alloc and wasm_dealloc. Hosts use evaluate_by_index_bin, variant_table and binary_result_message (and eval_cached_bin and eval_compile_bin in compile-cache mode); see ARCHITECTURE.md. The JS binaryResult option and the Python binary_result keyword are removed (as are the internal .NET UseBinaryResult, Java binaryResult and Go withJSONResultsOnly switches), and the wrappers reject a module without the binary exports.
* **core:** rules that relied on sem_ver, starts_with or ends_with returning false (or failing with PARSE_ERROR) for invalid input now get null. As a whole rule, null resolves the default variant with reason DEFAULT instead of a "false" variant or PARSE_ERROR.
* **core:** the non-spec operators upper, lower, trim, split, length, now and preserve are no longer available. sem_ver with a missing var returns false instead of an error. With duplicate context keys the first one wins.
* **fractional:** fractional bucket assignments change for effectively all users (re-bucketing), matching flagd#2011; update all flagd components together to keep assignments consistent across runtimes. Shorthand fractional rules no longer bucket a missing or empty targetingKey (previously treated as ""); they fall back to the default variant.

### Features

* core reports FALLBACK and ERROR/FLAG_NOT_FOUND; wrappers report DEFAULT ([#157](https://github.com/open-feature/flagd-evaluator/issues/157)) ([11a8d57](https://github.com/open-feature/flagd-evaluator/commit/11a8d57e952f30c7a3a6be7347d87e351b0f4b25))
* **core:** datalogic-rs 5.9.0, host-held flag state with compile cache, smaller WASM ([#106](https://github.com/open-feature/flagd-evaluator/issues/106)) ([8446dde](https://github.com/open-feature/flagd-evaluator/commit/8446dde0be2be115f64bdccf5d2ac58ec1a3ebd4))
* expose flag-set metadata in UpdateStateResponse across all providers ([#16](https://github.com/open-feature/flagd-evaluator/issues/16)) ([4eab93d](https://github.com/open-feature/flagd-evaluator/commit/4eab93d1dad1ec2f51516d2b26145c96bce700be))
* **go:** elastic instance pool with snapshot spawn, replace on update and recovery ([#164](https://github.com/open-feature/flagd-evaluator/issues/164)) ([8e34bde](https://github.com/open-feature/flagd-evaluator/commit/8e34bdea45358e665ec24c9215a31a8e9c2e2072))
* **go:** implement the flagd-api Evaluator on FlagEvaluator ([#132](https://github.com/open-feature/flagd-evaluator/issues/132)) ([824d2dd](https://github.com/open-feature/flagd-evaluator/commit/824d2dd4f76066483d0822ca3ec1c803d075bb92))
* **go:** prepared-flag values for hosts with their own store ([#284](https://github.com/open-feature/flagd-evaluator/issues/284)) ([ba82d81](https://github.com/open-feature/flagd-evaluator/commit/ba82d818f9b3a3515ede6b16fade6b3dd36cad69))
* make compile-cache mode the default in Go, Java and .NET ([#177](https://github.com/open-feature/flagd-evaluator/issues/177)) ([658bf32](https://github.com/open-feature/flagd-evaluator/commit/658bf32d94b7fc09009ab2cba89b6e6ec4ff138f))
* support the resolve operator ([#172](https://github.com/open-feature/flagd-evaluator/issues/172)) ([b1ded22](https://github.com/open-feature/flagd-evaluator/commit/b1ded22f1a71dace894852b3e06a8b3c4b5946d4))
* **wasm:** binary evaluation result export and JS adoption ([#138](https://github.com/open-feature/flagd-evaluator/issues/138)) ([f404416](https://github.com/open-feature/flagd-evaluator/commit/f404416b24179ead7137a52a1157a9d7907193fb))


### Bug Fixes

* **core:** align JSON Logic and config acceptance with flagd ([#280](https://github.com/open-feature/flagd-evaluator/issues/280), [#278](https://github.com/open-feature/flagd-evaluator/issues/278)) ([#285](https://github.com/open-feature/flagd-evaluator/issues/285)) ([7deb9a8](https://github.com/open-feature/flagd-evaluator/commit/7deb9a875573a4b57b017343dc13143706db3b46))
* **core:** conform to the flagd spec and testbed v3.11.0, make Gherkin failures fail ([#122](https://github.com/open-feature/flagd-evaluator/issues/122)) ([8e91b98](https://github.com/open-feature/flagd-evaluator/commit/8e91b98e5d73553fe9f4c85e3d223a3785f431ef))
* **core:** disabled flags carry no error code; FLAG_NOT_FOUND without config; INVALID_CONTEXT for oversized context ([#262](https://github.com/open-feature/flagd-evaluator/issues/262)) ([2848f95](https://github.com/open-feature/flagd-evaluator/commit/2848f95ddc95cc0a50ff03d97675f5ebd0711ec7))
* **core:** enforce the config size limit in prepare_flags and eval_compile_bin ([#201](https://github.com/open-feature/flagd-evaluator/issues/201)) ([9aa20e9](https://github.com/open-feature/flagd-evaluator/commit/9aa20e9ed8b762f3d85fc1cb07602bff544aab14))
* **core:** lossless integer coercion and size limits in the Rust API ([#264](https://github.com/open-feature/flagd-evaluator/issues/264)) ([deb47b0](https://github.com/open-feature/flagd-evaluator/commit/deb47b01d60198c5e939631a5c67a95757dfce76))
* **core:** make WASM panic handling match panic = "abort" ([#196](https://github.com/open-feature/flagd-evaluator/issues/196)) ([cea55a1](https://github.com/open-feature/flagd-evaluator/commit/cea55a13ed07d6a0779c927003a24e7170b547c3))
* **fractional:** hash a deterministic CBOR encoding of the bucketing input ([#97](https://github.com/open-feature/flagd-evaluator/issues/97)) ([0496fe2](https://github.com/open-feature/flagd-evaluator/commit/0496fe244b8f5892e41de5f83814a1f3b329d4e0))
* **go,dotnet:** return fresh results for pre-evaluated flags ([#204](https://github.com/open-feature/flagd-evaluator/issues/204)) ([7fe8738](https://github.com/open-feature/flagd-evaluator/commit/7fe87383e7e28912af71f0a79c2c41540fc25f53))
* **go:** default the pool maximum to GOMAXPROCS ([#179](https://github.com/open-feature/flagd-evaluator/issues/179)) ([42c7a8f](https://github.com/open-feature/flagd-evaluator/commit/42c7a8f33014adf57023271503a8f6f273dfe8e6))
* **go:** escape context keys and answer unknown flags on the host ([#149](https://github.com/open-feature/flagd-evaluator/issues/149)) ([09d3a26](https://github.com/open-feature/flagd-evaluator/commit/09d3a265818f327c5e92020327d5f548d0944370))
* **go:** make TestP99LatencyStabilityConcurrent reliable in CI ([#12](https://github.com/open-feature/flagd-evaluator/issues/12)) ([44fdd89](https://github.com/open-feature/flagd-evaluator/commit/44fdd89aadff0e30efcd1ffedabe8ad01c506e60))
* **go:** remove WithEvaluationTimeout ([#171](https://github.com/open-feature/flagd-evaluator/issues/171)) ([832dcc6](https://github.com/open-feature/flagd-evaluator/commit/832dcc6237e3568d93b11c32c8d81b85b9c5ba6e)), closes [#167](https://github.com/open-feature/flagd-evaluator/issues/167)
* **go:** retire old-generation instances a racing update left in the pool ([#231](https://github.com/open-feature/flagd-evaluator/issues/231)) ([a0376bf](https://github.com/open-feature/flagd-evaluator/commit/a0376bf6eaee8749d1b07ec05eebf784c09e3d51))
* **pool:** refill to poolMin when an instance is retired ([#176](https://github.com/open-feature/flagd-evaluator/issues/176)) ([efe2ae6](https://github.com/open-feature/flagd-evaluator/commit/efe2ae60e40f93c89fd320be9ea8aabc545c0641))
* return a status code from set_validation_mode ([#174](https://github.com/open-feature/flagd-evaluator/issues/174)) ([0ab2906](https://github.com/open-feature/flagd-evaluator/commit/0ab2906351b4df7739157c118fd4de39ef3c2ec4)), closes [#168](https://github.com/open-feature/flagd-evaluator/issues/168)
* **validation:** sync targeting schema with upstream flagd-schemas ([#230](https://github.com/open-feature/flagd-evaluator/issues/230)) ([c7dcdc8](https://github.com/open-feature/flagd-evaluator/commit/c7dcdc86cf323876449c10f57b88b2102aa4fc46)), closes [#228](https://github.com/open-feature/flagd-evaluator/issues/228)
* **wrappers:** add config size guard before alloc() in all language wrappers ([824d1ee](https://github.com/open-feature/flagd-evaluator/commit/824d1eead94e1bf15cdc0bcb514262348b971fbc))


### Performance Improvements

* **core:** evaluate the binary result without building EvaluationResult ([#151](https://github.com/open-feature/flagd-evaluator/issues/151)) ([4405597](https://github.com/open-feature/flagd-evaluator/commit/4405597928f2330fee1c3f455531968ff5967876))
* filter context to required keys in the native Rust API ([#101](https://github.com/open-feature/flagd-evaluator/issues/101)) ([c9bd2a9](https://github.com/open-feature/flagd-evaluator/commit/c9bd2a9d2175b4264d62781a84fab85146e3ecd6))
* **go:** keep WASM instances cache-hot in the pool ([#152](https://github.com/open-feature/flagd-evaluator/issues/152)) ([6a60ced](https://github.com/open-feature/flagd-evaluator/commit/6a60cede8569d1de77e75eae1dce2c459baae60b))
* **go:** remove per-call allocations at the WASM boundary ([#142](https://github.com/open-feature/flagd-evaluator/issues/142)) ([0f98eb0](https://github.com/open-feature/flagd-evaluator/commit/0f98eb0b0756099dcf4f76bbb1134c771e6971e7))
* **go:** share compiled code across evaluators ([#283](https://github.com/open-feature/flagd-evaluator/issues/283)) ([d56cc21](https://github.com/open-feature/flagd-evaluator/commit/d56cc216506b75570c7105932aec1fbefbe04ad7))
* **go:** use the binary evaluation result ([#144](https://github.com/open-feature/flagd-evaluator/issues/144)) ([df76ca9](https://github.com/open-feature/flagd-evaluator/commit/df76ca98147de94b7bde735d1374b3dd635de65c))
* inject $flagd in the core instead of the context JSON ([#153](https://github.com/open-feature/flagd-evaluator/issues/153)) ([5779eca](https://github.com/open-feature/flagd-evaluator/commit/5779ecab772ee6ed9e3f4a955b949aac682e6fbf))


### Documentation

* add the wrapper API contract to ARCHITECTURE.md ([#260](https://github.com/open-feature/flagd-evaluator/issues/260)) ([e8b2f62](https://github.com/open-feature/flagd-evaluator/commit/e8b2f62a3ae9ca1c54cafaea6f5eea8f847ad4d9))
* bring the documentation up to date with the current design ([#154](https://github.com/open-feature/flagd-evaluator/issues/154)) ([a8b3e0f](https://github.com/open-feature/flagd-evaluator/commit/a8b3e0f438544c18b7e5bfb2162b4266d235a81f))
* document pool min = max for steady high-concurrency workloads ([#182](https://github.com/open-feature/flagd-evaluator/issues/182)) ([1451240](https://github.com/open-feature/flagd-evaluator/commit/14512404c72da7c4fa6c11d2a8e27e536a14132f))


### Miscellaneous

* **deps:** update go dependencies ([#87](https://github.com/open-feature/flagd-evaluator/issues/87)) ([459342f](https://github.com/open-feature/flagd-evaluator/commit/459342ff571e83c4e7b6438dc5c075c9c8f37c59))
* **deps:** update rust dependencies and rebuild wasm ([#86](https://github.com/open-feature/flagd-evaluator/issues/86)) ([5afdf14](https://github.com/open-feature/flagd-evaluator/commit/5afdf141aefbd26572f6802e8afac07ec9c4937a))
* remove orphaned examples, proto and IDE files, and fix contradictory .gitignore rules ([#195](https://github.com/open-feature/flagd-evaluator/issues/195)) ([95621a8](https://github.com/open-feature/flagd-evaluator/commit/95621a816d5f85fe1a782aa7a528337414514ab0))


### Code Refactoring

* **core:** remove dead code and trim the public Rust API ([#214](https://github.com/open-feature/flagd-evaluator/issues/214)) ([f689926](https://github.com/open-feature/flagd-evaluator/commit/f689926c94eac67890342719eefd740df93af5d0))
* **go:** one typed family and result-only errors ([#271](https://github.com/open-feature/flagd-evaluator/issues/271)) ([f662eb9](https://github.com/open-feature/flagd-evaluator/commit/f662eb9e7ced48cb9a84e0c8cc18a017e931cb8a))
* **go:** unexport spike diagnostics, fail on bad payloads, fix make targets ([#221](https://github.com/open-feature/flagd-evaluator/issues/221)) ([c83491a](https://github.com/open-feature/flagd-evaluator/commit/c83491a4692f666c5c086c1dc3583894f255700c))
* remove the JSON evaluation exports ([#150](https://github.com/open-feature/flagd-evaluator/issues/150)) ([1346b8b](https://github.com/open-feature/flagd-evaluator/commit/1346b8b3860e69a565059029cc55edb50452e9f8))
* slim the update result and the flag-set metadata getter in all bindings ([#265](https://github.com/open-feature/flagd-evaluator/issues/265)) ([d705e92](https://github.com/open-feature/flagd-evaluator/commit/d705e9253da4ac21fe181b7bfece299080a7d8b5))


### Tests

* **go:** run flagd's api-testkit against FlagEvaluator ([#158](https://github.com/open-feature/flagd-evaluator/issues/158)) ([2f946e3](https://github.com/open-feature/flagd-evaluator/commit/2f946e352cec3aee34e3b77858356d06c3a10f27))
* unified cross-language benchmarks against published flagd-core libraries ([#100](https://github.com/open-feature/flagd-evaluator/issues/100)) ([e8c9481](https://github.com/open-feature/flagd-evaluator/commit/e8c9481da976b2e95820725e2c500110386508a8))
* update the flagd-testbed submodule to v4.0.0-beta.3 ([#161](https://github.com/open-feature/flagd-evaluator/issues/161)) ([cb64ec7](https://github.com/open-feature/flagd-evaluator/commit/cb64ec7c59fad90ce7dafd942cf9c82fe65e2fb3))


### Continuous Integration

* **go:** widen race coverage, enforce gofmt, build benchmarks/go ([#244](https://github.com/open-feature/flagd-evaluator/issues/244)) ([8d2ff91](https://github.com/open-feature/flagd-evaluator/commit/8d2ff91814d1eee064e2c35bcb2d13451c38e3f2))


### Build System

* remap local paths out of the WASM for reproducible builds ([#123](https://github.com/open-feature/flagd-evaluator/issues/123)) ([b5d27bb](https://github.com/open-feature/flagd-evaluator/commit/b5d27bb70def881b016c51a7331071d71ee284ab))

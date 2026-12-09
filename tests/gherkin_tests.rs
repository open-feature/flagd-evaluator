//! Gherkin/Cucumber tests for flagd-evaluator using the flagd-testbed scenarios.
//!
//! Runs the evaluator-relevant feature files of the `testbed` submodule
//! (open-feature/flagd-testbed) against the evaluator:
//!
//! - `testbed/evaluator/gherkin/*.feature`: the suite the testbed ships for
//!   evaluators (flags in `testbed/evaluator/flags/<feature>-flags.json` where
//!   the testbed has one, otherwise `testkit-flags.json`)
//! - `testbed/tck-extensions/{evaluation,targeting,fractional,context-enrichment,metadata}.feature`:
//!   flagd's Provider TCK extensions, as far as they exercise evaluation
//!   (flags in `testbed/flags/`, loaded the way the testbed's flagd loads them)
//!
//! Every suite fails the test on a failed step, on a skipped step (an
//! unmatched step definition is reported as skipped) and on a parsing error.
//! Scenarios are excluded by tag, every excluded tag listed in
//! [`EXCLUDED_TAGS`] with the reason it does not apply to the evaluator, and
//! by name for known deviations, listed in [`EXCLUDED_SCENARIOS`] with the
//! reason.

use cucumber::{given, then, when, World};
use flagd_evaluator::{
    types::{ErrorCode, EvaluationResult},
    FlagEvaluator, ValidationMode,
};
use serde_json::{json, Map, Value};
use std::fs;
use std::path::{Path, PathBuf};

/// Tags of scenarios that do not apply to the evaluator, with the reason.
///
/// A scenario carrying any of these tags is not run; everything else is, and
/// must pass.
const EXCLUDED_TAGS: &[(&str, &str)] = &[
    // Provider lifecycle: connection loss and stale/ready events are provider
    // features; the evaluator has no connection.
    ("grace", "connection grace period (provider lifecycle)"),
    // Change events for a flag set metadata change are provider features.
    (
        "metadata-change",
        "flag set metadata change events (provider lifecycle)",
    ),
    // Bucketing vectors of the superseded fractional algorithms: v1 (float)
    // and v2 (hash of the raw string bytes). The evaluator implements v3,
    // the deterministic CBOR encoding of open-feature/flagd#2011, whose
    // @fractional-v3 vectors run.
    (
        "fractional-v1",
        "superseded fractional bucketing algorithm (v1)",
    ),
    (
        "fractional-v2",
        "superseded fractional bucketing algorithm (v2)",
    ),
];

/// Scenarios (by feature file name and scenario name; an outline with all its
/// examples) that the evaluator can't pass, with the reason.
///
/// Every entry is a known deviation, kept as narrow as the runner allows.
const EXCLUDED_SCENARIOS: &[(&str, &str, &str)] = &[
    // Both examples send `hits` and `total` as JSON integers with `total` 0.
    // datalogic-rs (=5.9.0) fails integer division by zero regardless of its
    // `division_by_zero` setting, so the rule errors (ERROR/PARSE_ERROR)
    // before `resolve` sees a non-finite number, where the testbed expects
    // the default variant (`resolve` returns null for a non-finite metadata
    // value, which the operator's unit tests cover).
    (
        "targeting.feature",
        "Resolve with a non-finite computed number in metadata falls back to the default variant",
        "datalogic-rs fails integer division by zero, so no non-finite number reaches resolve",
    ),
];

/// The testbed submodule; its absence is an error, not a reason to skip.
fn testbed(relative: &str) -> PathBuf {
    let path = Path::new("testbed").join(relative);
    assert!(
        path.exists(),
        "{} is missing: the flagd-testbed submodule is required, \
         run `git submodule update --init testbed`",
        path.display()
    );
    path
}

fn read_json(path: &Path) -> Value {
    let text =
        fs::read_to_string(path).unwrap_or_else(|e| panic!("failed to read {:?}: {}", path, e));
    serde_json::from_str(&text).unwrap_or_else(|e| panic!("failed to parse {:?}: {}", path, e))
}

/// World state for Gherkin tests
#[derive(Debug, World)]
pub struct FlagdWorld {
    evaluator: FlagEvaluator,
    /// The evaluation context built by the scenario's steps.
    context: Value,
    /// Context a provider adds to every evaluation: flagd's static context
    /// values (`context-value` in the launchpad configuration), which
    /// in-process providers receive with the sync stream.
    provider_context: Value,
    last_result: Option<EvaluationResult>,
    flag_key: Option<String>,
    flag_type: Option<String>,
    /// The code default (fallback value) of the flag under test.
    code_default: Option<Value>,
    /// The flag source chosen with the `selector` option.
    selector: Option<String>,
    /// The running scenario's feature file.
    feature: Option<PathBuf>,
}

impl Default for FlagdWorld {
    fn default() -> Self {
        Self {
            evaluator: FlagEvaluator::new(ValidationMode::Permissive),
            context: json!({}),
            provider_context: json!({}),
            last_result: None,
            flag_key: None,
            flag_type: None,
            code_default: None,
            selector: None,
            feature: None,
        }
    }
}

impl FlagdWorld {
    /// Replaces the evaluator state with `config`; the update must succeed.
    fn load(&mut self, config: &Value) {
        self.evaluator.clear_state();
        let response = self
            .evaluator
            .update_state(&config.to_string())
            .unwrap_or_else(|e| panic!("update_state failed: {}", e));
        assert!(
            response.success,
            "update_state rejected the flag configuration: {:?}",
            response.error
        );
        self.context = json!({});
    }

    /// The flags of a source a launchpad configuration names: `flags/allFlags.json`
    /// (the merged flags, see [`Self::all_flags`]) or a raw file such as
    /// `rawflags/selector-flags.json`, read from `testbed/flags`.
    fn source(source: &str) -> Value {
        if source == "flags/allFlags.json" {
            return Self::all_flags();
        }
        let name = source
            .strip_prefix("rawflags/")
            .unwrap_or_else(|| panic!("unsupported flag source {:?}", source));
        read_json(&testbed("flags").join(name))
    }

    /// All flag files merged as the testbed's flagd does for `allFlags.json`:
    /// every file in `testbed/flags` except those prefixed with `selector`.
    fn all_flags() -> Value {
        let mut flags = Map::new();
        let mut merged = Map::new();
        let mut paths: Vec<PathBuf> = fs::read_dir(testbed("flags"))
            .expect("failed to read testbed/flags")
            .map(|entry| entry.expect("failed to read testbed/flags entry").path())
            .filter(|path| {
                path.extension().and_then(|e| e.to_str()) == Some("json")
                    && !path
                        .file_name()
                        .and_then(|n| n.to_str())
                        .is_some_and(|n| n.starts_with("selector"))
            })
            .collect();
        paths.sort();
        for path in paths {
            let Value::Object(config) = read_json(&path) else {
                panic!("{:?} is not a JSON object", path);
            };
            for (key, value) in config {
                match (key.as_str(), value) {
                    ("flags", Value::Object(file_flags)) => flags.extend(file_flags),
                    ("$evaluators", Value::Object(evaluators)) => {
                        let target = merged
                            .entry("$evaluators")
                            .or_insert_with(|| json!({}))
                            .as_object_mut()
                            .expect("$evaluators is an object");
                        target.extend(evaluators);
                    }
                    (_, value) => {
                        merged.insert(key, value);
                    }
                }
            }
        }
        merged.insert("flags".to_string(), Value::Object(flags));
        Value::Object(merged)
    }
}

/// Parses a step's string value as the given testbed type. Panics on values
/// that do not parse, so a malformed example cannot pass unnoticed.
fn parse_typed(value_type: &str, value: &str) -> Value {
    let parsed = match value_type {
        "String" => Some(json!(value)),
        "Boolean" => value.parse::<bool>().ok().map(Value::Bool),
        "Integer" => value
            .parse::<i64>()
            .ok()
            .map(Value::from)
            .or_else(|| value.parse::<u64>().ok().map(Value::from)),
        "Float" => value.parse::<f64>().ok().map(|f| json!(f)),
        "Object" => serde_json::from_str::<Value>(value).ok(),
        _ => panic!("unknown value type {:?}", value_type),
    };
    parsed.unwrap_or_else(|| panic!("{:?} is not a valid {} value", value, value_type))
}

// ============================================================================
// Given Steps
// ============================================================================

/// The testbed evaluator suite's flags: `evaluator/flags/<name>-flags.json`
/// for `<name>.feature` where the testbed has that file, otherwise
/// `testkit-flags.json`. The files are not merged: a flag key may exist in one
/// and be expected to be missing in another.
#[given("an evaluator")]
async fn given_evaluator(world: &mut FlagdWorld) {
    let own = world
        .feature
        .as_deref()
        .and_then(Path::file_stem)
        .and_then(|stem| stem.to_str())
        .map(|stem| Path::new("testbed/evaluator/flags").join(format!("{stem}-flags.json")))
        .filter(|path| path.exists());
    let path = own.unwrap_or_else(|| testbed("evaluator/flags/testkit-flags.json"));
    world.load(&read_json(&path));
}

/// flagd as the launchpad's `default` configuration starts it.
#[given("a stable provider")]
async fn given_stable_provider(world: &mut FlagdWorld) {
    start_provider(world, "default");
}

/// flagd as the named launchpad configuration starts it.
#[given(regex = r#"^a stable provider with "([^"]+)" configuration$"#)]
async fn given_configured_provider(world: &mut FlagdWorld, configuration: String) {
    start_provider(world, &configuration);
}

/// Loads the flags flagd serves with the launchpad configuration `name`,
/// plus the configuration's static context values. A `selector` option
/// limits the flags to that source, as an in-process provider's selector
/// does. Without one, the `default` configuration serves all flags, and any
/// other configuration must name a single source.
fn start_provider(world: &mut FlagdWorld, name: &str) {
    let launchpad = read_json(&testbed(&format!("launchpad/configs/{name}.json")));
    let source = match &world.selector {
        Some(source) => source.clone(),
        None if name == "default" => "flags/allFlags.json".to_string(),
        None => {
            let sources = launchpad["sources"]
                .as_array()
                .unwrap_or_else(|| panic!("configuration {name:?} names no sources"));
            assert!(
                sources.len() == 1,
                "configuration {name:?} serves several sources; the scenario needs a selector"
            );
            sources[0]["uri"]
                .as_str()
                .expect("a source has a uri")
                .to_string()
        }
    };
    let config = FlagdWorld::source(&source);
    world.load(&config);
    world.provider_context = launchpad
        .get("context-value")
        .cloned()
        .unwrap_or_else(|| json!({}));
}

#[given(
    regex = r#"^an? (Boolean|String|Integer|Float|Object)-flag with key "([^"]+)" and a (?:default|fallback) value "(.*)"$"#
)]
async fn given_flag_with_key(
    world: &mut FlagdWorld,
    flag_type: String,
    key: String,
    default: String,
) {
    world.code_default = Some(parse_typed(&flag_type, &default));
    world.flag_key = Some(key);
    world.flag_type = Some(flag_type);
}

#[given(
    regex = r#"^a context containing a key "([^"]+)", with type "([^"]+)" and with value "(.*)"$"#
)]
async fn given_context_with_key(
    world: &mut FlagdWorld,
    key: String,
    value_type: String,
    value: String,
) {
    let value = parse_typed(&value_type, &value);
    world
        .context
        .as_object_mut()
        .expect("context is an object")
        .insert(key, value);
}

#[given(
    regex = r#"^a context containing a nested property with outer key "([^"]+)" and inner key "([^"]+)", with value "([^"]*)"$"#
)]
async fn given_context_nested(world: &mut FlagdWorld, outer: String, inner: String, value: String) {
    world
        .context
        .as_object_mut()
        .expect("context is an object")
        .insert(outer, json!({ inner: value }));
}

/// Context keys from a `| key | type | value |` table, typed like the
/// single-key step (Integer takes 64 bits, Object takes JSON).
#[given("a context with the following keys:")]
async fn given_context_table(world: &mut FlagdWorld, step: &cucumber::gherkin::Step) {
    let table = step.table.as_ref().expect("step has no table");
    let context = world.context.as_object_mut().expect("context is an object");
    for row in table.rows.iter().skip(1) {
        let (key, value_type, value) = (&row[0], &row[1], &row[2]);
        context.insert(key.clone(), parse_typed(value_type, value));
    }
}

#[given(regex = r#"^a context containing a targeting key with value "([^"]*)"$"#)]
async fn given_context_targeting_key(world: &mut FlagdWorld, value: String) {
    world
        .context
        .as_object_mut()
        .expect("context is an object")
        .insert("targetingKey".to_string(), json!(value));
}

/// Provider options. Only `selector` affects which flags are evaluated; the
/// others (cache, resolver, timeouts, ...) configure provider internals.
#[given(regex = r#"^an option "([^"]+)" of type "([^"]+)" with value "([^"]*)"$"#)]
async fn given_option(world: &mut FlagdWorld, key: String, _type: String, value: String) {
    if key == "selector" {
        world.selector = Some(value);
    }
}

// ============================================================================
// When Steps
// ============================================================================

#[when("the flag was evaluated with details")]
async fn when_flag_evaluated(world: &mut FlagdWorld) {
    let flag_key = world.flag_key.as_deref().expect("no flag key set");

    // The provider's context first, so the invocation context overrides it.
    let mut context = world.provider_context.clone();
    for (key, value) in world.context.as_object().expect("context is an object") {
        context[key] = value.clone();
    }

    let evaluator = &world.evaluator;
    let result = match world.flag_type.as_deref().expect("no flag type set") {
        "Boolean" => evaluator.evaluate_bool(flag_key, context),
        "String" => evaluator.evaluate_string(flag_key, context),
        "Integer" => evaluator.evaluate_int(flag_key, context),
        "Float" => evaluator.evaluate_float(flag_key, context),
        "Object" => evaluator.evaluate_object(flag_key, context),
        other => panic!("unknown flag type {:?}", other),
    };
    world.last_result = Some(result);
}

// ============================================================================
// Then Steps
// ============================================================================

fn last_result(world: &FlagdWorld) -> &EvaluationResult {
    world.last_result.as_ref().expect("no evaluation result")
}

/// The value the caller ends up with: the resolved value, or the code
/// default when the evaluator resolved no value (error, disabled flag, or
/// no default variant).
#[then(regex = r#"^the resolved details value should be "(.*)"$"#)]
async fn then_resolved_value(world: &mut FlagdWorld, expected: String) {
    let result = last_result(world);
    let flag_type = world.flag_type.as_deref().expect("no flag type set");
    let expected_value = parse_typed(flag_type, &expected);

    let actual = if result.value.is_null() {
        world.code_default.clone().expect("no code default set")
    } else {
        result.value.clone()
    };
    assert_eq!(
        actual, expected_value,
        "value mismatch (evaluator returned {:?}, reason {:?}, error {:?}: {:?})",
        result.value, result.reason, result.error_code, result.error_message
    );
}

#[then(regex = r#"^the variant should be "([^"]*)"$"#)]
async fn then_variant(world: &mut FlagdWorld, expected: String) {
    let result = last_result(world);
    assert_eq!(
        result.variant.as_deref(),
        Some(expected.as_str()),
        "variant mismatch (reason {:?}, error {:?})",
        result.reason,
        result.error_code
    );
}

#[then(regex = r#"^the reason should be "([^"]+)"$"#)]
async fn then_reason(world: &mut FlagdWorld, expected: String) {
    // Temporary, until the testbed's no-default-variant scenarios expect
    // FALLBACK: a flag without a default variant that resolves no variant
    // reports FALLBACK (as the flagd-api does), where the testbed still
    // expects DEFAULT. Only for flags that have no default variant, so a
    // DEFAULT expectation stays strict for every other flag.
    let expected = if expected == "DEFAULT" && flag_lacks_default_variant(world) {
        "FALLBACK".to_string()
    } else {
        expected
    };
    let result = last_result(world);
    let actual = result.reason.as_str();
    assert_eq!(
        actual, expected,
        "reason mismatch (error {:?}: {:?})",
        result.error_code, result.error_message
    );
}

/// Whether the flag under test exists and has no (or an empty) default variant.
fn flag_lacks_default_variant(world: &FlagdWorld) -> bool {
    let flag_key = world.flag_key.as_deref().expect("no flag key set");
    world
        .evaluator
        .get_state()
        .and_then(|state| state.flags.get(flag_key))
        .is_some_and(|flag| flag.default_variant.as_deref().is_none_or(str::is_empty))
}

#[then(regex = r#"^the error-code should be "([^"]*)"$"#)]
async fn then_error_code(world: &mut FlagdWorld, expected: String) {
    let result = last_result(world);
    let expected_code = match expected.as_str() {
        "" => None,
        "FLAG_NOT_FOUND" => Some(ErrorCode::FlagNotFound),
        "PARSE_ERROR" => Some(ErrorCode::ParseError),
        "TYPE_MISMATCH" => Some(ErrorCode::TypeMismatch),
        "GENERAL" => Some(ErrorCode::General),
        other => panic!("unknown error code {:?}", other),
    };
    assert_eq!(
        result.error_code, expected_code,
        "error code mismatch (message {:?})",
        result.error_message
    );
}

#[then("the resolved metadata should contain")]
async fn then_metadata_contains(world: &mut FlagdWorld, step: &cucumber::gherkin::Step) {
    let result = last_result(world);
    let metadata = result
        .flag_metadata
        .as_ref()
        .expect("no metadata in result");
    let table = step.table.as_ref().expect("step has no table");
    for row in table.rows.iter().skip(1) {
        let (key, metadata_type, value) = (&row[0], &row[1], &row[2]);
        let expected = parse_typed(metadata_type, value);
        assert_eq!(metadata.get(key), Some(&expected), "metadata key {:?}", key);
    }
}

#[then("the resolved metadata is empty")]
async fn then_metadata_empty(world: &mut FlagdWorld) {
    let result = last_result(world);
    assert!(
        result.flag_metadata.as_ref().is_none_or(|m| m.is_empty()),
        "expected no metadata but got {:?}",
        result.flag_metadata
    );
}

// ============================================================================
// Test Runner
// ============================================================================

/// Whether a scenario runs: not excluded by tag, and, if `required` is set,
/// tagged with it (on the scenario or the feature).
fn runs(
    feature: &cucumber::gherkin::Feature,
    scenario: &cucumber::gherkin::Scenario,
    required: Option<&str>,
) -> bool {
    let tags = || feature.tags.iter().chain(scenario.tags.iter());
    let file = feature
        .path
        .as_deref()
        .and_then(Path::file_name)
        .and_then(|name| name.to_str());
    let excluded = tags().any(|tag| EXCLUDED_TAGS.iter().any(|(t, _)| t == tag))
        || EXCLUDED_SCENARIOS
            .iter()
            .any(|(f, name, _)| file == Some(*f) && scenario.name == *name);
    let required = required.is_none_or(|r| tags().any(|tag| tag == r));
    !excluded && required
}

/// Runs `feature` (a file or a directory of feature files), failing the test
/// on any failed or skipped step and on parsing errors.
async fn run_feature(feature: PathBuf, required_tag: Option<&'static str>) {
    FlagdWorld::cucumber()
        // Don't parse the test binary's command line (libtest arguments).
        .with_cli(cucumber::cli::Opts::<_, _, _, cucumber::cli::Empty>::default())
        // Unmatched steps are reported as skipped; treat them as failures.
        .fail_on_skipped()
        .before(|feature, _rule, _scenario, world| {
            world.feature = feature.path.clone();
            Box::pin(async {})
        })
        .filter_run_and_exit(feature, move |feature, _rule, scenario| {
            runs(feature, scenario, required_tag)
        })
        .await;
}

#[tokio::test]
async fn run_evaluator_tests() {
    run_feature(escaped_features("evaluator/gherkin"), None).await;
}

#[tokio::test]
async fn run_evaluation_tests() {
    run_feature(escaped_features("tck-extensions/evaluation.feature"), None).await;
}

/// Copies a feature file, or a directory of feature files, to the target
/// directory with the table-cell escapes the gherkin parser used by
/// cucumber-rs rejects rewritten: `\"` becomes `"` (the testbed escapes
/// quotes in JSON cells), and `\u` becomes `\\u`, so cells keep the
/// literal `\uXXXX` text.
fn escaped_features(relative: &str) -> PathBuf {
    let source = testbed(relative);
    let target = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join("testbed")
        .join(relative);
    let files: Vec<PathBuf> = if source.is_dir() {
        fs::create_dir_all(&target).expect("failed to create the feature directory");
        fs::read_dir(&source)
            .unwrap_or_else(|e| panic!("failed to read {:?}: {}", source, e))
            .map(|entry| entry.expect("failed to read a feature entry").path())
            .filter(|path| path.extension().and_then(|e| e.to_str()) == Some("feature"))
            .collect()
    } else {
        fs::create_dir_all(target.parent().unwrap())
            .expect("failed to create the feature directory");
        vec![source.clone()]
    };
    for file in files {
        let content = fs::read_to_string(&file)
            .unwrap_or_else(|e| panic!("failed to read {:?}: {}", file, e));
        let escaped = content.replace(r#"\""#, "\"").replace(r"\u", r"\\u");
        let out = if source.is_dir() {
            target.join(file.file_name().unwrap())
        } else {
            target.clone()
        };
        fs::write(&out, escaped).unwrap_or_else(|e| panic!("failed to write {:?}: {}", out, e));
    }
    target
}

#[tokio::test]
async fn run_targeting_tests() {
    run_feature(escaped_features("tck-extensions/targeting.feature"), None).await;
}

#[tokio::test]
async fn run_fractional_tests() {
    run_feature(escaped_features("tck-extensions/fractional.feature"), None).await;
}

/// Context enrichment is evaluated by the evaluator only for in-process
/// providers; the @rpc scenarios test flagd's RPC service.
#[tokio::test]
async fn run_context_enrichment_tests() {
    run_feature(
        escaped_features("tck-extensions/context-enrichment.feature"),
        Some("in-process"),
    )
    .await;
}

#[tokio::test]
async fn run_metadata_tests() {
    run_feature(escaped_features("tck-extensions/metadata.feature"), None).await;
}

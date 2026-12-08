//! Golden evaluation results for the wrappers' tests.
//!
//! The WASM module returns binary results only, so the wrappers can't compare
//! them with a JSON result of the same module. They compare with
//! `tests/fixtures/evaluation-golden.json` instead: the results of the core's
//! JSON path ([`FlagEvaluator::evaluate_flag`]) for every flag of every testbed
//! flag file, the evaluator testkit flags and the edge-case flags, against no
//! context and every context of `tests/fixtures/binary-result-contexts.json`,
//! plus one flag key that is not in the configuration.
//!
//! This test fails when the file differs from what the core returns now.
//! Regenerate it with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`
//! (also after a testbed bump).

use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::collections::HashSet;
use std::fs;
use std::path::{Path, PathBuf};

const GOLDEN: &str = "tests/fixtures/evaluation-golden.json";

/// A flag key no configuration has: its result is `FLAG_NOT_FOUND`, answered
/// by the wrappers on the host.
const MISSING_FLAG: &str = "golden-missing-flag";

fn testbed(relative: &str) -> PathBuf {
    let path = Path::new("testbed").join(relative);
    assert!(
        path.exists(),
        "{} is missing: run `git submodule update --init testbed`",
        path.display()
    );
    path
}

/// The configuration files, as paths relative to the repository root.
fn config_paths() -> Vec<String> {
    let mut paths: Vec<PathBuf> = fs::read_dir(testbed("flags"))
        .unwrap()
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
        .collect();
    paths.sort();
    paths.push(testbed("evaluator/flags/testkit-flags.json"));
    paths.push(PathBuf::from(
        "tests/fixtures/binary-result-edge-flags.json",
    ));
    paths
        .into_iter()
        .map(|p| p.to_str().unwrap().replace('\\', "/"))
        .collect()
}

/// `null` (no context), then every fixture context.
fn contexts() -> Vec<Value> {
    let text = fs::read_to_string("tests/fixtures/binary-result-contexts.json").unwrap();
    let mut contexts = vec![Value::Null];
    contexts.extend(serde_json::from_str::<Vec<Value>>(&text).unwrap());
    contexts
}

fn generate() -> Value {
    let contexts = contexts();
    let mut configs = Vec::new();
    for path in config_paths() {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let response = ev
            .update_state(&fs::read_to_string(&path).unwrap())
            .unwrap();
        assert!(response.success, "{path}: {:?}", response.error);
        let mut keys: Vec<String> = response
            .flag_indices
            .unwrap_or_default()
            .into_keys()
            .collect();
        keys.sort();
        keys.push(MISSING_FLAG.to_string());
        let mut results = Map::new();
        for key in keys {
            let per_context: Vec<Value> = contexts
                .iter()
                .map(|context| {
                    let context = if context.is_null() {
                        json!({})
                    } else {
                        context.clone()
                    };
                    serde_json::to_value(ev.evaluate_flag(&key, context)).unwrap()
                })
                .collect();
            results.insert(key, Value::Array(per_context));
        }
        configs.push(json!({"path": path, "results": results}));
    }
    json!({
        "description": "Expected evaluation results, generated from the Rust core by tests/golden_results_tests.rs (UPDATE_GOLDEN=1 regenerates). results[flag][i] is the result for contexts[i]; contexts[0] is no context.",
        "missingFlag": MISSING_FLAG,
        "contexts": contexts,
        "configs": configs,
    })
}

#[test]
fn golden_results_are_current() {
    let generated = generate();
    let text = serde_json::to_string_pretty(&generated).unwrap() + "\n";
    if std::env::var_os("UPDATE_GOLDEN").is_some() {
        fs::write(GOLDEN, &text).unwrap();
        return;
    }
    let committed = fs::read_to_string(GOLDEN)
        .unwrap_or_else(|e| panic!("{GOLDEN}: {e}; generate it with UPDATE_GOLDEN=1"));
    let committed: Value = serde_json::from_str(&committed).unwrap();
    assert!(
        committed == generated,
        "{GOLDEN} is out of date: regenerate it with \
         `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`"
    );
}

/// The golden results cover every outcome a wrapper must rebuild, so the
/// wrappers' tests can't pass vacuously.
#[test]
fn golden_results_cover_every_outcome() {
    let golden = generate();
    let mut outcomes = HashSet::new();
    let mut count = 0;
    for config in golden["configs"].as_array().unwrap() {
        for results in config["results"].as_object().unwrap().values() {
            for result in results.as_array().unwrap() {
                outcomes.insert(format!(
                    "{}/{}/{}/{}",
                    result["reason"].as_str().unwrap(),
                    result["errorCode"].as_str().unwrap_or("-"),
                    if result.get("variant").is_some() {
                        "variant"
                    } else {
                        "none"
                    },
                    if result.get("flagMetadata").is_some() {
                        "metadata"
                    } else {
                        "-"
                    },
                ));
                count += 1;
            }
        }
    }
    for expected in [
        "STATIC/-/variant/metadata",
        "DEFAULT/-/variant/-",
        "DEFAULT/-/none/-",
        "TARGETING_MATCH/-/variant/-",
        "TARGETING_MATCH/-/variant/metadata",
        "DISABLED/FLAG_NOT_FOUND/none/metadata",
        "ERROR/PARSE_ERROR/none/-",
        "ERROR/GENERAL/none/-",
        "FLAG_NOT_FOUND/FLAG_NOT_FOUND/none/metadata",
    ] {
        assert!(
            outcomes.contains(expected),
            "{expected} not covered: {outcomes:?}"
        );
    }
    assert!(count > 1000, "only {count} results");
}

//! Golden evaluation results for the wrappers' tests.
//!
//! The WASM module returns binary results only, so the wrappers can't compare
//! them with a JSON result of the same module. They compare with
//! `tests/fixtures/evaluation-golden.jsonl` instead: the results of the core's
//! JSON path ([`FlagEvaluator::evaluate_flag`]) for every flag of every testbed
//! flag file, the evaluator flag files and the edge-case flags, against no
//! context and every context of `tests/fixtures/binary-result-contexts.json`,
//! plus one flag key that is not in the configuration.
//!
//! The file is JSON Lines, so a change shows up as one line per result. The
//! first line is a header: `{"description", "missingFlag", "contexts"}`,
//! `contexts[0]` being `null` (no context). Every other line is one result,
//! `{"path", "flag", "context", "result"}`, `context` indexing `contexts`; the
//! lines come in configuration order (as listed below), then by flag key, then
//! by context index.
//!
//! This test fails when the file differs from what the core returns now.
//! Regenerate it with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`
//! (also after a testbed bump).

use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::{json, Value};
use std::collections::HashSet;
use std::fs;
use std::path::{Path, PathBuf};

const GOLDEN: &str = "tests/fixtures/evaluation-golden.jsonl";

/// A flag key no configuration has: its result is `ERROR`/`FLAG_NOT_FOUND`, answered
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
    let mut paths: Vec<PathBuf> = Vec::new();
    for dir in [testbed("flags"), testbed("evaluator/flags")] {
        let mut files: Vec<PathBuf> = fs::read_dir(dir)
            .unwrap()
            .map(|e| e.unwrap().path())
            .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
            .collect();
        files.sort();
        paths.extend(files);
    }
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

/// The header, then one record per result (see the module documentation).
fn generate() -> Vec<Value> {
    let contexts = contexts();
    let mut lines = vec![json!({
        "description": "Expected evaluation results, generated from the Rust core by tests/golden_results_tests.rs (UPDATE_GOLDEN=1 regenerates). Every following line is the result for flag `flag` of configuration `path` against contexts[`context`]; contexts[0] is no context.",
        "missingFlag": MISSING_FLAG,
        "contexts": contexts,
    })];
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
        for key in keys {
            for (i, context) in contexts.iter().enumerate() {
                let context = if context.is_null() {
                    json!({})
                } else {
                    context.clone()
                };
                let result = serde_json::to_value(ev.evaluate_flag(&key, context)).unwrap();
                lines.push(json!({"path": path, "flag": key, "context": i, "result": result}));
            }
        }
    }
    lines
}

#[test]
fn golden_results_are_current() {
    let generated = generate();
    if std::env::var_os("UPDATE_GOLDEN").is_some() {
        let text: String = generated
            .iter()
            .map(|line| serde_json::to_string(line).unwrap() + "\n")
            .collect();
        fs::write(GOLDEN, text).unwrap();
        return;
    }
    let committed = fs::read_to_string(GOLDEN)
        .unwrap_or_else(|e| panic!("{GOLDEN}: {e}; generate it with UPDATE_GOLDEN=1"));
    let committed: Vec<Value> = committed
        .lines()
        .map(|line| serde_json::from_str(line).unwrap())
        .collect();
    let stale = "regenerate it with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`";
    for (i, (want, got)) in generated.iter().zip(&committed).enumerate() {
        assert!(
            want == got,
            "{GOLDEN} is out of date at line {}: {stale}\n committed: {got}\n generated: {want}",
            i + 1
        );
    }
    assert!(
        committed.len() == generated.len(),
        "{GOLDEN} has {} lines, the core gives {}: {stale}",
        committed.len(),
        generated.len()
    );
}

/// The reasons the core itself reports; any other is a `resolve` rule's.
const STANDARD_REASONS: [&str; 6] = [
    "STATIC",
    "DEFAULT",
    "TARGETING_MATCH",
    "DISABLED",
    "ERROR",
    "FALLBACK",
];

/// The golden results cover every outcome a wrapper must rebuild, so the
/// wrappers' tests can't pass vacuously.
#[test]
fn golden_results_cover_every_outcome() {
    let golden = generate();
    let mut outcomes = HashSet::new();
    let mut count = 0;
    for line in &golden[1..] {
        let result = &line["result"];
        let reason = result["reason"].as_str().unwrap();
        outcomes.insert(format!(
            "{}/{}/{}/{}",
            // A `resolve` rule's own reason.
            if STANDARD_REASONS.contains(&reason) {
                reason
            } else {
                "CUSTOM"
            },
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
    for expected in [
        "STATIC/-/variant/metadata",
        "DEFAULT/-/variant/-",
        "FALLBACK/-/none/-",
        "TARGETING_MATCH/-/variant/-",
        "TARGETING_MATCH/-/variant/metadata",
        "DISABLED/-/none/metadata",
        "ERROR/PARSE_ERROR/none/-",
        "ERROR/GENERAL/none/-",
        "ERROR/FLAG_NOT_FOUND/none/metadata",
        // `resolve` results with a rule reason and/or rule metadata: the
        // binary result's extras.
        "CUSTOM/-/variant/-",
        "CUSTOM/-/variant/metadata",
        "CUSTOM/-/none/-",
        "CUSTOM/-/none/metadata",
        "DISABLED/-/variant/metadata",
        "FALLBACK/-/variant/metadata",
        "ERROR/-/variant/metadata",
        "DEFAULT/-/variant/metadata",
        "FALLBACK/-/none/metadata",
    ] {
        assert!(
            outcomes.contains(expected),
            "{expected} not covered: {outcomes:?}"
        );
    }
    assert!(count > 1000, "only {count} results");
}

/// The wrappers answer static and disabled flags on the host from
/// `preEvaluated`, without a WASM call, so that entry must be the golden
/// result, from `update_state` and from `prepare_flags` (compile cache) alike.
/// A disabled flag's result is reason DISABLED with no error code, message
/// or variant, and its metadata.
#[test]
fn pre_evaluated_disabled_flag_is_the_golden_result() {
    let path = "tests/fixtures/binary-result-edge-flags.json";
    let config = fs::read_to_string(path).unwrap();
    let golden: Vec<Value> = fs::read_to_string(GOLDEN)
        .unwrap()
        .lines()
        .skip(1)
        .map(|line| serde_json::from_str::<Value>(line).unwrap())
        .filter(|line| line["path"] == path && line["flag"] == "disabled")
        .map(|line| line["result"].clone())
        .collect();
    assert_eq!(
        golden.len(),
        contexts().len(),
        "golden lines for {path} disabled"
    );
    let want = &golden[0];
    assert!(golden.iter().all(|g| g == want), "context-independent");
    assert_eq!(want["reason"], "DISABLED");
    assert!(want.get("errorCode").is_none(), "{want}");
    assert!(want.get("errorMessage").is_none(), "{want}");
    assert!(want.get("variant").is_none(), "{want}");
    assert!(want.get("flagMetadata").is_some(), "{want}");

    let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
    let update = ev.update_state(&config).unwrap();
    assert!(update.success, "{:?}", update.error);
    let pre = update.pre_evaluated.unwrap();
    assert_eq!(
        &serde_json::to_value(&pre["disabled"]).unwrap(),
        want,
        "update_state"
    );

    let prepared =
        flagd_evaluator::compile_cache::prepare_flags(&config, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let pre = prepared.update.pre_evaluated.unwrap();
    assert_eq!(
        &serde_json::to_value(&pre["disabled"]).unwrap(),
        want,
        "prepare_flags"
    );
}

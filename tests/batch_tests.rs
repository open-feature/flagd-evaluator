//! Batch evaluation (`eval_cached_batch_bin`, `evaluate_by_index_batch_bin`)
//! gives, flag for flag, what single evaluation gives: for every flag of the
//! golden configurations against no context and every fixture context.

use flagd_evaluator::compile_cache;
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::Value;
use std::fs;
use std::path::PathBuf;

const TIMESTAMP: i64 = 1_700_000_000;

/// The golden configurations (see tests/golden_results_tests.rs).
fn config_paths() -> Vec<PathBuf> {
    let mut paths = Vec::new();
    for dir in ["testbed/flags", "testbed/evaluator/flags"] {
        assert!(
            PathBuf::from(dir).exists(),
            "{dir} is missing: run `git submodule update --init testbed`"
        );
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
}

/// A context the core cannot parse: a value nested past the parser's depth
/// limit, under a key no rule reads.
fn deep_context() -> String {
    format!(
        r#"{{"tier": "gold", "other": {}1{}}}"#,
        "[".repeat(5000),
        "]".repeat(5000)
    )
}

/// No context (empty text), then every fixture context as JSON text, then
/// contexts the core rejects when parsing them.
fn contexts() -> Vec<String> {
    let text = fs::read_to_string("tests/fixtures/binary-result-contexts.json").unwrap();
    let mut contexts = vec![String::new()];
    contexts.extend(
        serde_json::from_str::<Vec<Value>>(&text)
            .unwrap()
            .iter()
            .map(Value::to_string),
    );
    contexts.push("{not json".to_string());
    contexts.push(deep_context());
    contexts
}

#[test]
fn index_batch_matches_single_evaluation() {
    let contexts = contexts();
    let mut compared = 0;
    for path in config_paths() {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let response = ev.update_state(&fs::read_to_string(&path).unwrap());
        assert!(response.success, "{}: {:?}", path.display(), response.error);
        let mut indices: Vec<u32> = response.flag_indices.unwrap().into_values().collect();
        indices.sort();
        indices.push(u32::MAX); // no flag at this index
        for context in &contexts {
            let batch = ev.evaluate_by_index_batch_bin(&indices, context, TIMESTAMP);
            assert_eq!(batch.len(), indices.len());
            for (index, got) in indices.iter().zip(&batch) {
                let want = ev.evaluate_flag_by_index_bin(*index, context, TIMESTAMP);
                assert_eq!(got, &want, "{} index {index} ctx {context}", path.display());
                compared += 1;
            }
        }
    }
    assert!(compared > 1000, "only {compared} compared");
}

#[test]
fn cached_batch_matches_single_evaluation() {
    let contexts = contexts();
    let mut compared = 0;
    compile_cache::clear_cache();
    for path in config_paths() {
        let config = fs::read_to_string(&path).unwrap();
        let prepared = compile_cache::prepare_flags(&config, ValidationMode::Permissive);
        assert!(prepared.update.success, "{}", path.display());
        let mut flags: Vec<_> = prepared.cache_flags.unwrap().into_values().collect();
        flags.sort_by_key(|f| f.hash);
        let mut hashes: Vec<u64> = flags.iter().map(|f| f.hash).collect();

        // Nothing cached yet: every hash is a miss.
        compile_cache::clear_cache();
        let batch = compile_cache::eval_cached_batch_bin(&hashes, "", TIMESTAMP);
        assert!(batch.iter().all(Option::is_none), "{}", path.display());
        for f in &flags {
            compile_cache::eval_compile_bin(f.hash, &f.payload, "", TIMESTAMP);
        }

        hashes.push(1); // never cached: a miss, whatever the context
        for context in &contexts {
            let batch = compile_cache::eval_cached_batch_bin(&hashes, context, TIMESTAMP);
            for (hash, got) in hashes.iter().zip(&batch) {
                let want = compile_cache::eval_cached_bin(*hash, context, TIMESTAMP);
                assert_eq!(got, &want, "{} ctx {context}", path.display());
                compared += 1;
            }
        }
    }
    assert!(compared > 500, "only {compared} compared");
}

#[test]
fn cached_batch_reports_misses_in_place() {
    compile_cache::clear_cache();
    let config = r#"{"flags": {"t": {"state": "ENABLED", "defaultVariant": "off",
        "variants": {"on": true, "off": false},
        "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", null]}}}}"#;
    let prepared = compile_cache::prepare_flags(config, ValidationMode::Strict);
    let f = &prepared.cache_flags.unwrap()["t"];
    compile_cache::eval_compile_bin(f.hash, &f.payload, "", TIMESTAMP);
    let got =
        compile_cache::eval_cached_batch_bin(&[1, f.hash, 2], r#"{"tier":"gold"}"#, TIMESTAMP);
    assert!(got[0].is_none() && got[2].is_none());
    assert_eq!(
        got[1],
        compile_cache::eval_cached_bin(f.hash, r#"{"tier":"gold"}"#, TIMESTAMP)
    );
    assert!(compile_cache::eval_cached_batch_bin(&[], "", TIMESTAMP).is_empty());
}

#[test]
fn batch_context_errors_match_single_evaluation() {
    let mut ev = FlagEvaluator::new(ValidationMode::Strict);
    let config = r#"{"flags": {
        "a": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
              "targeting": {"if": [{"var": "x"}, "on", "off"]}},
        "b": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": "1", "off": "0"},
              "targeting": {"if": [{"var": "y"}, "off", null]}}}}"#;
    assert!(ev.update_state(config).success);
    for context in ["{not json", "[1,", "\"unterminated"] {
        let batch = ev.evaluate_by_index_batch_bin(&[0, 1], context, TIMESTAMP);
        for (i, got) in batch.iter().enumerate() {
            let want = ev.evaluate_flag_by_index_bin(i as u32, context, TIMESTAMP);
            assert_eq!(got, &want);
            assert!(got.message.is_some());
        }
    }
    // Without a configuration, as for single evaluations.
    let empty = FlagEvaluator::new(ValidationMode::Strict);
    let batch = empty.evaluate_by_index_batch_bin(&[0, 7], "{}", TIMESTAMP);
    for (i, got) in batch.iter().enumerate() {
        assert_eq!(
            got,
            &empty.evaluate_flag_by_index_bin([0, 7][i], "{}", TIMESTAMP)
        );
    }
}

/// A wide context (#357), sent in the host's order, is sorted once the
/// batch's rules read enough of it: every flag, before and after the sort,
/// still gets what a single evaluation gives, for keys that are present,
/// absent, nested and `$flagd.*`, with a caller's `$flagd` replaced.
#[test]
fn wide_unsorted_batch_context_matches_single_evaluation() {
    let mut ev = FlagEvaluator::new(ValidationMode::Strict);
    let config = r#"{"flags": {
        "hit": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                "targeting": {"if": [{"==": [{"var": "k07"}, 7]}, "on", "off"]}},
        "miss": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                 "targeting": {"if": [{"var": "absent"}, "on", "off"]}},
        "nested": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                   "targeting": {"if": [{"==": [{"var": "user.tier"}, "gold"]}, "on", "off"]}},
        "flagd": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                  "targeting": {"if": [{"and": [
                      {"==": [{"var": "$flagd.flagKey"}, "flagd"]},
                      {"==": [{"var": "$flagd.timestamp"}, 1700000000]}]}, "on", "off"]}},
        "split": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                  "targeting": {"fractional": [["on", 50], ["off", 50]]}}}}"#;
    // "many" reads 64 keys: from it on, the batch sorts the context.
    let many: Vec<String> = (0..64)
        .map(|i| format!(r#"{{"!=":[{{"var":"k{i:02}"}},-1]}}"#))
        .collect();
    let many = format!(
        r#""many": {{"state": "ENABLED", "defaultVariant": "off", "variants": {{"on": true, "off": false}},
                    "targeting": {{"if": [{{"and": [{}]}}, "on", "off"]}}}},"#,
        many.join(",")
    );
    let config = config.replacen(r#"{"flags": {"#, &format!(r#"{{"flags": {{{many}"#), 1);
    let response = ev.update_state(&config);
    assert!(response.success, "{:?}", response.error);
    let index = response.flag_indices.unwrap();
    // Cheap flags before "many" see the context unsorted, after it sorted.
    let indices: Vec<u32> = [
        "hit", "miss", "many", "nested", "flagd", "split", "hit", "miss",
    ]
    .iter()
    .map(|key| index[*key])
    .collect();
    // Keys in reverse order, a caller's `$flagd`, a nested object.
    let mut pairs: Vec<String> = (0..64).rev().map(|i| format!(r#""k{i:02}":{i}"#)).collect();
    pairs.insert(
        10,
        r#""$flagd":{"flagKey":"spoofed","timestamp":1}"#.to_string(),
    );
    pairs.insert(20, r#""user":{"tier":"gold"}"#.to_string());
    pairs.push(r#""targetingKey":"u-357""#.to_string());
    let context = format!("{{{}}}", pairs.join(","));
    let batch = ev.evaluate_by_index_batch_bin(&indices, &context, TIMESTAMP);
    for (index, got) in indices.iter().zip(&batch) {
        let want = ev.evaluate_flag_by_index_bin(*index, &context, TIMESTAMP);
        assert_eq!(got, &want, "index {index}");
        assert!(got.message.is_none(), "index {index}: {:?}", got.message);
    }
}

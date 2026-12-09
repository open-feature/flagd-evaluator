//! Prototype (#135): `$flagd` out of band. The host sends the context without
//! `$flagd` and passes the timestamp; the core enriches. The results must equal
//! today's path, where the host writes `$flagd` into the context JSON, and the
//! golden results.

use flagd_evaluator::binary_result::{self, VariantTableEntry};
use flagd_evaluator::compile_cache;
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::fs;
use std::time::{SystemTime, UNIX_EPOCH};

const TS: i64 = 1_700_000_000;

fn now() -> i64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_secs() as i64
}

fn contexts() -> Vec<Value> {
    let text = fs::read_to_string("tests/fixtures/binary-result-contexts.json").unwrap();
    serde_json::from_str(&text).unwrap()
}

/// Today's host context: `targetingKey` defaulted, `$flagd` written by the host.
fn host_enriched(context: &Value, flag_key: &str, ts: i64) -> String {
    let mut m = context.as_object().cloned().unwrap_or_default();
    m.entry("targetingKey")
        .or_insert_with(|| Value::String(String::new()));
    m.insert(
        "$flagd".into(),
        json!({"flagKey": flag_key, "timestamp": ts}),
    );
    Value::Object(m).to_string()
}

/// (context sent on the new path, the same context on today's path).
fn pairs(flag_key: &str) -> Vec<(String, String)> {
    let mut out = vec![(String::new(), host_enriched(&json!({}), flag_key, TS))];
    for c in contexts() {
        out.push((c.to_string(), host_enriched(&c, flag_key, TS)));
        // A caller's `$flagd` is replaced.
        let mut spoofed = c.as_object().cloned().unwrap_or_default();
        spoofed.insert("$flagd".into(), json!({"flagKey": "other", "timestamp": 1}));
        out.push((
            Value::Object(spoofed).to_string(),
            host_enriched(&c, flag_key, TS),
        ));
    }
    // Non-object contexts count as empty; malformed JSON is the same error.
    out.push(("[1, 2]".into(), host_enriched(&json!({}), flag_key, TS)));
    out.push(("{not json".into(), "{not json".into()));
    out
}

fn configs() -> Vec<(String, String)> {
    let mut paths: Vec<_> = fs::read_dir("testbed/flags")
        .expect("testbed checked out")
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
        .collect();
    paths.sort();
    paths.push("testbed/evaluator/flags/testkit-flags.json".into());
    paths.push("tests/fixtures/binary-result-edge-flags.json".into());
    paths
        .into_iter()
        .map(|p| {
            (
                p.to_str().unwrap().replace('\\', "/"),
                fs::read_to_string(&p).unwrap(),
            )
        })
        .collect()
}

#[test]
fn indexed_results_match_the_host_enriched_path() {
    let mut checked = 0;
    for (name, config) in configs() {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let response = ev.update_state(&config).unwrap();
        assert!(response.success, "{name}");
        for (key, index) in response.flag_indices.unwrap_or_default() {
            for (new, old) in pairs(&key) {
                let a = ev.evaluate_flag_by_index_bin_ts(index, &new, TS);
                let b = ev.evaluate_flag_by_index_bin(index, &old);
                assert_eq!(a, b, "{name} {key} new={new} old={old}");
                checked += 1;
            }
        }
    }
    assert!(checked > 1000, "only {checked}");
}

#[test]
fn compile_cache_results_match_the_host_enriched_path() {
    for (name, config) in configs() {
        let prepared = compile_cache::prepare_flags(&config, ValidationMode::Permissive);
        assert!(prepared.update.success, "{name}");
        for (key, flag) in prepared.cache_flags.unwrap_or_default() {
            for (i, (new, old)) in pairs(&key).into_iter().enumerate() {
                let (a, b) = if i == 0 {
                    compile_cache::clear_cache();
                    let a = compile_cache::eval_compile_bin_ts(flag.hash, &flag.payload, &new, TS);
                    compile_cache::clear_cache();
                    let b = compile_cache::eval_compile_bin(flag.hash, &flag.payload, &old);
                    (a, b)
                } else {
                    (
                        compile_cache::eval_cached_bin_ts(flag.hash, &new, TS).unwrap(),
                        compile_cache::eval_cached_bin(flag.hash, &old).unwrap(),
                    )
                };
                assert_eq!(a, b, "{name} {key} new={new}");
            }
        }
    }
}

/// Every golden result, evaluated through the new path the way a host would
/// (context without `$flagd`, the current time as the argument), and rebuilt
/// from the binary result and the variant table.
#[test]
fn golden_results_through_the_new_path() {
    let text = fs::read_to_string("tests/fixtures/evaluation-golden.jsonl").unwrap();
    let mut lines = text
        .lines()
        .map(|l| serde_json::from_str::<Value>(l).unwrap());
    let header = lines.next().unwrap();
    let contexts = header["contexts"].as_array().unwrap().clone();
    let missing = header["missingFlag"].as_str().unwrap().to_string();
    let mut current: Option<(String, FlagEvaluator, Map<String, Value>)> = None;
    let mut checked = 0;
    for line in lines {
        let path = line["path"].as_str().unwrap();
        let flag = line["flag"].as_str().unwrap();
        if flag == missing {
            continue; // answered on the host
        }
        if current.as_ref().map(|c| c.0.as_str()) != Some(path) {
            let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
            let r = ev.update_state(&fs::read_to_string(path).unwrap()).unwrap();
            let indices: Map<String, Value> = r
                .flag_indices
                .unwrap()
                .into_iter()
                .map(|(k, v)| (k, json!(v)))
                .collect();
            current = Some((path.to_string(), ev, indices));
        }
        let (_, ev, indices) = current.as_ref().unwrap();
        let index = indices[flag].as_u64().unwrap() as u32;
        let context = &contexts[line["context"].as_u64().unwrap() as usize];
        let text = if context.is_null() {
            String::new()
        } else {
            context.to_string()
        };
        let bin = ev.evaluate_flag_by_index_bin_ts(index, &text, now());
        let table = ev.variant_table();
        let entry: &VariantTableEntry<'_> = &table[index as usize];
        let rebuilt = binary_result::decode(bin.code, bin.message.as_deref(), entry).unwrap();
        assert_eq!(
            serde_json::to_value(&rebuilt).unwrap(),
            line["result"],
            "{path} {flag} {text}"
        );
        checked += 1;
    }
    assert!(checked > 1000, "only {checked}");
}

//! `$flagd` is injected by the core (#135): hosts send the context without
//! `$flagd` and pass the timestamp. The binary path must give what the JSON
//! path gives for the same context enriched up front (`targetingKey`
//! defaulted, `$flagd` set), replace a caller's `$flagd`, and reproduce the
//! golden results.

use flagd_evaluator::binary_result::{self, VariantTableEntry};
use flagd_evaluator::compile_cache;
use flagd_evaluator::{EvaluationResult, FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::fs;
use std::path::PathBuf;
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

/// The context enriched up front: `targetingKey` defaulted, `$flagd` set. The
/// JSON path uses it as given.
fn host_enriched(context: &Value, flag_key: &str) -> String {
    let mut m = context.as_object().cloned().unwrap_or_default();
    m.entry("targetingKey")
        .or_insert_with(|| Value::String(String::new()));
    m.insert(
        "$flagd".into(),
        json!({"flagKey": flag_key, "timestamp": TS}),
    );
    Value::Object(m).to_string()
}

/// (context as a host sends it, the same context enriched up front).
fn pairs(flag_key: &str) -> Vec<(String, String)> {
    let mut out = vec![(String::new(), host_enriched(&json!({}), flag_key))];
    for c in contexts() {
        out.push((c.to_string(), host_enriched(&c, flag_key)));
        // A caller's `$flagd` is replaced.
        let mut spoofed = c.as_object().cloned().unwrap_or_default();
        spoofed.insert("$flagd".into(), json!({"flagKey": "other", "timestamp": 1}));
        out.push((
            Value::Object(spoofed).to_string(),
            host_enriched(&c, flag_key),
        ));
    }
    // A non-object context counts as empty; malformed JSON is the same error.
    out.push(("[1, 2]".into(), host_enriched(&json!({}), flag_key)));
    out.push(("{not json".into(), "{not json".into()));
    out
}

fn configs() -> Vec<(String, String)> {
    let mut paths: Vec<PathBuf> = Vec::new();
    for dir in ["testbed/flags", "testbed/evaluator/flags"] {
        let mut files: Vec<PathBuf> = fs::read_dir(dir)
            .expect("testbed checked out")
            .map(|e| e.unwrap().path())
            .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
            .collect();
        files.sort();
        paths.extend(files);
    }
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

fn rebuilt(bin: &binary_result::BinaryResult, entry: &VariantTableEntry<'_>) -> Value {
    let r = binary_result::decode(bin.code, bin.message.as_deref(), entry)
        .unwrap_or_else(|| panic!("code {:#010x} does not decode", bin.code));
    serde_json::to_value(r).unwrap()
}

fn as_json(r: &EvaluationResult) -> Value {
    serde_json::to_value(r).unwrap()
}

#[test]
fn indexed_results_match_the_host_enriched_json_path() {
    let mut checked = 0;
    for (name, config) in configs() {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let response = ev.update_state(&config).unwrap();
        assert!(response.success, "{name}");
        let table = ev.variant_table();
        for (key, index) in response.flag_indices.unwrap_or_default() {
            let entry = &table[index as usize];
            for (new, old) in pairs(&key) {
                let bin = ev.evaluate_flag_by_index_bin(index, &new, TS);
                let json = ev.evaluate_flag_by_index_str(index, &old);
                assert_eq!(rebuilt(&bin, entry), as_json(&json), "{name} {key} {new}");
                checked += 1;
            }
        }
    }
    assert!(checked > 1000, "only {checked}");
}

#[test]
fn compile_cache_results_match_the_host_enriched_json_path() {
    for (name, config) in configs() {
        let prepared = compile_cache::prepare_flags(&config, ValidationMode::Permissive);
        assert!(prepared.update.success, "{name}");
        // The host-enriched JSON path of the stateful evaluator, same flags.
        let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
        let indices = stateful
            .update_state(&config)
            .unwrap()
            .flag_indices
            .unwrap();
        for (key, flag) in prepared.cache_flags.unwrap_or_default() {
            let payload: Value = serde_json::from_str(&flag.payload).unwrap();
            let variants: Vec<(String, Value)> = payload["variants"]
                .as_object()
                .unwrap()
                .iter()
                .map(|(k, v)| (k.clone(), v.clone()))
                .collect();
            let metadata: Map<String, Value> = payload["metadata"].as_object().unwrap().clone();
            let entry = VariantTableEntry {
                key: &key,
                variants: variants.iter().map(|(k, v)| (k.as_str(), v)).collect(),
                flag_metadata: if metadata.is_empty() {
                    None
                } else {
                    Some(metadata.into_iter().collect())
                },
            };
            for (i, (new, old)) in pairs(&key).into_iter().enumerate() {
                let json = stateful.evaluate_flag_by_index_str(indices[&key], &old);
                let bin = if i == 0 {
                    compile_cache::clear_cache();
                    compile_cache::eval_compile_bin(flag.hash, &flag.payload, &new, TS)
                } else {
                    compile_cache::eval_cached_bin(flag.hash, &new, TS).unwrap()
                };
                assert_eq!(rebuilt(&bin, &entry), as_json(&json), "{name} {key} {new}");
            }
        }
    }
}

/// Every golden result, evaluated the way a host does (context without
/// `$flagd`, the current time as the argument), rebuilt from the binary
/// result and the variant table.
#[test]
fn golden_results_through_the_binary_path() {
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
        let bin = ev.evaluate_flag_by_index_bin(index, &text, now());
        let table = ev.variant_table();
        assert_eq!(
            rebuilt(&bin, &table[index as usize]),
            line["result"],
            "{path} {flag} {text}"
        );
        checked += 1;
    }
    assert!(checked > 1000, "only {checked}");
}

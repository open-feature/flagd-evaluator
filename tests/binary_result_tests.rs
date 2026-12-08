//! Parity of the binary evaluation result with the JSON result.
//!
//! For every flag of every testbed flag file (plus edge-case flags) and every
//! context in `tests/fixtures/binary-result-contexts.json`, the result a host
//! rebuilds from the binary code and the variant table must equal the JSON
//! result of the same evaluation. Covers the indexed path
//! (`evaluate_flag_by_index_bin` vs `evaluate_flag_by_index_str`), the WASM
//! exports, and the compile-cache path (`eval_*_bin` vs `eval_*`).

use flagd_evaluator::binary_result::{self, VariantTableEntry};
use flagd_evaluator::compile_cache;
use flagd_evaluator::{EvaluationResult, FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};

fn testbed(relative: &str) -> PathBuf {
    let path = Path::new("testbed").join(relative);
    assert!(
        path.exists(),
        "{} is missing: run `git submodule update --init testbed`",
        path.display()
    );
    path
}

/// Flag configurations: every testbed flag file, the evaluator testkit flags,
/// and the edge cases below.
fn configs() -> Vec<(String, String)> {
    let mut paths: Vec<PathBuf> = fs::read_dir(testbed("flags"))
        .unwrap()
        .map(|e| e.unwrap().path())
        .filter(|p| p.extension().and_then(|e| e.to_str()) == Some("json"))
        .collect();
    paths.sort();
    paths.push(testbed("evaluator/flags/testkit-flags.json"));
    let mut configs: Vec<(String, String)> = paths
        .into_iter()
        .map(|p| (p.display().to_string(), fs::read_to_string(&p).unwrap()))
        .collect();
    configs.push(("edge cases".into(), edge_case_config().to_string()));
    configs
}

/// Flags for the cases the testbed may not cover.
fn edge_case_config() -> Value {
    json!({
        "metadata": {"flagSetId": "edge", "version": 3, "$internal": "hidden"},
        "flags": {
            "disabled": {
                "state": "DISABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "on",
                "metadata": {"owner": "a"}
            },
            "static-no-default": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false}
            },
            "targeting-null-no-default": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", null]}
            },
            "targeting-null-default": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", null]}
            },
            "unknown-variant": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "nope", "on"]}
            },
            "empty-variant-default": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "", "on"]}
            },
            "empty-variant-no-default": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "", "on"]}
            },
            "non-string-variant-names": {
                "state": "ENABLED",
                "variants": {"1": "one", "true": "yes", "2.5": "two and a half"},
                "defaultVariant": "1",
                "targeting": {"if": [
                    {"==": [{"var": "tier"}, "premium"]}, true,
                    {"if": [{"==": [{"var": "tier"}, "basic"]}, 2.5, 1]}
                ]}
            },
            "objects-and-metadata": {
                "state": "ENABLED",
                "variants": {
                    "a": {"nested": {"list": [1, 2.5, "x", null], "deep": {"k": true}}},
                    "b": [1, 2, 3],
                    "z": null,
                    "big": 12345678901234567890u64,
                    "neg": -1.5e300
                },
                "defaultVariant": "a",
                "metadata": {"owner": "b", "version": 7, "flagSetId": "override"},
                "targeting": {"if": [
                    {"==": [{"var": "tier"}, "premium"]}, "b",
                    {"if": [{"==": [{"var": "tier"}, "basic"]}, "big",
                        {"if": [{"==": [{"var": "color"}, "red"]}, "z", "neg"]}]}
                ]}
            },
            "unicode-variants": {
                "state": "ENABLED",
                "variants": {"\u{e9}": 1, "\u{1F600}": 2, "\u{FF21}": 3, "Z": 4},
                "defaultVariant": "Z",
                "targeting": {"if": [
                    {"==": [{"var": "tier"}, "premium"]}, "\u{1F600}",
                    {"if": [{"==": [{"var": "tier"}, "basic"]}, "\u{FF21}", "\u{e9}"]}
                ]}
            },
            "fractional": {
                "state": "ENABLED",
                "variants": {"red": "r", "blue": "b", "green": "g"},
                "defaultVariant": "red",
                "targeting": {"fractional": [["red", 33], ["blue", 33], ["green", 34]]}
            },
            "full-context": {
                "state": "ENABLED",
                "variants": {"some": 1, "none": 0},
                "defaultVariant": "none",
                "targeting": {"if": [{"var": ""}, "some", "none"]}
            },
            "operator-error": {
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": {"throw": "boom"}
            }
        }
    })
}

fn contexts() -> Vec<Value> {
    let text = fs::read_to_string("tests/fixtures/binary-result-contexts.json").unwrap();
    serde_json::from_str(&text).unwrap()
}

/// The context texts sent per flag: as given (enriched by the evaluator),
/// host-enriched with `$flagd` like the WASM wrappers, empty, and malformed.
fn context_texts(flag_key: &str) -> Vec<String> {
    let mut texts = vec![String::new(), "{not json".to_string(), "[1, 2]".to_string()];
    for context in contexts() {
        texts.push(context.to_string());
        let mut enriched = context.as_object().cloned().unwrap_or_default();
        enriched
            .entry("targetingKey")
            .or_insert_with(|| Value::String(String::new()));
        enriched.insert(
            "$flagd".into(),
            json!({"flagKey": flag_key, "timestamp": 1_700_000_000}),
        );
        texts.push(Value::Object(enriched).to_string());
    }
    texts
}

/// The result as JSON, the form hosts compare (metadata maps compare
/// regardless of order).
fn as_json(result: &EvaluationResult) -> Value {
    serde_json::to_value(result).unwrap()
}

fn assert_parity(
    what: &str,
    json_result: &EvaluationResult,
    bin: &binary_result::BinaryResult,
    entry: &VariantTableEntry<'_>,
) {
    let rebuilt = binary_result::decode(bin.code, bin.message.as_deref(), entry)
        .unwrap_or_else(|| panic!("{what}: code {:#010x} does not decode", bin.code));
    assert_eq!(
        as_json(&rebuilt),
        as_json(json_result),
        "{what}: code {:#010x}",
        bin.code
    );
}

#[test]
fn indexed_binary_results_match_json_results() {
    let mut checked = 0;
    let mut reasons = HashMap::new();
    for (name, config) in configs() {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let response = ev.update_state(&config).unwrap();
        assert!(response.success, "{name}: {:?}", response.error);
        let table = ev.variant_table();
        let indices = response.flag_indices.unwrap_or_default();
        assert_eq!(table.len(), indices.len(), "{name}");
        for (key, index) in indices {
            let entry = &table[index as usize];
            assert_eq!(entry.key, key);
            for context in context_texts(&key) {
                let json_result = ev.evaluate_flag_by_index_str(index, &context);
                let bin = ev.evaluate_flag_by_index_bin(index, &context);
                assert_parity(
                    &format!("{name} {key} {context}"),
                    &json_result,
                    &bin,
                    entry,
                );
                *reasons
                    .entry(format!(
                        "{:?}/{:?}/{}",
                        json_result.reason,
                        json_result.error_code,
                        json_result.variant.is_some()
                    ))
                    .or_insert(0) += 1;
                checked += 1;
            }
        }
        // An index past the flags.
        let past = table.len() as u32;
        let json_result = ev.evaluate_flag_by_index_str(past, "{}");
        let bin = ev.evaluate_flag_by_index_bin(past, "{}");
        let empty = VariantTableEntry {
            key: "",
            variants: vec![],
            flag_metadata: None,
        };
        assert_parity(&format!("{name} past the end"), &json_result, &bin, &empty);
    }
    // Every outcome the binary result must carry was exercised.
    for expected in [
        "Static/None/true",
        "Default/None/true",
        "Default/None/false",
        "TargetingMatch/None/true",
        "Disabled/Some(FlagNotFound)/false",
        "Error/Some(ParseError)/false",
        "Error/Some(General)/false",
    ] {
        assert!(
            reasons.contains_key(expected),
            "{expected} not exercised: {reasons:?}"
        );
    }
    assert!(checked > 1000, "only {checked} evaluations");
}

#[test]
fn variant_table_lists_sorted_variants_and_merged_metadata() {
    let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
    assert!(ev.variant_table().is_empty());
    let response = ev.update_state(&edge_case_config().to_string()).unwrap();
    assert!(response.success, "{:?}", response.error);
    let table = serde_json::to_value(ev.variant_table()).unwrap();
    let entry = table
        .as_array()
        .unwrap()
        .iter()
        .find(|e| e["key"] == "objects-and-metadata")
        .unwrap();
    assert_eq!(
        entry["variants"],
        json!([
            ["a", {"nested": {"list": [1, 2.5, "x", null], "deep": {"k": true}}}],
            ["b", [1, 2, 3]],
            ["big", 12345678901234567890u64],
            ["neg", -1.5e300],
            ["z", null]
        ])
    );
    assert_eq!(
        entry["flagMetadata"],
        json!({"flagSetId": "override", "version": 7, "owner": "b"}),
        "flag metadata wins, $-keys of the flag set are dropped"
    );
    let unicode = table
        .as_array()
        .unwrap()
        .iter()
        .find(|e| e["key"] == "unicode-variants")
        .unwrap();
    let names: Vec<&str> = unicode["variants"]
        .as_array()
        .unwrap()
        .iter()
        .map(|v| v[0].as_str().unwrap())
        .collect();
    // UTF-8 byte order: U+FF21 (EF BC A1) sorts before U+1F600 (F0 9F 98 80),
    // unlike UTF-16 order.
    assert_eq!(names, ["Z", "\u{e9}", "\u{FF21}", "\u{1F600}"]);
    ev.clear_state();
    assert!(ev.variant_table().is_empty());
}

#[test]
fn compile_cache_binary_results_match_json_results() {
    for (name, config) in configs() {
        let prepared = compile_cache::prepare_flags(&config, ValidationMode::Permissive);
        assert!(
            prepared.update.success,
            "{name}: {:?}",
            prepared.update.error
        );
        compile_cache::clear_cache();
        for (key, flag) in prepared.cache_flags.unwrap_or_default() {
            // The host builds the table entry from the payload: `variants`
            // in payload order (sorted), `metadata` absent when empty.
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
            let miss = compile_cache::eval_cached_bin(flag.hash, "{}");
            assert!(miss.is_none(), "{name} {key}: cached before compile");
            for (i, context) in context_texts(&key).into_iter().enumerate() {
                let what = format!("{name} {key} {context}");
                let (json_result, bin) = if i == 0 {
                    compile_cache::clear_cache();
                    let bin = compile_cache::eval_compile_bin(flag.hash, &flag.payload, &context);
                    compile_cache::clear_cache();
                    let json = compile_cache::eval_compile(flag.hash, &flag.payload, &context);
                    (json, bin)
                } else {
                    (
                        compile_cache::eval_cached(flag.hash, &context).unwrap(),
                        compile_cache::eval_cached_bin(flag.hash, &context).unwrap(),
                    )
                };
                assert_parity(&what, &json_result, &bin, &entry);
            }
        }
    }
}

#[test]
fn compile_errors_have_binary_results() {
    let json_result = compile_cache::eval_compile(1, "{not a flag", "{}");
    let bin = compile_cache::eval_compile_bin(1, "{not a flag", "{}");
    let empty = VariantTableEntry {
        key: "",
        variants: vec![],
        flag_metadata: None,
    };
    assert_parity("bad payload", &json_result, &bin, &empty);
}

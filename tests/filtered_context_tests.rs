//! Parity tests for context filtering in the native Rust API.
//!
//! `FlagEvaluator` keeps only the context keys a flag's targeting rule reads
//! (plus `targetingKey` and the `$flagd` enrichment) before evaluating it.
//! These tests check that this gives exactly the same results as evaluating
//! against the full context.
//!
//! The full-context path is forced by wrapping each targeting rule in a dead
//! branch that reads the whole context (`{"var": ""}`): the required keys of
//! the flag are then unknown, so the evaluator uses the entire context, while
//! the evaluation result is unchanged.
//!
//! Modelled on `python/tests/test_filtered_context.py`.

use flagd_evaluator::{EvaluationResult, FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::collections::BTreeSet;

fn force_full_context(rule: Value) -> Value {
    json!({
        "if": [
            {"==": [{"var": "__force_full_context__"}, "__never__"]},
            {"var": ""},
            rule
        ]
    })
}

fn bool_variants() -> Value {
    json!({"on": true, "off": false})
}

fn str_variants() -> Value {
    json!({"a": "val-a", "b": "val-b", "c": "val-c"})
}

/// Flags whose targeting reads the context in ways the key extraction cannot
/// determine statically. They are always evaluated against the full context.
const FULL_CONTEXT_FLAGS: &[&str] = &["dynamic_var", "dynamic_missing", "val_whole_context"];

fn flags() -> Vec<(&'static str, Value)> {
    vec![
        (
            "static",
            json!({"state": "ENABLED", "variants": bool_variants(), "defaultVariant": "on"}),
        ),
        (
            "disabled",
            json!({"state": "DISABLED", "variants": bool_variants(), "defaultVariant": "on"}),
        ),
        (
            "equals",
            json!({
                "variants": bool_variants(),
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", "off"]}
            }),
        ),
        (
            "nested",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [
                    {"==": [{"var": "user.profile.tier"}, "gold"]},
                    "b",
                    {"if": [{"==": [{"var": "items.1"}, "x"]}, "c", "a"]}
                ]}
            }),
        ),
        (
            "var_default",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"in": [{"var": ["country", "US"]}, ["DE", "AT"]]}, "b", "c"]}
            }),
        ),
        (
            "fractional",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"fractional": [["a", 34], ["b", 33], ["c", 33]]}
            }),
        ),
        (
            "fractional_by_email",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"fractional": [
                    {"cat": [{"var": "$flagd.flagKey"}, {"var": "email"}]},
                    ["a", 50],
                    ["b", 50]
                ]}
            }),
        ),
        (
            "semver",
            json!({
                "variants": bool_variants(),
                "defaultVariant": "off",
                "targeting": {"if": [{"sem_ver": [{"var": "version"}, ">=", "2.0.0"]}, "on", "off"]}
            }),
        ),
        (
            "string_ops",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [
                    {"starts_with": [{"var": "email"}, "admin"]},
                    "b",
                    {"ends_with": [{"var": "email"}, "@example.com"]},
                    "c",
                    "a"
                ]}
            }),
        ),
        (
            "flagd_props",
            json!({
                "variants": bool_variants(),
                "defaultVariant": "off",
                "targeting": {"if": [
                    {"and": [
                        {"==": [{"var": "$flagd.flagKey"}, "flagd_props"]},
                        {">": [{"var": "$flagd.timestamp"}, 0]}
                    ]},
                    "on",
                    "off"
                ]}
            }),
        ),
        (
            "flagd_prefixed_user_key",
            json!({
                "variants": bool_variants(),
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "$flagdUser"}, "yes"]}, "on", "off"]}
            }),
        ),
        (
            "targeting_key_rule",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [
                    {"==": [{"var": "targetingKey"}, ""]},
                    "c",
                    {"==": [{"var": "targetingKey"}, "user-1"]},
                    "b",
                    "a"
                ]}
            }),
        ),
        (
            "int_flag",
            json!({
                "variants": {"low": 1, "high": 100},
                "defaultVariant": "low",
                "targeting": {"if": [{">": [{"var": "age"}, 18]}, "high", "low"]}
            }),
        ),
        (
            "float_flag",
            json!({
                "variants": {"low": 0.5, "high": 2.5},
                "defaultVariant": "low",
                "targeting": {"if": [{"<": [{"var": "score"}, 0.3]}, "high", "low"]}
            }),
        ),
        (
            "object_flag",
            json!({
                "variants": {"x": {"color": "red"}, "y": {"color": "blue", "size": [1, 2]}},
                "defaultVariant": "x",
                "targeting": {"if": [{"var": "flags.beta"}, "y", "x"]}
            }),
        ),
        (
            "null_result",
            json!({
                "variants": str_variants(),
                "defaultVariant": "b",
                "targeting": {"if": [{"var": "does_not_exist"}, "a", null]}
            }),
        ),
        (
            "unknown_variant",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"var": "tier"}, "no-such-variant", "a"]}
            }),
        ),
        (
            "with_metadata",
            json!({
                "variants": bool_variants(),
                "defaultVariant": "off",
                "metadata": {"team": "core", "version": 3},
                "targeting": {"if": [{"==": [{"var": "country"}, "DE"]}, "on", "off"]}
            }),
        ),
        // Regression: dynamic var paths were skipped by the key extraction.
        (
            "dynamic_var",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"==": [{"var": {"var": "which"}}, 1]}, "b", "a"]}
            }),
        ),
        // Regression: missing / missing_some key names were not counted as required.
        (
            "missing",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"missing": ["x", "y"]}, "a", "b"]}
            }),
        ),
        (
            "missing_nested",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"missing": [["user.profile.tier", "items.1"]]}, "a", "b"]}
            }),
        ),
        (
            "missing_some",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"missing_some": [1, ["x", "y"]]}, "a", "b"]}
            }),
        ),
        (
            "dynamic_missing",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"missing": {"var": "keys"}}, "a", "b"]}
            }),
        ),
        // val and exists treat "user.tier" as one literal key.
        (
            "val_literal_key",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"==": [{"val": "user.tier"}, "gold"]}, "b", "a"]}
            }),
        ),
        (
            "val_path",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"==": [{"val": ["user", "profile", "tier"]}, "gold"]}, "b", "a"]}
            }),
        ),
        (
            "exists_literal_key",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"exists": "user.tier"}, "b", "a"]}
            }),
        ),
        (
            "val_whole_context",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [{"in": ["x", {"val": ""}]}, "b", "a"]}
            }),
        ),
        // $ref to shared $evaluators is resolved before key extraction.
        (
            "ref_evaluator",
            json!({
                "variants": str_variants(),
                "defaultVariant": "a",
                "targeting": {"if": [
                    {"$ref": "isPremium"},
                    "b",
                    {"$ref": "isGermanAdmin"},
                    "c",
                    "a"
                ]}
            }),
        ),
    ]
}

fn config(transform: fn(Value) -> Value) -> String {
    let mut flag_map = Map::new();
    for (key, mut flag) in flags() {
        let obj = flag.as_object_mut().unwrap();
        obj.entry("state").or_insert(json!("ENABLED"));
        if let Some(targeting) = obj.remove("targeting") {
            obj.insert("targeting".to_string(), transform(targeting));
        }
        flag_map.insert(key.to_string(), flag);
    }
    json!({
        "flags": flag_map,
        "metadata": {"flagSetId": "parity", "owner": "tests"},
        "$evaluators": {
            "isPremium": {"==": [{"var": "tier"}, "premium"]},
            "isGermanAdmin": {"and": [
                {"==": [{"var": "country"}, "DE"]},
                {"starts_with": [{"var": "email"}, "admin"]}
            ]}
        }
    })
    .to_string()
}

fn targeting_flags() -> BTreeSet<String> {
    flags()
        .into_iter()
        .filter(|(_, flag)| flag.get("targeting").is_some())
        .map(|(key, _)| key.to_string())
        .collect()
}

/// Returns (filtered, full): the same flags, with required keys known for the
/// first and unknown for the second.
fn evaluators() -> (FlagEvaluator, FlagEvaluator) {
    let mut filtered = FlagEvaluator::new(ValidationMode::Permissive);
    let filtered_resp = filtered.update_state(&config(|rule| rule)).unwrap();
    assert!(filtered_resp.success, "{:?}", filtered_resp.error);

    let mut full = FlagEvaluator::new(ValidationMode::Permissive);
    let full_resp = full.update_state(&config(force_full_context)).unwrap();
    assert!(full_resp.success, "{:?}", full_resp.error);

    // Sanity: the filtered evaluator knows the required keys of every targeting
    // flag except those that need the full context; the full evaluator knows none.
    let known: BTreeSet<String> = filtered_resp
        .required_context_keys
        .unwrap_or_default()
        .into_keys()
        .collect();
    let mut expected = targeting_flags();
    for key in FULL_CONTEXT_FLAGS {
        assert!(expected.remove(*key), "{key} is not a targeting flag");
    }
    assert_eq!(known, expected);
    assert!(full_resp
        .required_context_keys
        .unwrap_or_default()
        .is_empty());

    (filtered, full)
}

fn large_context() -> Value {
    let mut ctx = json!({
        "targetingKey": "user-1",
        "tier": "premium",
        "email": "admin@example.com",
        "country": "DE",
        "version": "2.1.0",
        "age": 42,
        "score": 0.1,
        "user": {"profile": {"tier": "gold"}, "id": 7, "tier": "silver"},
        "user.tier": "gold",
        "items": ["w", "x", "y"],
        "flags": {"beta": true},
        "x": 1,
        "which": "x",
        "keys": ["x", "nope"],
        "$flagdUser": "yes"
    });
    let obj = ctx.as_object_mut().unwrap();
    for i in 0..110 {
        let value = match i % 4 {
            0 => json!(format!("value-{i}")),
            1 => json!(i),
            2 => json!({"nested": {"deep": [i, i.to_string(), null, true]}}),
            _ => json!([i as f64 * 1.5, null, false]),
        };
        obj.insert(format!("attr_{i}"), value);
    }
    assert!(obj.len() > 100);
    ctx
}

fn contexts() -> Vec<(&'static str, Value)> {
    vec![
        ("empty", json!({})),
        ("null", Value::Null),
        ("not_an_object", json!(["tier", "premium"])),
        (
            "small",
            json!({"targetingKey": "user-1", "tier": "premium", "country": "DE"}),
        ),
        (
            "no_targeting_key",
            json!({"tier": "basic", "email": "someone@example.com", "age": 18}),
        ),
        (
            "int_targeting_key",
            json!({"targetingKey": 12345, "email": "x@y.z"}),
        ),
        ("null_targeting_key", json!({"targetingKey": null})),
        (
            "empty_targeting_key",
            json!({"targetingKey": "", "version": "1.9.9"}),
        ),
        (
            "referenced_but_missing",
            json!({"targetingKey": "user-2", "unrelated": "value"}),
        ),
        (
            "null_values",
            json!({"tier": null, "email": null, "version": null, "age": null, "user": null, "x": null}),
        ),
        (
            "wrong_types",
            json!({"tier": 1, "email": 2, "version": [1], "age": "old", "score": "x", "which": 3}),
        ),
        (
            "nested",
            json!({
                "targetingKey": "user-3",
                "user": {"profile": {"tier": "gold", "extra": [1, {"a": null}]}},
                "items": ["a", "x"],
                "flags": {"beta": false}
            }),
        ),
        (
            "nested_partial",
            json!({"user": {"profile": {}}, "items": ["only-one"], "flags": {}}),
        ),
        (
            "dotted_literal_key",
            json!({"user.profile.tier": "gold", "items.1": "x", "user.tier": "gold"}),
        ),
        (
            "semver_v",
            json!({"targetingKey": "user-4", "version": "v2.0.0"}),
        ),
        (
            "flagd_key_in_context",
            json!({"$flagd": {"flagKey": "spoofed", "timestamp": -1}, "tier": "premium"}),
        ),
        (
            "unicode",
            json!({"targetingKey": "ü-ß-✓", "email": "admin@exämple.com", "country": "DE"}),
        ),
        ("dynamic_var_hit", json!({"which": "x", "x": 1})),
        ("dynamic_var_miss", json!({"which": "y", "x": 1})),
        ("missing_all", json!({"x": 1, "y": 2})),
        ("missing_some_one", json!({"y": 2})),
        ("missing_keys_list", json!({"keys": ["x", "y"], "x": 1})),
        ("large", large_context()),
    ]
}

fn flag_keys() -> Vec<String> {
    let mut keys: Vec<String> = flags().into_iter().map(|(k, _)| k.to_string()).collect();
    keys.push("missing_flag".to_string());
    keys
}

fn as_json(result: &EvaluationResult) -> Value {
    serde_json::to_value(result).unwrap()
}

#[test]
fn evaluate_flag_parity() {
    let (filtered, full) = evaluators();
    for flag_key in flag_keys() {
        for (ctx_name, ctx) in contexts() {
            let expected = as_json(&full.evaluate_flag(&flag_key, ctx.clone()));
            let owned = as_json(&filtered.evaluate_flag(&flag_key, ctx.clone()));
            let borrowed = as_json(&filtered.evaluate_flag_ref(&flag_key, &ctx));
            let full_borrowed = as_json(&full.evaluate_flag_ref(&flag_key, &ctx));
            assert_eq!(owned, expected, "owned: flag={flag_key} ctx={ctx_name}");
            assert_eq!(borrowed, expected, "ref: flag={flag_key} ctx={ctx_name}");
            assert_eq!(
                full_borrowed, expected,
                "full ref: flag={flag_key} ctx={ctx_name}"
            );
        }
    }
}

#[test]
fn typed_evaluation_parity() {
    let (filtered, full) = evaluators();
    type Owned = fn(&FlagEvaluator, &str, Value) -> EvaluationResult;
    type Borrowed = fn(&FlagEvaluator, &str, &Value) -> EvaluationResult;
    let variants: [(&str, Owned, Borrowed); 5] = [
        (
            "bool",
            FlagEvaluator::evaluate_bool,
            FlagEvaluator::evaluate_bool_ref,
        ),
        (
            "string",
            FlagEvaluator::evaluate_string,
            FlagEvaluator::evaluate_string_ref,
        ),
        (
            "int",
            FlagEvaluator::evaluate_int,
            FlagEvaluator::evaluate_int_ref,
        ),
        (
            "float",
            FlagEvaluator::evaluate_float,
            FlagEvaluator::evaluate_float_ref,
        ),
        (
            "object",
            FlagEvaluator::evaluate_object,
            FlagEvaluator::evaluate_object_ref,
        ),
    ];
    for flag_key in flag_keys() {
        for (ctx_name, ctx) in contexts() {
            for (type_name, owned_fn, ref_fn) in &variants {
                let expected = as_json(&owned_fn(&full, &flag_key, ctx.clone()));
                let owned = as_json(&owned_fn(&filtered, &flag_key, ctx.clone()));
                let borrowed = as_json(&ref_fn(&filtered, &flag_key, &ctx));
                assert_eq!(
                    owned, expected,
                    "{type_name}: flag={flag_key} ctx={ctx_name}"
                );
                assert_eq!(
                    borrowed, expected,
                    "{type_name}_ref: flag={flag_key} ctx={ctx_name}"
                );
            }
        }
    }
}

#[test]
fn pre_enriched_without_flagd_parity() {
    // evaluate_flag_pre_enriched filters and enriches a context without $flagd.
    let (filtered, full) = evaluators();
    for flag_key in flag_keys() {
        for (ctx_name, ctx) in contexts() {
            if ctx.get("$flagd").is_some() {
                continue;
            }
            let expected = as_json(&full.evaluate_flag(&flag_key, ctx.clone()));
            let actual = as_json(&filtered.evaluate_flag_pre_enriched(&flag_key, ctx.clone()));
            assert_eq!(actual, expected, "flag={flag_key} ctx={ctx_name}");
        }
    }
}

#[test]
fn fractional_distribution_parity() {
    // Fractional bucketing must hash the same targetingKey on both paths.
    let (filtered, full) = evaluators();
    let mut seen = BTreeSet::new();
    for i in 0..200 {
        let ctx = json!({
            "targetingKey": format!("user-{i}"),
            "email": format!("u{i}@example.com"),
            "padding": i
        });
        for flag_key in ["fractional", "fractional_by_email"] {
            let expected = as_json(&full.evaluate_flag(flag_key, ctx.clone()));
            assert_eq!(
                as_json(&filtered.evaluate_flag(flag_key, ctx.clone())),
                expected
            );
            assert_eq!(
                as_json(&filtered.evaluate_flag_ref(flag_key, &ctx)),
                expected
            );
        }
        seen.insert(
            filtered
                .evaluate_flag_ref("fractional", &ctx)
                .variant
                .unwrap(),
        );
    }
    let all: BTreeSet<String> = ["a", "b", "c"].iter().map(|s| s.to_string()).collect();
    assert_eq!(seen, all);
}

#[test]
fn expected_values_on_filtered_path() {
    // Spot-check absolute values so parity is not trivially "both wrong".
    let (filtered, _) = evaluators();
    let large = large_context();
    let eval = |flag: &str, ctx: &Value| filtered.evaluate_flag_ref(flag, ctx);
    let variant = |flag: &str, ctx: &Value| eval(flag, ctx).variant.unwrap_or_default();

    assert_eq!(eval("equals", &large).value, json!(true));
    assert_eq!(variant("nested", &large), "b");
    assert_eq!(variant("nested", &json!({"items": ["a", "x"]})), "c");
    assert_eq!(variant("var_default", &json!({})), "c");
    assert_eq!(variant("var_default", &large), "b");
    assert_eq!(eval("semver", &large).value, json!(true));
    assert_eq!(variant("string_ops", &large), "b");
    assert_eq!(eval("flagd_props", &json!({})).value, json!(true));
    assert_eq!(
        eval(
            "flagd_props",
            &json!({"$flagd": {"flagKey": "spoofed", "timestamp": -1}})
        )
        .value,
        json!(true)
    );
    assert_eq!(eval("flagd_prefixed_user_key", &large).value, json!(true));
    assert_eq!(variant("targeting_key_rule", &json!({})), "c");
    assert_eq!(variant("targeting_key_rule", &large), "b");
    assert_eq!(
        filtered.evaluate_int_ref("int_flag", &large).value,
        json!(100)
    );
    assert_eq!(
        filtered.evaluate_float_ref("float_flag", &large).value,
        json!(2.5)
    );
    assert_eq!(
        eval("object_flag", &large).value,
        json!({"color": "blue", "size": [1, 2]})
    );
    assert_eq!(variant("null_result", &large), "b");
    assert_eq!(
        serde_json::to_value(eval("unknown_variant", &large).error_code).unwrap(),
        json!("GENERAL")
    );

    let result = eval("with_metadata", &large);
    assert_eq!(result.value, json!(true));
    assert_eq!(
        serde_json::to_value(result.flag_metadata).unwrap(),
        json!({"team": "core", "version": 3, "flagSetId": "parity", "owner": "tests"})
    );

    // Regression cases for the key extraction bugs.
    assert_eq!(variant("dynamic_var", &json!({"which": "x", "x": 1})), "b");
    assert_eq!(variant("dynamic_var", &json!({"which": "y", "x": 1})), "a");
    assert_eq!(variant("missing", &json!({"x": 1, "y": 2})), "b");
    assert_eq!(variant("missing", &json!({"x": 1})), "a");
    assert_eq!(variant("missing_nested", &large), "b");
    assert_eq!(variant("missing_some", &json!({"y": 2})), "b");
    assert_eq!(variant("missing_some", &json!({"z": 2})), "a");
    assert_eq!(
        variant("dynamic_missing", &json!({"keys": ["x"], "x": 1})),
        "b"
    );
    assert_eq!(variant("dynamic_missing", &json!({"keys": ["x"]})), "a");
    assert_eq!(variant("val_literal_key", &large), "b");
    assert_eq!(
        variant("val_literal_key", &json!({"user": {"tier": "gold"}})),
        "a"
    );
    assert_eq!(variant("val_path", &large), "b");
    assert_eq!(variant("exists_literal_key", &large), "b");
    assert_eq!(
        variant("exists_literal_key", &json!({"user": {"tier": "gold"}})),
        "a"
    );
    assert_eq!(variant("ref_evaluator", &large), "b");
    assert_eq!(
        variant(
            "ref_evaluator",
            &json!({"country": "DE", "email": "admin@example.com"})
        ),
        "c"
    );
    assert_eq!(
        variant(
            "ref_evaluator",
            &json!({"country": "DE", "email": "user@example.com"})
        ),
        "a"
    );
}

#[test]
fn ref_evaluator_keys_are_required() {
    let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
    let resp = evaluator.update_state(&config(|rule| rule)).unwrap();
    let keys = resp.required_context_keys.unwrap();
    assert_eq!(
        keys["ref_evaluator"],
        vec!["country", "email", "targetingKey", "tier"]
    );
    assert_eq!(keys["missing"], vec!["targetingKey", "x", "y"]);
    assert_eq!(
        keys["missing_nested"],
        vec!["items", "targetingKey", "user"]
    );
    assert_eq!(keys["val_literal_key"], vec!["targetingKey", "user.tier"]);
}

#[test]
fn update_state_switches_paths() {
    // Replacing the state must replace the required keys too.
    let all = flags();
    let flag = |name: &str| {
        let mut flag = all.iter().find(|(k, _)| *k == name).unwrap().1.clone();
        flag.as_object_mut()
            .unwrap()
            .entry("state")
            .or_insert(json!("ENABLED"));
        flag
    };
    let ctx = json!({"tier": "premium", "other": {"a": 1}});
    let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

    evaluator
        .update_state(&json!({"flags": {"f": flag("static")}}).to_string())
        .unwrap();
    assert_eq!(
        serde_json::to_value(evaluator.evaluate_flag_ref("f", &ctx).reason).unwrap(),
        json!("STATIC")
    );

    evaluator
        .update_state(&json!({"flags": {"f": flag("equals")}}).to_string())
        .unwrap();
    let result = evaluator.evaluate_flag_ref("f", &ctx);
    assert_eq!(
        serde_json::to_value(&result.reason).unwrap(),
        json!("TARGETING_MATCH")
    );
    assert_eq!(result.value, json!(true));

    // Same flag key, now reading a key the previous rule did not.
    let mut other_rule = flag("equals");
    other_rule["targeting"] = json!({"if": [{"==": [{"var": "other.a"}, 1]}, "on", "off"]});
    evaluator
        .update_state(&json!({"flags": {"f": other_rule}}).to_string())
        .unwrap();
    assert_eq!(evaluator.evaluate_flag_ref("f", &ctx).value, json!(true));
    assert_eq!(evaluator.evaluate_flag("f", ctx.clone()).value, json!(true));

    let mut full = flag("equals");
    full["targeting"] = force_full_context(full["targeting"].clone());
    evaluator
        .update_state(&json!({"flags": {"f": full}}).to_string())
        .unwrap();
    assert_eq!(evaluator.evaluate_flag_ref("f", &ctx).value, json!(true));

    evaluator.clear_state();
    assert_eq!(
        serde_json::to_value(evaluator.evaluate_flag_ref("f", &ctx).reason).unwrap(),
        json!("ERROR")
    );
}

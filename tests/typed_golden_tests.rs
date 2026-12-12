//! Golden results of the typed evaluation methods for the wrappers' tests.
//!
//! `tests/fixtures/typed-golden.jsonl` holds, for every flag of
//! `tests/fixtures/typed-golden-flags.json` and every requested type, the
//! details a typed method returns for a caller's default: the core's typed API
//! (`evaluate_bool`, ...) supplies the raw result and the contract in
//! ARCHITECTURE.md ("Coercion rule") supplies the rules applied on top. See ARCHITECTURE.md ("Golden results, per wrapper") for
//! the line format.
//!
//! Regenerate with `UPDATE_GOLDEN=1 cargo test --test typed_golden_tests`.

use flagd_evaluator::{EvaluationResult, FlagEvaluator, ValidationMode};
use serde_json::{json, Value};
use std::fs;

const GOLDEN: &str = "tests/fixtures/typed-golden.jsonl";
const FLAGS: &str = "tests/fixtures/typed-golden-flags.json";
const MISSING_FLAG: &str = "typed-missing-flag";
const TYPES: [&str; 5] = ["boolean", "string", "integer", "float", "object"];

fn default_for(requested: &str) -> Value {
    match requested {
        "boolean" => json!(false),
        "string" => json!("default"),
        "integer" => json!(-7),
        "float" => json!(-0.5),
        _ => json!({"default": true}),
    }
}

fn evaluate(ev: &FlagEvaluator, flag: &str, requested: &str) -> EvaluationResult {
    let ctx = json!({});
    match requested {
        "boolean" => ev.evaluate_bool(flag, ctx),
        "string" => ev.evaluate_string(flag, ctx),
        "integer" => ev.evaluate_int(flag, ctx),
        "float" => ev.evaluate_float(flag, ctx),
        _ => ev.evaluate_object(flag, ctx),
    }
}

/// The details of a typed method: the core's result with the caller's default
/// as value when there is an error or no value, `FALLBACK` reported as
/// `DEFAULT`, and absent fields left out.
fn details(result: &EvaluationResult, default: &Value) -> Value {
    let mut r = serde_json::to_value(result).unwrap();
    let obj = r.as_object_mut().unwrap();
    if obj.get("reason") == Some(&json!("FALLBACK")) {
        obj.insert("reason".into(), json!("DEFAULT"));
    }
    if obj.contains_key("errorCode") || !obj.contains_key("variant") || result.value.is_null() {
        obj.insert("value".into(), default.clone());
    }
    // A flag with no value (null) is answered with the default and reason DEFAULT.
    if !obj.contains_key("errorCode")
        && result.value.is_null()
        && obj.get("reason") != Some(&json!("DISABLED"))
    {
        obj.insert("reason".into(), json!("DEFAULT"));
        obj.remove("variant");
    }
    if obj.get("flagMetadata").is_some_and(|m| m == &json!({})) {
        obj.remove("flagMetadata");
    }
    r
}

fn generate() -> Vec<Value> {
    let defaults: serde_json::Map<String, Value> = TYPES
        .iter()
        .map(|t| (t.to_string(), default_for(t)))
        .collect();
    let mut lines = vec![json!({
        "description": "Expected typed-evaluation details, generated from the Rust core by tests/typed_golden_tests.rs (UPDATE_GOLDEN=1 regenerates). Every following line is the details a typed method of `type` returns for `flag` of configuration `path` with `default` as the caller's default and no context. Integers are the i64 results; 32-bit bindings expect TYPE_MISMATCH for integers outside int32.",
        "path": FLAGS,
        "missingFlag": MISSING_FLAG,
        "defaults": defaults,
    })];
    let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
    let response = ev
        .update_state(&fs::read_to_string(FLAGS).unwrap())
        .unwrap();
    assert!(response.success, "{:?}", response.error);
    let mut keys: Vec<String> = response
        .flag_indices
        .unwrap_or_default()
        .into_keys()
        .collect();
    keys.sort();
    keys.push(MISSING_FLAG.to_string());
    for flag in keys {
        for requested in TYPES {
            let default = default_for(requested);
            let expected = details(&evaluate(&ev, &flag, requested), &default);
            lines.push(
                json!({"flag": flag, "type": requested, "default": default, "expected": expected}),
            );
        }
    }
    lines
}

#[test]
fn typed_golden_is_current() {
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
    let stale = "regenerate it with `UPDATE_GOLDEN=1 cargo test --test typed_golden_tests`";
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

fn expected<'a>(lines: &'a [Value], flag: &str, requested: &str) -> &'a Value {
    &lines
        .iter()
        .find(|l| l["flag"] == flag && l["type"] == requested)
        .unwrap_or_else(|| panic!("{flag}/{requested} missing"))["expected"]
}

/// The cases the contract names, so the wrappers' runners can't pass vacuously.
#[test]
fn typed_golden_covers_the_contract_cases() {
    let g = generate();
    let code = |f: &str, t: &str| expected(&g, f, t)["errorCode"].as_str().map(String::from);
    // 1.5 and 2.0
    assert_eq!(
        code("float-1-5", "integer").as_deref(),
        Some("TYPE_MISMATCH")
    );
    assert_eq!(expected(&g, "float-1-5", "float")["value"], json!(1.5));
    assert_eq!(expected(&g, "float-2-0", "integer")["value"], json!(2));
    assert_eq!(code("float-2-0", "integer"), None);
    // 2^31, 2^53, 2^63
    assert_eq!(
        expected(&g, "int-2-pow-31", "integer")["value"],
        json!(2147483648_i64)
    );
    assert_eq!(
        expected(&g, "int-2-pow-53", "integer")["value"],
        json!(9007199254740992_i64)
    );
    assert_eq!(
        code("int-2-pow-63", "integer").as_deref(),
        Some("TYPE_MISMATCH")
    );
    // bool as int, array as object, string/number
    assert_eq!(
        code("bool-true", "integer").as_deref(),
        Some("TYPE_MISMATCH")
    );
    assert_eq!(code("bool-true", "float").as_deref(), Some("TYPE_MISMATCH"));
    assert_eq!(
        code("array-value", "object").as_deref(),
        Some("TYPE_MISMATCH")
    );
    assert_eq!(
        code("string-number-like", "integer").as_deref(),
        Some("TYPE_MISMATCH")
    );
    assert_eq!(code("int-2", "string").as_deref(), Some("TYPE_MISMATCH"));
    // the default replaces the value on a mismatch
    assert_eq!(expected(&g, "float-1-5", "integer")["value"], json!(-7));
    // flag metadata on TYPE_MISMATCH
    assert_eq!(
        expected(&g, "float-1-5", "integer")["flagMetadata"]["owner"],
        json!("t")
    );
    // disabled: reason DISABLED, no error code, the default
    let d = expected(&g, "disabled", "integer");
    assert_eq!(d["reason"], "DISABLED");
    assert!(d.get("errorCode").is_none() && d.get("variant").is_none());
    assert_eq!(d["value"], json!(-7));
    // no variant: the default, reason DEFAULT, no error
    for flag in ["no-default-variant", "targeting-null-no-default-variant"] {
        let n = expected(&g, flag, "integer");
        assert_eq!(n["reason"], "DEFAULT", "{flag}: {n}");
        assert!(
            n.get("errorCode").is_none() && n.get("variant").is_none(),
            "{flag}: {n}"
        );
        assert_eq!(n["value"], json!(-7), "{flag}");
    }
    // 32-bit and i64 boundaries
    for (f, v) in [
        ("int-2-pow-31-minus-1", json!(2147483647_i64)),
        ("int-neg-2-pow-31", json!(-2147483648_i64)),
        ("int-neg-2-pow-31-minus-1", json!(-2147483649_i64)),
        ("int-i64-max", json!(9223372036854775807_i64)),
    ] {
        assert_eq!(expected(&g, f, "integer")["value"], v, "{f}");
    }
    assert_eq!(expected(&g, "int-i64-max", "float")["reason"], "STATIC");
    // targeting null: the default variant, not the caller's default
    let t = expected(&g, "targeting-null-default-variant", "integer");
    assert_eq!(
        (t["value"].clone(), t["variant"].clone()),
        (json!(2), json!("v"))
    );
    // invariants of every line
    for line in &g[1..] {
        let (e, d) = (&line["expected"], &line["default"]);
        assert_ne!(e["reason"], "FALLBACK", "{line}");
        assert!(
            e.as_object().unwrap().values().all(|v| !v.is_null()),
            "{line}"
        );
        if e.get("errorCode").is_some() {
            assert_eq!(&e["value"], d, "{line}");
            assert!(e.get("variant").is_none(), "{line}");
            assert_eq!(e["reason"], "ERROR", "{line}");
        }
        if e["reason"] == "DISABLED" {
            assert!(e.get("errorCode").is_none(), "{line}");
        }
    }
    // unknown flag
    assert_eq!(
        code(MISSING_FLAG, "boolean").as_deref(),
        Some("FLAG_NOT_FOUND")
    );
}

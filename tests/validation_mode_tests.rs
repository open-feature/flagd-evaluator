//! Validation modes (#341): what `Permissive` and `Off` load without the
//! schema, what they still reject, and what evaluating a flag the schema
//! would reject returns.
//!
//! `Strict` validates during the load. `Permissive` and `Off` load alike,
//! without the schema (a `Permissive` host validates afterwards with
//! `validate_config`); every other check (size, JSON depth, the parse, the
//! `$ref` budget, the resolved depth) applies in every mode.

use flagd_evaluator::compile_cache::{prepare_flags, prepare_flags_since, ReuseToken};
use flagd_evaluator::types::{ErrorCode, ResolutionReason};
use flagd_evaluator::{limits, validate_config, FlagEvaluator, ValidationMode};
use serde_json::{json, Value};

const MODES: [ValidationMode; 3] = [
    ValidationMode::Strict,
    ValidationMode::Permissive,
    ValidationMode::Off,
];

/// Loads without the schema in this mode.
fn skips_schema(mode: ValidationMode) -> bool {
    mode != ValidationMode::Strict
}

/// Flag `f` among four valid ones (so a change of `f` alone is small enough
/// to load incrementally).
fn config(flag: &str) -> String {
    let ok: String = (0..4)
        .map(|i| {
            format!(
                r#""ok{i}":{{"state":"ENABLED","variants":{{"on":true}},"defaultVariant":"on"}},"#
            )
        })
        .collect();
    format!(r#"{{"flags":{{{ok}"f":{flag}}}}}"#)
}

/// A flag the schema rejects (unknown `state`) but that parses.
const SCHEMA_INVALID: &str = r#"{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}"#;

#[test]
fn schema_invalid_config_is_rejected_only_in_strict_mode() {
    for mode in MODES {
        let mut e = FlagEvaluator::new(mode);
        let r = e.update_state(&config(SCHEMA_INVALID));
        assert_eq!(r.success, skips_schema(mode), "{mode:?}: {:?}", r.error);
        if mode == ValidationMode::Strict {
            assert!(r.error.unwrap().contains("\"valid\":false"));
        }
    }
}

/// Incremental loads (#330) and the compile cache's `prepare_flags_since`
/// (#328) honor the mode for the changed flags too.
#[test]
fn incremental_loads_honor_the_mode() {
    let base = config(r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a"}"#);
    let changed = config(SCHEMA_INVALID);
    for mode in MODES {
        let mut e = FlagEvaluator::new(mode);
        assert!(e.update_state_delta(&base).0.success);
        let (r, delta) = e.update_state_delta(&changed);
        assert_eq!(r.success, skips_schema(mode), "{mode:?}: {:?}", r.error);
        if skips_schema(mode) {
            // Only the changed flag was loaded.
            assert_eq!(delta.expect("an incremental load").loaded, vec!["f"]);
        }

        let first = prepare_flags_since(&base, mode, &[]);
        assert!(first.prepare.update.success);
        let known: Vec<ReuseToken> = first.reuse.values().copied().collect();
        let next = prepare_flags_since(&changed, mode, &known);
        assert_eq!(next.prepare.update.success, skips_schema(mode), "{mode:?}");
        if skips_schema(mode) {
            assert!(next.incremental, "{mode:?}");
        }
        assert_eq!(
            prepare_flags(&changed, mode).update.success,
            skips_schema(mode)
        );
    }
}

/// Tokens carry the mode: a token prepared in one mode is not reused in
/// another (a Strict-validated flag is not taken as validated, and back).
#[test]
fn reuse_tokens_do_not_cross_modes() {
    let base = config(r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a"}"#);
    let off = prepare_flags_since(&base, ValidationMode::Off, &[]);
    let known: Vec<ReuseToken> = off.reuse.values().copied().collect();
    let strict = prepare_flags_since(&base, ValidationMode::Strict, &known);
    assert!(strict.prepare.update.success);
    assert!(!strict.incremental);
}

/// Every check that is not the schema still applies without it.
#[test]
fn off_keeps_every_other_check() {
    let deep = format!(
        r#"{{"flags":{{"f":{{"state":"ENABLED","variants":{{"a":true}},"defaultVariant":"a","metadata":{{"x":{}1{}}}}}}}}}"#,
        "[".repeat(limits::MAX_JSON_DEPTH + 1),
        "]".repeat(limits::MAX_JSON_DEPTH + 1)
    );
    let oversized = format!(
        r#"{{"flags":{{}},"pad":"{}"}}"#,
        "x".repeat(limits::MAX_CONFIG_BYTES)
    );
    let rejected: [(&str, String); 8] = [
        ("oversized", oversized),
        ("too deep", deep),
        ("malformed JSON", r#"{"flags":{"#.to_string()),
        ("malformed YAML", "flags: [unclosed".to_string()),
        (
            "no state",
            config(r#"{"variants":{"a":true},"defaultVariant":"a"}"#),
        ),
        (
            "no variants",
            config(r#"{"state":"ENABLED","defaultVariant":"a"}"#),
        ),
        (
            "default not a variant",
            config(r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"zz"}"#),
        ),
        (
            "variants empty",
            config(r#"{"state":"ENABLED","variants":{},"defaultVariant":"a"}"#),
        ),
    ];
    for mode in [ValidationMode::Permissive, ValidationMode::Off] {
        for (name, cfg) in &rejected {
            let mut e = FlagEvaluator::new(mode);
            assert!(
                e.update_state(&config(
                    "{\"state\":\"ENABLED\",\"variants\":{\"a\":1},\"defaultVariant\":\"a\"}"
                ))
                .success
            );
            let r = e.update_state(cfg);
            assert!(!r.success, "{mode:?} {name}: loaded");
            // The loaded state keeps serving.
            assert_eq!(e.evaluate_flag("f", &json!({})).value, json!(1), "{name}");
        }
    }
}

/// A `$ref` cycle and a rule past the schema's depth bound load without the
/// schema; the first fails at evaluation, the second evaluates (both within
/// the stack: the resolved depth and JSON depth limits apply).
#[test]
fn off_keeps_ref_and_rule_depth_bounds() {
    let cycle = r#"{"$evaluators":{"a":{"$ref":"b"},"b":{"$ref":"a"}},
        "flags":{"f":{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"off","targeting":{"$ref":"a"}}}}"#;
    let objects = limits::MAX_RULE_DEPTH + 5;
    let deep_rule = format!(
        r#"{{"flags":{{"g":{{"state":"ENABLED","variants":{{"on":true,"off":false}},"defaultVariant":"off","targeting":{{"if":[{}{{"var":"x"}}{},"on","off"]}}}}}}}}"#,
        r#"{"!":"#.repeat(objects - 1),
        "}".repeat(objects - 1)
    );
    for mode in MODES {
        let mut e = FlagEvaluator::new(mode);
        let r = e.update_state(cycle);
        assert_eq!(r.success, skips_schema(mode), "{mode:?}: {:?}", r.error);
        if r.success {
            let result = e.evaluate_flag("f", &json!({}));
            assert_eq!(result.error_code, Some(ErrorCode::ParseError), "{mode:?}");
        }

        let mut e = FlagEvaluator::new(mode);
        let r = e.update_state(&deep_rule);
        assert_eq!(r.success, skips_schema(mode), "{mode:?}: {:?}", r.error);
        if r.success {
            // An even number of `!` around x: true.
            let x = (objects - 1).is_multiple_of(2);
            let result = e.evaluate_flag("g", &json!({"x": true}));
            assert_eq!(result.error_code, None, "{mode:?}");
            assert_eq!(result.value, json!(x), "{mode:?}");
        }
    }
}

/// What evaluating a flag that only the schema rejects returns without it:
/// the same in Permissive and Off, never a panic (the WASM build traps on
/// one).
#[test]
fn evaluating_schema_invalid_flags_without_the_schema() {
    // (case, flag, value, variant, reason, error code)
    #[allow(clippy::type_complexity)]
    let cases: [(
        &str,
        &str,
        Value,
        Option<&str>,
        ResolutionReason,
        Option<ErrorCode>,
    ); 8] = [
        (
            "unknown state: not DISABLED, so enabled",
            SCHEMA_INVALID,
            json!(true),
            Some("a"),
            ResolutionReason::Static,
            None,
        ),
        (
            "unknown operator",
            r#"{"state":"ENABLED","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":{"nope":[1,2]}}"#,
            Value::Null,
            None,
            ResolutionReason::Error,
            Some(ErrorCode::ParseError),
        ),
        (
            "mixed variant types",
            r#"{"state":"ENABLED","variants":{"a":true,"b":"x"},"defaultVariant":"b"}"#,
            json!("x"),
            Some("b"),
            ResolutionReason::Static,
            None,
        ),
        (
            "object metadata",
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","metadata":{"o":{"n":1}}}"#,
            json!(true),
            Some("a"),
            ResolutionReason::Static,
            None,
        ),
        (
            "malformed fractional: no match, default",
            r#"{"state":"ENABLED","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":{"fractional":["x"]}}"#,
            json!(true),
            Some("a"),
            ResolutionReason::Default,
            None,
        ),
        (
            "targeting a bare string",
            r#"{"state":"ENABLED","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":"a"}"#,
            json!(true),
            Some("a"),
            ResolutionReason::TargetingMatch,
            None,
        ),
        (
            "a datalogic extension operator the schema does not list (ext-math)",
            r#"{"state":"ENABLED","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":{"if":[{"==":[{"abs":-1},1]},"b","a"]}}"#,
            json!(false),
            Some("b"),
            ResolutionReason::TargetingMatch,
            None,
        ),
        (
            "a datalogic extension operator the schema does not list (ext-control)",
            r#"{"state":"ENABLED","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":{"??":[{"var":"missing"},"b"]}}"#,
            json!(false),
            Some("b"),
            ResolutionReason::TargetingMatch,
            None,
        ),
    ];
    for (name, flag, value, variant, reason, code) in cases {
        let cfg = config(flag);
        let mut strict = FlagEvaluator::new(ValidationMode::Strict);
        assert!(
            !strict.update_state(&cfg).success,
            "{name}: Strict loaded it"
        );
        for mode in [ValidationMode::Permissive, ValidationMode::Off] {
            let mut e = FlagEvaluator::new(mode);
            assert!(e.update_state(&cfg).success, "{name} {mode:?}");
            let r = e.evaluate_flag("f", &json!({"targetingKey": "k"}));
            assert_eq!(r.value, value, "{name} {mode:?}");
            assert_eq!(r.variant.as_deref(), variant, "{name} {mode:?}");
            assert_eq!(r.reason, reason, "{name} {mode:?}");
            assert_eq!(r.error_code, code, "{name} {mode:?}");
        }
    }
}

/// `validate_config` validates without loading: the result a Permissive
/// host reports as warnings.
#[test]
fn validate_config_reports_what_strict_rejects() {
    assert!(
        validate_config(&config(
            r#"{"state":"ENABLED","variants":{"a":1},"defaultVariant":"a"}"#
        ))
        .valid
    );
    let r = validate_config(&config(SCHEMA_INVALID));
    assert!(!r.valid);
    assert!(
        r.errors.iter().any(|e| e.path.starts_with("/flags")),
        "{r:?}"
    );
    // YAML, as a load takes it.
    assert!(
        !validate_config("flags:\n  f:\n    state: BROKEN\n    variants:\n      a: true\n").valid
    );
    // Over a limit: one error with an empty path.
    let deep = format!("{}{}", "[".repeat(200), "]".repeat(200));
    let r = validate_config(&deep);
    assert_eq!(
        (r.valid, r.errors.len(), r.errors[0].path.as_str()),
        (false, 1, "")
    );
}

/// A rule nested to the JSON depth limit, the deepest a configuration can
/// be, loads without the schema and evaluates without overflowing (one more
/// level is rejected in every mode).
#[test]
fn off_loads_and_evaluates_a_rule_at_the_json_depth_limit() {
    let with = |objects: usize| {
        format!(
            r#"{{"flags":{{"g":{{"state":"ENABLED","variants":{{"on":true,"off":false}},"defaultVariant":"off","targeting":{{"if":[{}{{"var":"x"}}{},"on","off"]}}}}}}}}"#,
            r#"{"!":"#.repeat(objects - 1),
            "}".repeat(objects - 1)
        )
    };
    // The most `!` levels the depth limit admits.
    let objects = (1..=limits::MAX_JSON_DEPTH)
        .take_while(|&n| limits::check_json_depth(&with(n)).is_ok())
        .last()
        .unwrap();
    assert!(objects > limits::MAX_RULE_DEPTH * 5, "{objects}");
    for mode in [ValidationMode::Permissive, ValidationMode::Off] {
        let mut e = FlagEvaluator::new(mode);
        let r = e.update_state(&with(objects));
        assert!(r.success, "{mode:?}: {:?}", r.error);
        let result = e.evaluate_flag("g", &json!({"x": true}));
        assert_eq!(
            result.error_code, None,
            "{mode:?}: {:?}",
            result.error_message
        );
        assert_eq!(
            result.value,
            json!((objects - 1).is_multiple_of(2)),
            "{mode:?}"
        );
        assert!(!e.update_state(&with(objects + 1)).success, "{mode:?}");
    }
}

/// The datalogic features decide which operators a rule may use beyond the
/// schema's, and Permissive and Off load whatever parses (#341): a new
/// feature widens what they accept, so it is a decision, not a bump. (No
/// `datetime`: `now` would trap on wasm32.)
#[test]
fn datalogic_features_are_pinned() {
    let manifest = include_str!("../Cargo.toml");
    let line = manifest
        .lines()
        .find(|l| l.starts_with("datalogic-rs"))
        .expect("datalogic-rs dependency");
    assert_eq!(
        line,
        r#"datalogic-rs = { version = "=5.9.0", default-features = false, features = ["serde_json", "ext-array", "ext-object", "ext-control", "ext-math", "error-handling"] }"#
    );
}

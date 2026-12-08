//! Spike: per-instance compile cache matches the stateful evaluator.
use flagd_evaluator::compile_cache::{
    cache_len, clear_cache, eval_cached, eval_compile, prepare_flags,
};
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::json;

const CONFIG: &str = r#"{
  "$evaluators": {"isAdmin": {"==": [{"var": "role"}, "admin"]}},
  "metadata": {"flagSetId": "set-1", "version": 3},
  "flags": {
    "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
    "off": {"state": "DISABLED", "defaultVariant": "on", "variants": {"on": true}},
    "targeted": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
      "metadata": {"owner": "team-a"},
      "targeting": {"if": [{"and": [{"$ref": "isAdmin"}, {"in": [{"var": "tier"}, ["premium", "enterprise"]]}]}, "granted", null]}},
    "ab": {"state": "ENABLED", "defaultVariant": "control", "variants": {"control": "c", "treatment": "t"},
      "targeting": {"fractional": [{"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]}, ["control", 50], ["treatment", 50]]}},
    "semver": {"state": "ENABLED", "defaultVariant": "old", "variants": {"old": 1, "new": 2},
      "targeting": {"if": [{"sem_ver": [{"var": "appVersion"}, ">=", "2.3.0"]}, "new", null]}},
    "broken": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": 1},
      "targeting": {"if": [true, "missing-variant", null]}}
  }
}"#;

#[test]
fn cache_matches_stateful() {
    let prepared = prepare_flags(CONFIG, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let cache_flags = prepared.cache_flags.unwrap();
    let pre = prepared.update.pre_evaluated.unwrap();
    assert!(pre.contains_key("simple") && pre.contains_key("off"));
    assert!(!cache_flags.contains_key("simple"));
    assert!(!cache_flags["targeted"].payload.contains("$ref"));

    let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
    let resp = stateful.update_state(CONFIG).unwrap();
    let idx = resp.flag_indices.unwrap();

    clear_cache();
    let contexts = [
        json!({"role": "admin", "tier": "premium", "targetingKey": "u1"}),
        json!({"role": "user", "tier": "premium", "targetingKey": "u2", "appVersion": "2.4.0"}),
        json!({}),
        json!({"targetingKey": "u3", "$flagd": {"flagKey": "ab", "timestamp": 1}}),
    ];
    for (key, pf) in &cache_flags {
        for (i, ctx) in contexts.iter().enumerate() {
            let ctx = ctx.to_string();
            let expected = stateful
                .evaluate_flag_by_index_str(idx[key], &ctx)
                .to_json_string();
            let got = if i == 0 {
                assert!(eval_cached(pf.hash, &ctx).is_none(), "miss before compile");
                eval_compile(pf.hash, &pf.payload, &ctx)
            } else {
                eval_cached(pf.hash, &ctx).expect("hit")
            };
            let got: serde_json::Value = serde_json::from_str(&got.to_json_string()).unwrap();
            let expected: serde_json::Value = serde_json::from_str(&expected).unwrap();
            assert_eq!(got, expected, "{key} {ctx}");
        }
    }
    assert_eq!(cache_len(), cache_flags.len());
    assert_eq!(clear_cache(), cache_flags.len());
    assert_eq!(cache_len(), 0);

    // Hashes are stable across preparations and change with the flag.
    let again = prepare_flags(CONFIG, ValidationMode::Permissive)
        .cache_flags
        .unwrap();
    for (k, pf) in &cache_flags {
        assert_eq!(again[k].hash, pf.hash, "{k}");
    }
    let changed = prepare_flags(
        &CONFIG.replace("\"team-a\"", "\"team-b\""),
        ValidationMode::Permissive,
    )
    .cache_flags
    .unwrap();
    assert_ne!(changed["targeted"].hash, cache_flags["targeted"].hash);
    assert_eq!(changed["ab"].hash, cache_flags["ab"].hash);
}

//! Spike: per-instance compile cache matches the stateful evaluator.
use flagd_evaluator::binary_result::{self, VariantTableEntry};
use flagd_evaluator::compile_cache::{
    cache_bytes, cache_len, cache_rules, clear_cache, eval_cached_bin, eval_compile_bin, forget,
    prepare_flags, RULE_BYTES_PER_TEXT_BYTE,
};
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};

/// `$flagd.timestamp` for the binary path (no rule here reads it).
const TS: i64 = 1_700_000_000;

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
    let resp = stateful.update_state(CONFIG);
    let idx = resp.flag_indices.unwrap();

    clear_cache();
    let contexts = [
        json!({"role": "admin", "tier": "premium", "targetingKey": "u1"}),
        json!({"role": "user", "tier": "premium", "targetingKey": "u2", "appVersion": "2.4.0"}),
        json!({}),
        json!({"targetingKey": "u3", "$flagd": {"flagKey": "ab", "timestamp": 1}}),
    ];
    for (key, pf) in &cache_flags {
        // The host builds the variant table entry from the payload: `variants`
        // in payload order (sorted), `metadata` absent when empty.
        let payload: Value = serde_json::from_str(&pf.payload).unwrap();
        let variants: Vec<(String, Value)> = payload["variants"]
            .as_object()
            .unwrap()
            .iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();
        let metadata: Map<String, Value> = payload["metadata"].as_object().unwrap().clone();
        let entry = VariantTableEntry {
            key,
            variants: variants.iter().map(|(k, v)| (k.as_str(), v)).collect(),
            flag_metadata: if metadata.is_empty() {
                None
            } else {
                Some(metadata.into_iter().collect())
            },
        };
        for (i, ctx) in contexts.iter().enumerate() {
            let ctx = ctx.to_string();
            let expected = stateful.evaluate_flag_by_index_str(idx[key], &ctx);
            let bin = if i == 0 {
                assert!(
                    eval_cached_bin(pf.hash, &ctx, TS).is_none(),
                    "miss before compile"
                );
                eval_compile_bin(pf.hash, &pf.payload, &ctx, TS)
            } else {
                eval_cached_bin(pf.hash, &ctx, TS).expect("hit")
            };
            let got = binary_result::decode(bin.code, bin.message.as_deref(), &entry)
                .unwrap_or_else(|| panic!("{key} {ctx}: code {:#010x} does not decode", bin.code));
            assert_eq!(
                serde_json::to_value(got).unwrap(),
                serde_json::to_value(expected).unwrap(),
                "{key} {ctx}"
            );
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

/// `prepare_flags` serialized as JSON, for comparing two preparations.
fn prepared_json(config: &str, mode: ValidationMode) -> serde_json::Value {
    serde_json::to_value(prepare_flags(config, mode)).unwrap()
}

#[test]
fn prepare_flags_yaml_matches_json() {
    let value: serde_json::Value = serde_json::from_str(CONFIG).unwrap();
    let yaml = serde_yaml::to_string(&value).unwrap();
    assert!(!yaml.trim_start().starts_with('{'));
    for mode in [ValidationMode::Permissive, ValidationMode::Strict] {
        let from_json = prepared_json(CONFIG, mode);
        assert_eq!(from_json["success"], true, "{from_json}");
        assert_eq!(prepared_json(&yaml, mode), from_json);
    }

    let handwritten = r#"
flags:
  simple:
    state: ENABLED
    defaultVariant: "on"
    variants:
      "on": true
      "off": false
  targeted:
    state: ENABLED
    defaultVariant: denied
    variants: {denied: false, granted: true}
    targeting:
      if:
        - {"==": [{var: role}, admin]}
        - granted
        - null
"#;
    let json = r#"{"flags": {
  "simple": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false}},
  "targeted": {"state": "ENABLED", "defaultVariant": "denied", "variants": {"denied": false, "granted": true},
    "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "granted", null]}}}}"#;
    let from_json = prepared_json(json, ValidationMode::Strict);
    assert_eq!(from_json["success"], true, "{from_json}");
    assert_eq!(
        prepared_json(handwritten, ValidationMode::Strict),
        from_json
    );
}

#[test]
fn prepare_flags_invalid_yaml_is_an_error() {
    let prepared = prepare_flags("flags: [unclosed", ValidationMode::Permissive);
    assert!(!prepared.update.success);
    assert!(prepared.cache_flags.is_none() && prepared.hashes.is_none());
    let error = prepared.update.error.unwrap();
    assert!(error.starts_with("Failed to parse YAML"), "{error}");

    // Valid YAML that is not a valid flag configuration fails like its JSON.
    let schema_yaml = prepared_json("flags:\n  f:\n    state: ENABLED\n", ValidationMode::Strict);
    let schema_json = prepared_json(
        r#"{"flags": {"f": {"state": "ENABLED"}}}"#,
        ValidationMode::Strict,
    );
    assert_eq!(schema_yaml["success"], false);
    assert_eq!(schema_yaml, schema_json);
}

#[test]
fn prepare_flags_json_errors_unchanged() {
    // Input starting with `{` is JSON: a syntax error is a JSON error, not YAML.
    let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
    for config in ["{\"flags\": ", "  {not json}"] {
        let prepared = prepare_flags(config, ValidationMode::Permissive);
        assert!(!prepared.update.success, "{config}");
        let error = prepared.update.error.unwrap();
        assert!(!error.contains("YAML"), "{error}");
        assert_eq!(Some(error), stateful.update_state(config).error);
    }
}

/// Hosts key their compile cache by `hash`, a hash of `payload`: a change to
/// either makes every host recompile every flag on its next sync.
#[test]
fn prepare_flags_payload_and_hash_are_pinned() {
    let config = r#"{
      "metadata": {"version": 3, "flagSetId": "set-1", "$internal": "hidden"},
      "flags": {
        "pinned": {"state": "ENABLED", "defaultVariant": "medium",
          "variants": {"medium": {"size": 2}, "large": 3, "small": "s", "extra": [1, null]},
          "metadata": {"owner": "team-a", "cost": 1.5, "beta": true},
          "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "large", null]}}
      }
    }"#;
    let prepared = prepare_flags(config, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let flag = &prepared.cache_flags.unwrap()["pinned"];
    assert_eq!(
        flag.payload,
        r#"{"defaultVariant":"medium","key":"pinned","metadata":{"beta":true,"cost":1.5,"flagSetId":"set-1","owner":"team-a","version":3},"state":"ENABLED","targeting":{"if":[{"==":[{"var":"tier"},"premium"]},"large",null]},"variants":{"extra":[1,null],"large":3,"medium":{"size":2},"small":"s"}}"#
    );
    assert_eq!(flag.hash, 11987786144402723181);
    assert_eq!(prepared.hashes.unwrap()["pinned"], "cebbdc0c42dd50f3");
}

#[test]
fn forget_drops_only_the_given_hashes() {
    let prepared = prepare_flags(CONFIG, ValidationMode::Permissive);
    let cache_flags = prepared.cache_flags.unwrap();
    clear_cache();
    for pf in cache_flags.values() {
        eval_compile_bin(pf.hash, &pf.payload, "{}", TS);
    }
    assert_eq!(cache_len(), cache_flags.len());
    let mut flags = cache_flags.values();
    let gone = flags.next().unwrap();
    // A hash that is not cached and a repeated one count once.
    assert_eq!(forget([gone.hash, gone.hash, 0xdead_beef]), 1);
    assert_eq!(cache_len(), cache_flags.len() - 1);
    assert!(eval_cached_bin(gone.hash, "{}", TS).is_none());
    for pf in flags {
        assert!(eval_cached_bin(pf.hash, "{}", TS).is_some());
    }
    // A forgotten flag compiles again from its payload.
    eval_compile_bin(gone.hash, &gone.payload, "{}", TS);
    assert!(eval_cached_bin(gone.hash, "{}", TS).is_some());
    clear_cache();
}

/// Flags whose rules have the same canonical text: `same-a`, `same-b` and
/// `same-ref` (the same rule through a `$ref`, keys in another order), and
/// two fractional flags that bucket by their own flag key. `LIST` is a long
/// list, so the shared rule outweighs a flag's own bytes.
const SHARED: &str = r#"{
  "$evaluators": {"gate": {"if": [{"in": [{"var": "x"}, [LIST]]}, "on", "off"]}},
  "flags": {
    "same-a": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
      "targeting": {"if": [{"in": [{"var": "x"}, [LIST]]}, "on", "off"]}},
    "same-b": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": 1, "off": 0},
      "metadata": {"m": 1}, "targeting": {"if": [{"in": [{"var": "x"}, [LIST]]}, "on", "off"]}},
    "same-ref": {"variants": {"off": "o", "on": "n"}, "targeting": {"$ref": "gate"},
      "defaultVariant": "on", "state": "ENABLED"},
    "split-1": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "a", "b": "b"},
      "targeting": {"fractional": [["a", 50], ["b", 50]]}},
    "split-2": {"state": "ENABLED", "defaultVariant": "a", "variants": {"a": "a", "b": "b"},
      "targeting": {"fractional": [["a", 50], ["b", 50]]}}
  }
}"#;

/// The host's variant table entry of a payload (as in `cache_matches_stateful`).
fn entry_of<'a>(key: &'a str, payload: &'a Value) -> VariantTableEntry<'a> {
    let metadata = payload["metadata"].as_object().unwrap();
    VariantTableEntry {
        key,
        variants: payload["variants"]
            .as_object()
            .unwrap()
            .iter()
            .map(|(k, v)| (k.as_str(), v))
            .collect(),
        flag_metadata: if metadata.is_empty() {
            None
        } else {
            Some(
                metadata
                    .iter()
                    .map(|(k, v)| (k.clone(), v.clone()))
                    .collect(),
            )
        },
    }
}

/// Flags with equal rule texts compile once per instance and share the
/// compiled rule (#344); results are the stateful evaluator's, and the rule
/// lives as long as some cached flag holds it.
#[test]
fn equal_rules_compile_once() {
    let mode = ValidationMode::Permissive;
    let list: Vec<String> = (1..=300).map(|i| i.to_string()).collect();
    let config = SHARED.replace("LIST", &list.join(","));
    let cache_flags = prepare_flags(&config, mode).cache_flags.unwrap();
    assert_eq!(cache_flags.len(), 5);
    let mut stateful = FlagEvaluator::new(mode);
    let idx = stateful.update_state(&config).flag_indices.unwrap();

    clear_cache();
    let keys = ["same-a", "same-b", "same-ref", "split-1", "split-2"];
    let payloads: Vec<Value> = keys
        .iter()
        .map(|k| serde_json::from_str(&cache_flags[*k].payload).unwrap())
        .collect();
    let mut bytes = Vec::new();
    for (i, key) in keys.iter().enumerate() {
        let pf = &cache_flags[*key];
        eval_compile_bin(pf.hash, &pf.payload, "{}", TS);
        bytes.push(cache_bytes());
        // Rules: the `if` (shared by three flags), then the fractional.
        assert_eq!(cache_rules(), if i < 3 { 1 } else { 2 }, "{key}");
    }
    assert_eq!(cache_len(), 5);
    // A flag sharing a rule adds its own bytes only; a new rule adds its own.
    let rule = |key: &str| {
        payloads[keys.iter().position(|k| *k == key).unwrap()]["targeting"]
            .to_string()
            .len()
            * RULE_BYTES_PER_TEXT_BYTE
    };
    assert!(bytes[0] > rule("same-a"));
    assert!(bytes[1] - bytes[0] < rule("same-a"));
    assert!(bytes[2] - bytes[1] < rule("same-a"));
    // split-1 and split-2 differ only in their key's last character.
    assert_eq!(bytes[4] - bytes[3], bytes[3] - bytes[2] - rule("split-1"));

    let contexts = [
        json!({"x": 1, "targetingKey": "u1"}),
        json!({"x": 0, "targetingKey": "u2"}),
        json!({"targetingKey": "u3"}),
        json!({"targetingKey": "u4"}),
        json!({"targetingKey": "u5"}),
    ];
    let check = |key: &str| {
        let pf = &cache_flags[key];
        let payload = &payloads[keys.iter().position(|k| *k == key).unwrap()];
        for ctx in &contexts {
            let ctx = ctx.to_string();
            let bin = eval_cached_bin(pf.hash, &ctx, TS).expect("hit");
            let got =
                binary_result::decode(bin.code, bin.message.as_deref(), &entry_of(key, payload))
                    .unwrap();
            assert_eq!(
                serde_json::to_value(got).unwrap(),
                serde_json::to_value(stateful.evaluate_flag_by_index_str(idx[key], &ctx)).unwrap(),
                "{key} {ctx}"
            );
        }
    };
    keys.iter().for_each(|k| check(k));

    // The shared fractional rule buckets per flag key: for some targeting
    // key split-1 and split-2 (one compiled rule) give different variants,
    // each as the stateful evaluator gives it.
    let variant = |key: &str, ctx: &str| {
        let pf = &cache_flags[key];
        let payload = &payloads[keys.iter().position(|k| *k == key).unwrap()];
        let bin = eval_cached_bin(pf.hash, ctx, TS).expect("hit");
        let got = binary_result::decode(bin.code, bin.message.as_deref(), &entry_of(key, payload))
            .unwrap();
        let want = stateful.evaluate_flag_by_index_str(idx[key], ctx);
        assert_eq!(got.variant, want.variant, "{key} {ctx}");
        got.variant
    };
    let differ = (0..100)
        .map(|i| json!({"targetingKey": format!("user-{i}")}).to_string())
        .filter(|ctx| variant("split-1", ctx) != variant("split-2", ctx))
        .count();
    assert!(differ > 0, "split-1 and split-2 bucket alike for 100 keys");
    assert_eq!(cache_rules(), 2);

    // Forgetting flags keeps the rule for the others; the last one frees it.
    assert_eq!(forget([cache_flags["same-a"].hash]), 1);
    assert_eq!(cache_rules(), 2);
    check("same-b");
    check("same-ref");
    assert_eq!(
        forget([cache_flags["same-b"].hash, cache_flags["same-ref"].hash]),
        2
    );
    assert_eq!(cache_rules(), 1);
    check("split-2");
    // Compiling a forgotten flag again: same bytes as the first time.
    forget([cache_flags["split-1"].hash, cache_flags["split-2"].hash]);
    assert_eq!((cache_len(), cache_rules(), cache_bytes()), (0, 0, 0));
    let a = &cache_flags["same-a"];
    eval_compile_bin(a.hash, &a.payload, "{}", TS);
    assert_eq!(cache_bytes(), bytes[0]);
    // Compiling a cached hash again replaces it without counting it twice.
    eval_compile_bin(a.hash, &a.payload, "{}", TS);
    assert_eq!(
        (cache_len(), cache_rules(), cache_bytes()),
        (1, 1, bytes[0])
    );
    clear_cache();
    assert_eq!((cache_len(), cache_rules(), cache_bytes()), (0, 0, 0));
}

/// A `$ref` chain resolves to a rule nested deeper than serde_json's
/// recursion limit (128): preparing it must not parse the rule again (a
/// panic in WASM), hashes stay stable, and the cache evaluates it as the
/// stateful evaluator does (#277).
#[test]
fn deep_ref_chain_prepares() {
    // Resolving and compiling recurse per level: unoptimized frames need more
    // than a test thread's default stack.
    std::thread::Builder::new()
        .stack_size(64 << 20)
        .spawn(deep_ref_chain)
        .unwrap()
        .join()
        .unwrap();
}

fn deep_ref_chain() {
    // Two JSON levels per hop (object, array): ~260 levels, over the limit.
    let hops = 64;
    let mut evaluators = Map::new();
    for h in 0..hops {
        let next = if h + 1 < hops {
            json!({"$ref": format!("e{}", h + 1)})
        } else {
            json!({"var": "x"})
        };
        evaluators.insert(
            format!("e{h}"),
            json!({"if": [{"var": format!("c{h}")}, next, {"var": "y"}]}),
        );
    }
    let config = json!({
        "$evaluators": evaluators,
        "flags": {"f": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
            "targeting": {"if": [{"$ref": "e0"}, "on", "off"]}}}
    })
    .to_string();

    let prepared = prepare_flags(&config, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let pf = &prepared.cache_flags.as_ref().unwrap()["f"];
    let again = prepare_flags(&config, ValidationMode::Permissive);
    assert_eq!(again.cache_flags.unwrap()["f"].hash, pf.hash);
    assert_eq!(
        again.hashes.unwrap()["f"],
        prepared.hashes.as_ref().unwrap()["f"]
    );

    let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
    let resp = stateful.update_state(&config);
    assert!(resp.success, "{:?}", resp.error);
    let idx = resp.flag_indices.unwrap()["f"];
    let on = json!(true);
    let off = json!(false);
    let entry = VariantTableEntry {
        key: "f",
        variants: vec![("off", &off), ("on", &on)],
        flag_metadata: None,
    };
    clear_cache();
    let mut all_true = Map::new();
    for h in 0..hops {
        all_true.insert(format!("c{h}"), json!(true));
    }
    all_true.insert("x".into(), json!(true));
    for ctx in [Value::Object(all_true), json!({"y": true}), json!({})] {
        let ctx = ctx.to_string();
        let expected = stateful.evaluate_flag_by_index_str(idx, &ctx);
        let bin = eval_compile_bin(pf.hash, &pf.payload, &ctx, TS);
        let got = binary_result::decode(bin.code, bin.message.as_deref(), &entry).unwrap();
        assert_eq!(
            serde_json::to_value(got).unwrap(),
            serde_json::to_value(expected).unwrap(),
            "{ctx}"
        );
    }
}

/// #297: a `$ref` chain within every per-text limit that resolves deeper than
/// `MAX_RESOLVED_DEPTH` prepares (no stack overflow, on the default test
/// stack), and its flag is a PARSE_ERROR naming the limit when compiled from
/// its payload, as in the stateful evaluator.
#[test]
fn ref_chain_resolving_too_deep_prepares() {
    let hops = 64;
    let depth = 10;
    let mut evaluators = Map::new();
    for h in 0..hops {
        let mut rule = if h + 1 < hops {
            json!({"$ref": format!("e{}", h + 1)})
        } else {
            json!({"var": "x"})
        };
        for _ in 0..depth {
            rule = json!({"!": [rule]});
        }
        evaluators.insert(format!("e{h}"), rule);
    }
    let config = json!({
        "$evaluators": evaluators,
        "flags": {"f": {"state": "ENABLED", "defaultVariant": "on", "variants": {"on": true, "off": false},
            "targeting": {"if": [{"$ref": "e0"}, "on", "off"]}}}
    })
    .to_string();

    let prepared = prepare_flags(&config, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let pf = &prepared.cache_flags.as_ref().unwrap()["f"];
    clear_cache();
    let bin = eval_compile_bin(pf.hash, &pf.payload, r#"{"x": true}"#, TS);
    let on = json!(true);
    let off = json!(false);
    let entry = VariantTableEntry {
        key: "f",
        variants: vec![("off", &off), ("on", &on)],
        flag_metadata: None,
    };
    let got = binary_result::decode(bin.code, bin.message.as_deref(), &entry).unwrap();
    assert_eq!(
        got.error_code,
        Some(flagd_evaluator::types::ErrorCode::ParseError)
    );
    let message = got.error_message.unwrap_or_default();
    assert!(
        message.contains("deeper than the maximum of 256 levels"),
        "{message}"
    );
    // The stateful evaluator reports the same.
    let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
    assert!(stateful.update_state(&config).success);
    let expected = stateful.evaluate_bool("f", &json!({"x": true}));
    assert_eq!(expected.error_message.as_deref(), Some(message.as_str()));
    clear_cache();
}

/// The payload carries the rule's canonical text, the text the stateful
/// evaluator compiled (#365): not datalogic's printed form, which loses
/// information (`1e308*10` printed as `null`, `{"var":["x"]}` as
/// `{"var":"x"}`). Cache mode then answers as the stateful evaluator does.
#[test]
fn payload_targeting_is_the_parsed_text() {
    let config = r#"{"flags": {
      "overflow": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": "on", "off": "off"},
        "targeting": {"if": [{"==": [{"*": [1e308, 10]}, {"var": "x"}]}, "on", "off"]}},
      "var_array": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": "on", "off": "off"},
        "targeting": {"if": [{"==": [{"var": ["x"]}, 1]}, "on", "off"]}}
    }}"#;
    let parsed = flagd_evaluator::ParsingResult::parse(config).unwrap();
    let prepared = prepare_flags(config, ValidationMode::Permissive);
    assert!(prepared.update.success, "{:?}", prepared.update.error);
    let cache_flags = prepared.cache_flags.unwrap();
    let mut stateful = FlagEvaluator::new(ValidationMode::Permissive);
    let idx = stateful.update_state(config).flag_indices.unwrap();
    clear_cache();
    let contexts = [
        json!({"x": 1}),
        json!({"x": "a"}),
        json!({"x": -0.0}),
        json!({"x": null}),
        json!({}),
    ];
    for key in ["overflow", "var_array"] {
        let pf = &cache_flags[key];
        let text = parsed.flags[key].targeting.as_deref().unwrap().get();
        assert!(
            pf.payload.contains(&format!(r#""targeting":{text}"#)),
            "{key}: {} does not carry {text}",
            pf.payload
        );
        let names = ["off", "on"];
        let (on, off) = (json!("on"), json!("off"));
        let entry = VariantTableEntry {
            key,
            variants: vec![(names[0], &off), (names[1], &on)],
            flag_metadata: None,
        };
        for ctx in &contexts {
            let ctx = ctx.to_string();
            let expected = stateful.evaluate_flag_by_index_str(idx[key], &ctx);
            let bin = eval_compile_bin(pf.hash, &pf.payload, &ctx, TS);
            let got = binary_result::decode(bin.code, bin.message.as_deref(), &entry)
                .unwrap_or_else(|| panic!("{key} {ctx}: code {:#010x} does not decode", bin.code));
            assert_eq!(
                serde_json::to_value(got).unwrap(),
                serde_json::to_value(expected).unwrap(),
                "{key} {ctx}"
            );
        }
    }
    clear_cache();
}

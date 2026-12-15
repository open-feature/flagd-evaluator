//! Tests of incremental loads (#330): every update, incremental or not,
//! gives what a whole load of the same configuration gives.

use super::super::{FlagEvaluator, ValidationMode};
use super::{merge_order, LoadSince, StateDelta};
use crate::compile_cache::ReuseToken;
use crate::model::UpdateStateResponse;
use serde_json::Value;
use std::collections::HashMap;
use std::sync::Arc;

const MODES: [ValidationMode; 2] = [ValidationMode::Strict, ValidationMode::Permissive];

const CONTEXTS: [&str; 3] = [
    "",
    r#"{"targetingKey":"user-1","tier":"p","email":"a@x.io","version":"2.3.0"}"#,
    r#"{"targetingKey":"user-2","tier":"q","x":"v3"}"#,
];

/// Flag `i` of a test configuration; `v` is its version (a change).
fn flag(i: usize, v: usize) -> String {
    match i % 5 {
        0 => format!(
            r#""f{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v},"off":0}}}}"#
        ),
        1 => format!(
            r#""f{i}":{{"state":"ENABLED","defaultVariant":"off","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"$ref":"premium"}},"on","off"]}},"metadata":{{"n":{v}}}}}"#
        ),
        2 => format!(
            r#""f{i}":{{"state":"ENABLED","defaultVariant":"red","variants":{{"red":"r","green":"g"}},"targeting":{{"fractional":[["red",50],["green",{}]]}}}}"#,
            50 + v
        ),
        3 => format!(
            r#""f{i}":{{"state":"ENABLED","defaultVariant":"a","variants":{{"a":{{"l":1}},"b":{{"l":{v}}}}},"targeting":{{"if":[{{"sem_ver":[{{"var":"version"}},">=","2.{v}.0"]}},"b","a"]}}}}"#
        ),
        _ => format!(
            r#""f{i}":{{"state":"DISABLED","defaultVariant":"on","variants":{{"on":{v},"off":0}}}}"#
        ),
    }
}

/// A configuration of the flags `0..n` without `skip`, flag `i` at version
/// `versions(i)`, with the evaluator matching `tier` and flag-set id `set`.
fn config(n: usize, versions: impl Fn(usize) -> usize, tier: &str, set: &str) -> String {
    let flags: Vec<String> = (0..n).map(|i| flag(i, versions(i))).collect();
    format!(
        r#"{{"$evaluators":{{"premium":{{"==":[{{"var":"tier"}},"{tier}"]}}}},"flags":{{{}}},"metadata":{{"flagSetId":"{set}"}}}}"#,
        flags.join(",")
    )
}

/// A sync sequence: (configuration, expected to be incremental).
fn sequence() -> Vec<(String, Option<bool>)> {
    let v0 = |_| 1;
    let one = |i| if i == 6 { 2 } else { 1 };
    let three = |i| if (1..=3).contains(&i) { 2 } else { 1 };
    let most = |i| if i % 5 != 4 { 3 } else { 1 };
    vec![
        (config(40, v0, "p", "s"), Some(false)),
        // Nothing changed.
        (config(40, v0, "p", "s"), Some(true)),
        (config(40, one, "p", "s"), Some(true)),
        (config(40, three, "p", "s"), Some(true)),
        // Removed, then added flags.
        (config(30, three, "p", "s"), Some(true)),
        (config(36, three, "p", "s"), Some(true)),
        // Whitespace only.
        (
            config(36, three, "p", "s").replacen(r#""f7":{"#, r#""f7": {"#, 1),
            Some(true),
        ),
        // A top-level member changed: whole.
        (config(36, three, "q", "s"), Some(false)),
        (config(36, three, "q", "t"), Some(false)),
        // Most flags changed: whole, in both paths (the share check).
        (config(36, most, "q", "t"), Some(false)),
        // A rejection (strict) between two syncs.
        (
            config(36, most, "q", "t").replacen(
                r#""f2":{"state":"ENABLED""#,
                r#""f2":{"state":"BOGUS""#,
                1,
            ),
            None,
        ),
        // An invalid default variant: rejected in both modes.
        (
            config(36, most, "q", "t").replacen(
                r#""f5":{"state":"ENABLED","defaultVariant":"on""#,
                r#""f5":{"state":"ENABLED","defaultVariant":"nope""#,
                1,
            ),
            None,
        ),
        (config(36, one, "q", "t"), None),
        (
            config(36, one, "q", "t").replacen(r#""f9":"#, r#""f9a":"#, 1),
            Some(true),
        ),
    ]
}

/// Evaluates every index of both evaluators' plans against each context.
fn same_plans(a: &FlagEvaluator, b: &FlagEvaluator, what: &str) {
    assert_eq!(a.binary_plans.len(), b.binary_plans.len(), "{what}");
    let (mut ma, mut mb) = (String::new(), String::new());
    for index in 0..=a.binary_plans.len() as u32 {
        for context in CONTEXTS {
            ma.clear();
            mb.clear();
            assert_eq!(
                a.evaluate_by_index_into(index, context, 1_700_000_000, &mut ma),
                b.evaluate_by_index_into(index, context, 1_700_000_000, &mut mb),
                "{what}: index {index}, {context}"
            );
            assert_eq!(ma, mb, "{what}");
        }
    }
}

/// `update_state` through [`FlagEvaluator::load_since`] first, as
/// `update_state` does: the response and whether it was incremental.
fn update(ev: &mut FlagEvaluator, config: &str) -> (Value, bool) {
    match ev.load_since(config) {
        Some((changed, _)) => (
            serde_json::to_value(ev.loaded_response(changed)).unwrap(),
            true,
        ),
        None => (
            serde_json::to_value(ev.update_state(config)).unwrap(),
            false,
        ),
    }
}

#[test]
fn native_update_state_equals_a_whole_load() {
    for mode in MODES {
        let mut inc = FlagEvaluator::new(mode);
        let mut whole = FlagEvaluator::new(mode);
        for (step, (config, incremental)) in sequence().iter().enumerate() {
            let what = format!("{mode:?} step {step}");
            // A reused flag keeps its compiled rule.
            let before = inc
                .get_state()
                .and_then(|s| s.flags.get("f13"))
                .and_then(|f| f.compiled_targeting.clone());
            let (got, was) = update(&mut inc, config);
            whole.reuse.clear();
            let want = serde_json::to_value(whole.update_state(config)).unwrap();
            assert_eq!(got, want, "{what}");
            if let Some(expected) = incremental {
                if got["success"] == true {
                    assert_eq!(was, *expected, "{what}");
                }
            }
            if was && *incremental == Some(true) {
                let after = inc.get_state().unwrap().flags["f13"]
                    .compiled_targeting
                    .clone();
                assert!(Arc::ptr_eq(&before.unwrap(), &after.unwrap()), "{what}");
            }
            let (a, b) = (inc.get_state().unwrap(), whole.get_state().unwrap());
            assert_eq!(a.flags, b.flags, "{what}");
            assert_eq!(a.flag_set_metadata, b.flag_set_metadata, "{what}");
            assert_eq!(inc.flag_index_map, whole.flag_index_map, "{what}");
            assert_eq!(
                inc.required_context_keys, whole.required_context_keys,
                "{what}"
            );
            if got["success"] == true {
                // (The test clears the whole evaluator's tokens before it
                // loads: a rejection does not restore them.)
                assert_eq!(inc.reuse, whole.reuse, "{what}");
            }
            same_plans(&inc, &whole, &what);
            for key in &whole.flag_index_map {
                for context in CONTEXTS {
                    let ctx: Value =
                        serde_json::from_str(if context.is_empty() { "{}" } else { context })
                            .unwrap();
                    assert_eq!(
                        serde_json::to_value(inc.evaluate_flag(key, &ctx)).unwrap(),
                        serde_json::to_value(whole.evaluate_flag(key, &ctx)).unwrap(),
                        "{what}: {key}"
                    );
                }
            }
        }
    }
}

/// The caches a host keeps from update responses (the Python wrapper's).
#[derive(Debug, Default, PartialEq)]
struct Caches {
    pre_evaluated: HashMap<String, Value>,
    required: HashMap<String, Vec<String>>,
    indices: HashMap<String, u32>,
}

impl Caches {
    fn whole(r: &UpdateStateResponse) -> Self {
        Caches {
            pre_evaluated: r
                .pre_evaluated
                .iter()
                .flatten()
                .map(|(k, v)| (k.clone(), serde_json::to_value(v).unwrap()))
                .collect(),
            required: r.required_context_keys.clone().unwrap_or_default(),
            indices: r.flag_indices.clone().unwrap_or_default(),
        }
    }

    fn apply(&mut self, r: &UpdateStateResponse, delta: Option<&StateDelta>) {
        let Some(delta) = delta else {
            *self = Self::whole(r);
            return;
        };
        for key in delta.loaded.iter().chain(&delta.removed) {
            self.pre_evaluated.remove(key);
            self.required.remove(key);
        }
        self.pre_evaluated.extend(Self::whole(r).pre_evaluated);
        self.required
            .extend(r.required_context_keys.clone().unwrap_or_default());
        if delta.keys_changed {
            self.indices = r.flag_indices.clone().unwrap_or_default();
        }
    }
}

/// A host that applies `update_state_delta`'s responses has the caches of a
/// whole load's response, and `changedFlags` is the whole load's.
#[test]
fn delta_caches_equal_a_whole_load() {
    for mode in MODES {
        let mut inc = FlagEvaluator::new(mode);
        let mut whole = FlagEvaluator::new(mode);
        let mut caches = Caches::default();
        let mut deltas = 0;
        for (step, (config, _)) in sequence().iter().enumerate() {
            let what = format!("{mode:?} step {step}");
            let (got, delta) = inc.update_state_delta(config);
            whole.reuse.clear();
            let want = whole.update_state(config);
            assert_eq!(got.success, want.success, "{what}");
            assert_eq!(got.changed_flags, want.changed_flags, "{what}");
            assert_eq!(got.error, want.error, "{what}");
            if !got.success {
                assert!(delta.is_none(), "{what}");
                continue;
            }
            deltas += delta.is_some() as usize;
            caches.apply(&got, delta.as_ref());
            assert_eq!(caches, Caches::whole(&want), "{what}");
        }
        assert!(deltas >= 5, "{mode:?}: {deltas} delta responses");
    }
}

/// What a WASM host holds of a lean load (#330): the instance (a copy of
/// the current generation), each flag's entry and token by index, and the
/// flag-set metadata.
struct Host {
    instance: FlagEvaluator,
    entries: Vec<Value>,
    tokens: Vec<ReuseToken>,
    metadata: Value,
    /// The configuration the host serves.
    config: String,
}

fn decode_tokens(bytes: &[u8]) -> Vec<ReuseToken> {
    bytes
        .as_chunks::<{ ReuseToken::RECORD }>()
        .0
        .iter()
        .map(|record| ReuseToken::from_record(record))
        .collect()
}

/// A whole load in a fresh instance (the validator image): the host state,
/// or the rejection.
fn whole_load(mode: ValidationMode, config: &str) -> Result<Host, Value> {
    let mut instance = FlagEvaluator::new(mode);
    match instance.load_lean_since(config, &[]) {
        LoadSince::Loaded {
            response: bytes,
            tokens,
        } => {
            let r: Value = serde_json::from_slice(&bytes).unwrap();
            assert!(r.get("incremental").is_none());
            let entries = r["flags"].as_array().unwrap().clone();
            let tokens = decode_tokens(&tokens);
            assert_eq!(tokens.len(), entries.len());
            Ok(Host {
                instance,
                entries,
                tokens,
                metadata: r["flagSetMetadata"].clone(),
                config: config.to_string(),
            })
        }
        LoadSince::Rejected(rejected) => Err(serde_json::to_value(rejected).unwrap()),
        LoadSince::Reload(reason) => panic!("whole load refused: {reason}"),
    }
}

/// Syncs `host` to `config` as the WASM hosts do: incremental in the
/// current instance, or else a whole load in a fresh one. Whether it was
/// incremental, or the rejection (the host is unchanged).
fn sync(host: &mut Host, mode: ValidationMode, config: &str) -> Result<bool, Value> {
    // The probe, in another instance (as the hosts ask it in the one a whole
    // load runs in): when it says no, the load refuses.
    let possible = FlagEvaluator::new(mode).load_since_possible(config, &host.tokens);
    let outcome = host.instance.load_lean_since(config, &host.tokens);
    if !possible {
        assert!(matches!(outcome, LoadSince::Reload(_)), "probe said no");
    }
    match outcome {
        LoadSince::Loaded {
            response: bytes,
            tokens,
        } => {
            let r: Value = serde_json::from_slice(&bytes).unwrap();
            assert_eq!(r["incremental"], true);
            let stale: Vec<usize> = r["stale"]
                .as_array()
                .unwrap()
                .iter()
                .map(|v| v.as_u64().unwrap() as usize)
                .collect();
            let at: Vec<usize> = r["at"]
                .as_array()
                .unwrap()
                .iter()
                .map(|v| v.as_u64().unwrap() as usize)
                .collect();
            let count = r["count"].as_u64().unwrap() as usize;
            let new = r["flags"].as_array().unwrap();
            let tokens = decode_tokens(&tokens);
            assert_eq!((at.len(), tokens.len()), (new.len(), new.len()));
            let mut entries: Vec<Option<Value>> = vec![None; count];
            let mut merged = vec![ReuseToken::NONE; count];
            let mut taken = vec![false; count];
            for (j, &i) in at.iter().enumerate() {
                entries[i] = Some(new[j].clone());
                merged[i] = tokens[j];
                taken[i] = true;
            }
            let mut free = (0..count).filter(|i| !taken[*i]);
            for (i, entry) in host.entries.drain(..).enumerate() {
                if !stale.contains(&i) {
                    let slot = free.next().expect("more kept flags than slots");
                    entries[slot] = Some(entry);
                    merged[slot] = host.tokens[i];
                }
            }
            assert!(free.next().is_none());
            host.entries = entries.into_iter().map(Option::unwrap).collect();
            host.tokens = merged;
            host.metadata = r["flagSetMetadata"].clone();
            host.config = config.to_string();
            Ok(true)
        }
        LoadSince::Reload(reason) => {
            // When the probe said yes, the load refused for a later reason.
            if possible {
                assert!(
                    reason.contains("rejected") || reason.contains("budget"),
                    "probe said yes, refused: {reason}"
                );
            }
            // The hosts load in a copy of the current instance, and discard
            // it on a refusal: a refusal after loading began leaves it with
            // nothing loaded. The test loads in place, so it rebuilds the
            // instance of the configuration served.
            if !host.instance.loaded {
                assert!(host.instance.binary_plans.is_empty());
                host.instance = whole_load(mode, &host.config).unwrap().instance;
            }
            *host = whole_load(mode, config)?;
            Ok(false)
        }
        LoadSince::Rejected(_) => panic!("an incremental load does not reject"),
    }
}

#[test]
fn lean_load_since_equals_a_whole_load() {
    for mode in MODES {
        let mut host: Option<Host> = None;
        for (step, (config, incremental)) in sequence().iter().enumerate() {
            let what = format!("{mode:?} step {step}");
            let want = whole_load(mode, config);
            let got = match host.as_mut() {
                None => whole_load(mode, config).map(|h| {
                    host = Some(h);
                    false
                }),
                Some(h) => sync(h, mode, config),
            };
            // The same rejection; the host keeps serving.
            let (got, want) = match (got, want) {
                (Err(a), Err(b)) => {
                    assert_eq!(a, b, "{what}");
                    continue;
                }
                (Ok(got), Ok(want)) => (got, want),
                (got, want) => panic!("{what}: {got:?} vs {:?}", want.err()),
            };
            if let Some(expected) = incremental {
                assert_eq!(got, *expected, "{what}");
            }
            let h = host.as_ref().unwrap();
            assert_eq!(h.entries, want.entries, "{what}");
            assert_eq!(h.tokens, want.tokens, "{what}");
            assert_eq!(h.metadata, want.metadata, "{what}");
            same_plans(&h.instance, &want.instance, &what);
        }
    }
}

/// The whole load's response is `load_flags`' (the tokens come apart).
#[test]
fn whole_load_is_load_flags() {
    for mode in MODES {
        let c = config(12, |_| 1, "p", "s");
        let mut plain = FlagEvaluator::new(mode);
        let want = plain.load_lean(&c).unwrap();
        let LoadSince::Loaded { response, tokens } =
            FlagEvaluator::new(mode).load_lean_since(&c, &[])
        else {
            unreachable!()
        };
        assert_eq!(response, want);
        assert_eq!(tokens.len(), 12 * ReuseToken::RECORD);
    }
}

/// Tokens that are not the loaded flags', and a configuration without a
/// reused flag, are refused; the instance keeps its state.
#[test]
fn refusals_change_nothing() {
    let mode = ValidationMode::Strict;
    let c = config(20, |_| 1, "p", "s");
    let mut host = whole_load(mode, &c).unwrap();
    let plans = host.instance.binary_plans.len();
    for (config, tokens) in [
        (c.clone(), host.tokens[1..].to_vec()),
        (config(20, |_| 1, "q", "s"), host.tokens.clone()),
        (config(20, |_| 2, "p", "s"), host.tokens.clone()),
        ("{".to_string(), host.tokens.clone()),
    ] {
        assert!(matches!(
            host.instance.load_lean_since(&config, &tokens),
            LoadSince::Reload(_)
        ));
        assert_eq!(host.instance.binary_plans.len(), plans);
    }
    // A fresh instance has no loaded flags to reuse.
    assert!(matches!(
        FlagEvaluator::new(mode).load_lean_since(&c, &host.tokens),
        LoadSince::Reload(_)
    ));
    assert_eq!(sync(&mut host, mode, &c), Ok(true));
}

/// Flags whose `$ref`s fan out over the configuration's budget, a flag over
/// its own cap and a too-deep flag: every sync equals a whole load.
#[test]
fn ref_limits_equal_a_whole_load() {
    let fan = |refs: &[usize], pad: usize| {
        let items: Vec<String> = (0..60).map(|i| format!(r#""v{i}""#)).collect();
        let mut flags: Vec<String> = refs
            .iter()
            .enumerate()
            .map(|(i, m)| {
                format!(
                    r#""b{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"or":[{}]}},"on","off"]}}}}"#,
                    vec![r#"{"$ref":"e"}"#; *m].join(",")
                )
            })
            .collect();
        flags.extend((0..30).map(|i| flag(100 + i, 1)));
        format!(
            r#"{{"$evaluators":{{"e":{{"in":[{{"var":"x"}},[{}]]}},"premium":{{"==":[{{"var":"tier"}},"p"]}}}},"flags":{{{}}}}}{}"#,
            items.join(","),
            flags.join(","),
            " ".repeat(pad)
        )
    };
    let nest = |n: usize, leaf: &str| format!("{}{}{}", r#"{"!":"#.repeat(n), leaf, "}".repeat(n));
    // Resolved through three evaluators of 100 levels each: too deep.
    let deep = |v: usize| {
        config(30, |i| if i == 3 { v } else { 1 }, "p", "s")
            .replacen(
                r#""$evaluators":{"#,
                &format!(
                    r#""$evaluators":{{"e0":{},"e1":{},"e2":{},"#,
                    nest(100, r#"{"$ref":"e1"}"#),
                    nest(100, r#"{"$ref":"e2"}"#),
                    nest(100, r#"{"var":"x"}"#)
                ),
                1,
            )
            .replacen(
                r#""flags":{"#,
                r#""flags":{"deep":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"e0"},"on","off"]}},"#,
                1,
            )
    };
    let sequences: Vec<(ValidationMode, Vec<String>)> = vec![
        (
            ValidationMode::Strict,
            vec![
                fan(&[2, 2, 2, 2], 0),
                fan(&[2, 3, 2, 2], 0),
                fan(&[2, 3, 40, 2], 0),
                fan(&[60, 60, 60, 60], 0),
                fan(&[60, 61, 60, 60], 0),
                fan(&[1, 1, 1, 1], 0),
                fan(&[1, 1, 1, 90], 0),
                fan(&[1, 1, 1, 90], 0),
            ],
        ),
        (
            ValidationMode::Permissive,
            vec![deep(1), deep(1), deep(2), deep(2)],
        ),
    ];
    for (mode, configs) in sequences {
        let mut native = FlagEvaluator::new(mode);
        let mut host: Option<Host> = None;
        for (step, c) in configs.iter().enumerate() {
            let what = format!("{mode:?} step {step}");
            let mut whole = FlagEvaluator::new(mode);
            let want = serde_json::to_value(whole.update_state(c)).unwrap();
            let (got, _) = update(&mut native, c);
            // changedFlags differ from a fresh evaluator's; compare the rest.
            let strip = |mut v: Value| {
                v["changedFlags"] = Value::Null;
                v
            };
            assert_eq!(strip(got), strip(want), "{what}");
            same_plans(&native, &whole, &what);
            let w = whole_load(mode, c).unwrap();
            match host.as_mut() {
                None => host = Some(whole_load(mode, c).unwrap()),
                Some(h) => {
                    sync(h, mode, c).unwrap();
                }
            }
            let h = host.as_ref().unwrap();
            assert_eq!(h.entries, w.entries, "{what}");
            assert_eq!(h.tokens, w.tokens, "{what}");
            same_plans(&h.instance, &w.instance, &what);
        }
    }
}

#[test]
fn merge_order_of_sorted_lists() {
    let order = |l: &[&str], r: &[&str]| merge_order(l.iter().copied(), r.iter().copied());
    assert_eq!(
        order(&["a", "c"], &["b", "d"]),
        Some(vec![false, true, false, true])
    );
    assert_eq!(order(&[], &["a"]), Some(vec![true]));
    assert_eq!(order(&["a", "b"], &["b"]), None);
    assert_eq!(order(&["b", "a"], &[]), None);
}

/// The flags of `config` the validator module would validate again with
/// `known` (#348): `None` when it validates the whole configuration.
#[cfg(feature = "validation")]
fn revalidated(config: &str, known: &[ReuseToken]) -> Option<Vec<String>> {
    let reduced = crate::compile_cache::unknown_flags_config(config, known)?;
    let v: Value = serde_json::from_str(&reduced).unwrap();
    Some(v["flags"].as_object().unwrap().keys().cloned().collect())
}

/// The reuse tokens the Rust API holds after each update, whole or
/// incremental (`update_state_delta`), are the ones the validator module
/// hashes (#348): `validate_config_since` with them validates none of the
/// loaded flags again, and only a flag changed afterwards.
#[cfg(feature = "validation")]
#[test]
fn tokens_after_incremental_loads_are_the_validators() {
    let mut e = FlagEvaluator::new(ValidationMode::Strict);
    let mut deltas = 0;
    for (step, (config, _)) in sequence().iter().enumerate() {
        let (got, delta) = e.update_state_delta(config);
        if !got.success {
            continue;
        }
        deltas += delta.is_some() as usize;
        assert_eq!(e.reuse.len(), e.flag_index_map.len(), "step {step}");
        assert_eq!(
            revalidated(config, &e.reuse),
            Some(Vec::new()),
            "step {step}: every loaded flag's token is known"
        );
        // A flag changed after this load is the only one validated again.
        let changed = config.replacen(
            r#""f0":{"state":"ENABLED","defaultVariant":"on","variants":{"on":"#,
            r#""f0":{"state":"ENABLED","defaultVariant":"on","variants":{"on":7"#,
            1,
        );
        if changed != *config {
            assert_eq!(
                revalidated(&changed, &e.reuse),
                Some(vec!["f0".to_string()]),
                "step {step}"
            );
        }
    }
    assert!(deltas >= 5, "{deltas} incremental loads");
}

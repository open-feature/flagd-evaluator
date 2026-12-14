//! Per-instance compile cache: the host keeps the flag state, instances compile.
//!
//! The host keeps, per flag, a self-contained payload (variants, default
//! variant, merged metadata and the canonical targeting rule, i.e.
//! `Logic::to_json()` of the compiled rule with `$ref`s already resolved) and
//! a 64-bit FNV-1a hash of that payload. Instances hold no flag state, only a
//! cache `hash -> compiled flag` filled on first use:
//!
//! - [`prepare_flags`]: validates and parses a configuration once and returns
//!   the payloads and hashes plus the usual host caches (pre-evaluated
//!   results, required context keys, flag-set metadata).
//! - [`eval_cached_bin`]: evaluates a cached flag, or reports a miss.
//! - [`eval_compile_bin`]: compiles a payload, caches it, evaluates it.
//! - [`eval_cached_batch_bin`]: evaluates many cached flags against one
//!   context, parsed once (misses are reported, the host compiles them).
//! - [`clear_cache`]: drops every cached flag (on configuration change).
//! - [`prepare_flags_since`]: [`prepare_flags`] for a host that holds the
//!   result of an earlier one: prepares only the flags that changed (#274).
//! - [`forget`]: drops the cached flags of the given hashes (a host that keeps
//!   prepared flags itself evicts the ones it no longer references).
//!
//! The hash covers everything evaluation reads, so a stale hit is impossible.

use crate::binary_result::BinaryResult;
use crate::binary_result::HAS_MESSAGE;
use crate::evaluator::{BinaryPlan, FlagEvaluator, ValidationMode};
use crate::model::{FeatureFlag, UpdateStateResponse};
use crate::operators::engine;
use crate::types::{ErrorCode, EvaluationResult};
use serde::Serialize;
use serde_json::value::RawValue;
use serde_json::Value;
use std::cell::RefCell;
use std::collections::HashMap;
use std::sync::Arc;

/// FNV-1a, 64 bit.
pub fn fnv1a64(bytes: &[u8]) -> u64 {
    fnv1a64_update(FNV_OFFSET, bytes)
}

const FNV_OFFSET: u64 = 0xcbf2_9ce4_8422_2325;

/// FNV-1a over `bytes`, continuing from `h`.
fn fnv1a64_update(mut h: u64, bytes: &[u8]) -> u64 {
    for b in bytes {
        h ^= u64::from(*b);
        h = h.wrapping_mul(0x0000_0100_0000_01b3);
    }
    h
}

/// One flag as the host stores it.
#[derive(Debug, Serialize)]
pub struct PreparedFlag {
    pub hash: u64,
    pub payload: String,
}

/// [`prepare_flags`] response: the update_state response (without
/// `changedFlags` and `flagIndices`) plus `cacheFlags` and `hashes`.
#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PrepareResponse {
    #[serde(flatten)]
    pub update: crate::model::UpdateStateResponse,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub cache_flags: Option<HashMap<String, PreparedFlag>>,
    /// Definition hash of every flag (hex), for host-side `changedFlags`:
    /// added + removed + hash differs (same fields `FeatureFlag::eq` compares,
    /// so the same flags `update_state` reports).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub hashes: Option<HashMap<String, String>>,
}

/// Hash of the fields `FeatureFlag::eq` compares, over canonical (sorted-key)
/// JSON.
pub fn flag_hash(flag: &FeatureFlag) -> u64 {
    // A tuple serializes as a JSON array. The targeting text is written as
    // is: parsing it again would fail on rules nested deeper than serde_json's
    // recursion limit, which resolved `$ref` chains can be.
    let canonical = serde_json::to_string(&(
        &flag.key,
        &flag.state,
        &flag.default_variant,
        serde_json::to_value(&flag.variants).unwrap_or(Value::Null),
        &flag.targeting,
        serde_json::to_value(&flag.metadata).unwrap_or(Value::Null),
    ))
    .unwrap_or_default();
    match &flag.resolve_error {
        // Appended only when set, so the hashes of other flags do not change.
        Some(message) => fnv1a64(format!("{}{}", canonical, message).as_bytes()),
        None => fnv1a64(canonical.as_bytes()),
    }
}

/// A flag's payload for [`eval_compile_bin`]: a JSON object with its keys in
/// sorted order, as a `serde_json::Value` object prints them.
#[derive(Serialize)]
#[serde(rename_all = "camelCase")]
struct Payload<'a> {
    #[serde(skip_serializing_if = "Option::is_none")]
    default_variant: Option<&'a str>,
    key: &'a str,
    metadata: Value,
    #[serde(skip_serializing_if = "Option::is_none")]
    resolve_error: Option<&'a str>,
    state: &'a str,
    targeting: Option<Box<RawValue>>,
    variants: Value,
}

/// True when a compiled rule's result cannot depend on the context: it reads
/// no data (no `var`, `missing`, `$flagd`, no context-reading custom operator
/// such as `fractional`, whose implicit bucketing key comes from the context
/// even with a single bucket) and reads no clock.
pub fn is_context_independent(logic: &datalogic_rs::Logic) -> bool {
    let facts = logic.facts();
    !facts.reads_data() && facts.is_deterministic()
}

impl PrepareResponse {
    /// The response of a configuration that could not be prepared: the
    /// [`UpdateStateResponse::rejected`] shape, with no flags.
    pub fn rejected(error: impl Into<String>) -> Self {
        Self {
            update: UpdateStateResponse::rejected(error),
            cache_flags: None,
            hashes: None,
        }
    }
}

/// `map` as a JSON object with its keys inserted in sorted order.
fn sorted_object(map: &HashMap<String, Value>) -> Value {
    let sorted: std::collections::BTreeMap<_, _> = map.iter().collect();
    Value::Object(
        sorted
            .into_iter()
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect(),
    )
}

/// Validates and parses `config` (JSON, or YAML when it does not start with
/// `{`) once and builds the per-flag payloads for
/// every flag that needs targeting evaluation (static and disabled flags are
/// in `preEvaluated`).
pub fn prepare_flags(config: &str, mode: ValidationMode) -> PrepareResponse {
    let mut ev = FlagEvaluator::new(mode);
    // One load, inside the caller's `$ref` scope (prepare_flags_since): no
    // reuse tokens of its own.
    ev.load_whole_only();
    let update = ev.update_state_json_or_yaml(config);
    if !update.success {
        return PrepareResponse {
            update,
            cache_flags: None,
            hashes: None,
        };
    }
    let mut update = update;
    // A fresh evaluator reports every flag as changed; the host diffs `hashes`.
    update.changed_flags = None;
    update.flag_indices = None;
    let Some(state) = ev.get_state() else {
        return PrepareResponse::rejected("No state after a successful update");
    };
    let mut pre = update.pre_evaluated.take().unwrap_or_default();
    let mut out = HashMap::new();
    let mut hashes = HashMap::with_capacity(state.flags.len());
    for (key, flag) in &state.flags {
        hashes.insert(key.clone(), format!("{:016x}", flag_hash(flag)));
        if pre.contains_key(key) {
            continue;
        }
        // Constant folding: a context-independent rule is resolved once. Only
        // successful resolutions are cached, so error messages keep their shape.
        if flag.state != "DISABLED"
            && flag
                .compiled_targeting
                .as_deref()
                .is_some_and(is_context_independent)
        {
            let r = ev.evaluate_flag_str(key, "", true);
            if r.error_code.is_none()
                && matches!(
                    r.reason,
                    crate::types::ResolutionReason::TargetingMatch
                        | crate::types::ResolutionReason::Default
                        | crate::types::ResolutionReason::Fallback
                )
            {
                pre.insert(key.clone(), r);
                continue;
            }
        }
        // The compiled rule, with sorted keys; as datalogic prints it when it
        // is nested deeper than serde_json parses; the source text when it
        // did not compile. Never parsed into a tree that is then dropped.
        let targeting = match &flag.compiled_targeting {
            Some(logic) => {
                let json = logic.to_json();
                match serde_json::from_str::<Value>(&json) {
                    Ok(v) => serde_json::value::to_raw_value(&v).ok(),
                    Err(_) => RawValue::from_string(json).ok(),
                }
            }
            None => flag.targeting.clone(),
        };
        let metadata = FlagEvaluator::merge_metadata(&state.flag_set_metadata, &flag.metadata)
            .unwrap_or_default();
        // Sorted for a stable hash (HashMap iteration order is not).
        let payload = serde_json::to_string(&Payload {
            default_variant: flag.default_variant.as_deref(),
            key,
            metadata: sorted_object(&metadata),
            resolve_error: flag.resolve_error.as_deref(),
            state: &flag.state,
            targeting,
            variants: sorted_object(&flag.variants),
        })
        .unwrap_or_default();
        out.insert(
            key.clone(),
            PreparedFlag {
                hash: fnv1a64(payload.as_bytes()),
                payload,
            },
        );
    }
    if let Some(keys) = update.required_context_keys.as_mut() {
        keys.retain(|k, _| out.contains_key(k));
    }
    update.pre_evaluated = Some(pre);
    PrepareResponse {
        update,
        cache_flags: Some(out),
        hashes: Some(hashes),
    }
}

/// What a host keeps per prepared flag to have [`prepare_flags_since`] reuse
/// it: the flag's 128-bit reuse hash (FNV-1a over its key and source text,
/// the rest of the configuration's source text, the validation mode and the
/// crate version) and the `$ref` budget it took.
///
/// A token is opaque to the host. It travels as a string of 48 hex digits,
/// the [`ReuseToken::RECORD`]-byte record `known` takes (the hash and the
/// cost, little-endian), so no JSON number loses precision on its way.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct ReuseToken {
    pub hash: u128,
    pub cost: u64,
}

impl ReuseToken {
    /// Bytes of a token's record in `known`.
    pub const RECORD: usize = 24;

    /// The token of a flag that is never reused (all zero: matches nothing).
    pub const NONE: ReuseToken = ReuseToken { hash: 0, cost: 0 };

    /// Appends the record of each of `tokens`, hex-encoded, to `out`.
    pub(crate) fn write_hex<'t>(out: &mut Vec<u8>, tokens: impl Iterator<Item = &'t ReuseToken>) {
        const HEX: &[u8; 16] = b"0123456789abcdef";
        for t in tokens {
            for b in t.record() {
                out.push(HEX[usize::from(b >> 4)]);
                out.push(HEX[usize::from(b & 15)]);
            }
        }
    }

    /// The token of a record (`bytes` is [`Self::RECORD`] long).
    pub fn from_record(bytes: &[u8]) -> Self {
        Self {
            hash: u128::from_le_bytes(bytes[..16].try_into().unwrap_or_default()),
            cost: u64::from_le_bytes(bytes[16..24].try_into().unwrap_or_default()),
        }
    }

    /// The token's record.
    pub fn record(&self) -> [u8; Self::RECORD] {
        let mut r = [0u8; Self::RECORD];
        r[..16].copy_from_slice(&self.hash.to_le_bytes());
        r[16..].copy_from_slice(&self.cost.to_le_bytes());
        r
    }
}

impl Serialize for ReuseToken {
    fn serialize<S: serde::Serializer>(&self, s: S) -> Result<S::Ok, S::Error> {
        use std::fmt::Write;
        let mut hex = String::with_capacity(2 * Self::RECORD);
        for b in self.record() {
            let _ = write!(hex, "{:02x}", b);
        }
        s.serialize_str(&hex)
    }
}

/// [`prepare_flags_since`] response: a [`PrepareResponse`] plus what the
/// host needs to merge it with the result it holds.
#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PrepareSinceResponse {
    #[serde(flatten)]
    pub prepare: PrepareResponse,
    /// The response holds only the flags that changed: every other flag is
    /// one the host holds (a known token that is not `stale`). When false,
    /// the response holds every flag and replaces what the host holds
    /// (absent when false).
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub incremental: bool,
    /// Indices of the known tokens that matched no flag (changed or
    /// removed); the host drops those flags. Every index when not
    /// incremental; none for a rejected configuration.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub stale: Vec<u32>,
    /// The token of each flag in the response that a later call can reuse
    /// (flags whose `$ref` resolution stopped at a limit have none).
    #[serde(skip_serializing_if = "HashMap::is_empty")]
    pub reuse: HashMap<String, ReuseToken>,
}

/// [`prepare_flags`] for a host that holds the result of earlier calls:
/// `known` are the tokens of the flags it holds. A flag whose token is known
/// is not prepared again; the others (changed or new) are prepared from a
/// configuration holding only them and the rest of the configuration as
/// is, so validation, `$ref` resolution and payloads are those of the whole
/// configuration (validation is flag by flag, see
/// `validation::validate_flag_by_flag`; the `$ref` budget is the whole
/// configuration's, less what the known flags took).
///
/// Tokens hash source text, not parsed values: a flag whose text changes
/// in whitespace or key order only is prepared again (with the same
/// result), and a change of any top-level member other than `flags`
/// (`$evaluators`, flag-set `metadata`, ...), even in whitespace, changes
/// every flag's token, so the whole configuration is prepared. A flag set
/// whose metadata carries a changing value (a version, a timestamp) is
/// therefore prepared whole on every call.
///
/// Falls back to a whole [`prepare_flags`] (`incremental: false`) when no
/// token is known or matches, for a configuration it does not split (not
/// an object, a duplicate top-level key, `flags` not an object, over a
/// limit), when the changed flags run out of the shared `$ref` budget, and
/// for a rejected configuration (for the whole configuration's error).
pub fn prepare_flags_since(
    config: &str,
    mode: ValidationMode,
    known: &[ReuseToken],
) -> PrepareSinceResponse {
    let json: std::borrow::Cow<str> = if crate::yaml::is_json(config) {
        config.into()
    } else {
        match crate::limits::check_config_size("Config", config.len())
            .and_then(|()| crate::yaml::yaml_to_json(config))
        {
            Ok(json) => json.into(),
            Err(_) => return prepare_whole(config, mode, known.len(), false),
        }
    };
    // The JSON from here on: the same prepare as the original text (YAML
    // is converted as update_state converts it), without converting again.
    if known.is_empty() {
        return prepare_whole(&json, mode, 0, true);
    }
    // Everything of the split and the matching is dropped before a prepare
    // runs, so none of it adds to the prepare's peak memory.
    let Some(plan) = Incremental::plan(&json, mode, known) else {
        return prepare_whole(&json, mode, known.len(), true);
    };
    let (prepare, recorded) = crate::model::resolve_scope::scoped(Some(plan.budget), || {
        prepare_flags(&plan.reduced, mode)
    });
    if !prepare.update.success || recorded.exhausted {
        drop(prepare);
        return prepare_whole(&json, mode, known.len(), true);
    }
    let reuse = plan
        .changed
        .into_iter()
        .filter(|(key, _)| !recorded.limited.contains(key))
        .map(|(key, hash)| {
            let cost = recorded.costs.get(&key).copied().unwrap_or(0) as u64;
            (key, ReuseToken { hash, cost })
        })
        .collect();
    PrepareSinceResponse {
        prepare,
        incremental: true,
        stale: plan.stale,
        reuse,
    }
}

/// An incremental prepare, planned: the configuration with only the changed
/// flags, the `$ref` budget left for them, their keys and hashes, and the
/// stale known tokens.
pub(crate) struct Incremental {
    pub(crate) reduced: String,
    pub(crate) budget: usize,
    pub(crate) changed: Vec<(String, u128)>,
    pub(crate) stale: Vec<u32>,
}

impl Incremental {
    /// `None` when the configuration does not split, no token matches, or
    /// the known flags took more than the budget: prepare it whole.
    pub(crate) fn plan(json: &str, mode: ValidationMode, known: &[ReuseToken]) -> Option<Self> {
        let split = Split::of(json, mode)?;
        // A zero hash is the record of a flag without a token (stateful
        // loads, see `tokens_of`): it matches nothing.
        let known_cost: HashMap<u128, u64> = known
            .iter()
            .filter(|t| t.hash != 0)
            .map(|t| (t.hash, t.cost))
            .collect();
        let mut matched = std::collections::HashSet::new();
        let mut reused_cost: u64 = 0;
        let mut changed = Vec::new();
        for (key, raw) in &split.flags {
            let hash = split.flag_hash(key, raw);
            match known_cost.get(&hash) {
                Some(cost) => {
                    matched.insert(hash);
                    reused_cost = reused_cost.saturating_add(*cost);
                }
                None => changed.push((key.as_str(), *raw, hash)),
            }
        }
        let budget = crate::limits::resolve_budget(json.len()) as u64;
        if matched.is_empty() || reused_cost > budget {
            return None;
        }
        let reduced = split.reduced(changed.iter().map(|(k, raw, _)| (*k, *raw)));
        let stale = known
            .iter()
            .enumerate()
            .filter(|(_, t)| !matched.contains(&t.hash))
            .map(|(i, _)| i as u32)
            .collect();
        Some(Incremental {
            reduced,
            budget: (budget - reused_cost) as usize,
            changed: changed
                .into_iter()
                .map(|(k, _, h)| (k.to_string(), h))
                .collect(),
            stale,
        })
    }
}

/// [`prepare_flags_since`] preparing the whole configuration: every known
/// token is stale. With `tokens`, `config` is JSON, and every flag of it
/// that a later call can reuse gets a token, hashed after the prepare (so
/// the split adds nothing to the prepare's peak memory).
fn prepare_whole(
    config: &str,
    mode: ValidationMode,
    known: usize,
    tokens: bool,
) -> PrepareSinceResponse {
    let (prepare, recorded) =
        crate::model::resolve_scope::scoped(None, || prepare_flags(config, mode));
    if !prepare.update.success {
        return PrepareSinceResponse {
            prepare,
            incremental: false,
            stale: Vec::new(),
            reuse: HashMap::new(),
        };
    }
    let mut reuse = HashMap::new();
    if let (true, Some(prepared)) = (tokens, prepare.hashes.as_ref()) {
        if let Some(split) = Split::of(config, mode) {
            for (key, raw) in &split.flags {
                if prepared.contains_key(key) && !recorded.limited.contains(key) {
                    let cost = recorded.costs.get(key).copied().unwrap_or(0) as u64;
                    let hash = split.flag_hash(key, raw);
                    reuse.insert(key.clone(), ReuseToken { hash, cost });
                }
            }
        }
    }
    PrepareSinceResponse {
        prepare,
        incremental: false,
        stale: (0..known as u32).collect(),
        reuse,
    }
}

/// The reuse token of each of `keys` (flags of the JSON configuration
/// `json`, just loaded or prepared whole under a [`resolve_scope`] that
/// recorded `recorded`), for a later incremental load: a flag a limit
/// stopped gets [`ReuseToken::NONE`], which matches nothing. `None` when the
/// configuration does not split (no incremental load can follow).
///
/// [`resolve_scope`]: crate::model::resolve_scope
pub(crate) fn tokens_of<'k>(
    json: &str,
    mode: ValidationMode,
    keys: impl Iterator<Item = &'k str>,
    recorded: &crate::model::resolve_scope::Recorded,
) -> Option<Vec<ReuseToken>> {
    let split = Split::of(json, mode)?;
    Some(
        keys.map(|key| match split.flags.get(key) {
            Some(raw) if !recorded.limited.contains(key) => ReuseToken {
                hash: split.flag_hash(key, raw),
                cost: recorded.costs.get(key).copied().unwrap_or(0) as u64,
            },
            _ => ReuseToken::NONE,
        })
        .collect(),
    )
}

/// A JSON configuration split into its top-level members and its flags,
/// without parsing any value.
struct Split<'a> {
    /// Top-level members in order; `flags` is at `flags_at`.
    members: Vec<(String, &'a RawValue)>,
    flags_at: usize,
    /// The flags, the last of a repeated key winning (as the parser).
    flags: std::collections::BTreeMap<String, &'a RawValue>,
    /// Hash of everything but the flags: the crate version, the validation
    /// mode and the other top-level members.
    base: u128,
}

/// The members of a JSON object, in order, values as source text.
struct Members<'a>(Vec<(String, &'a RawValue)>);

impl<'de> serde::Deserialize<'de> for Members<'de> {
    fn deserialize<D: serde::Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        struct V;
        impl<'de> serde::de::Visitor<'de> for V {
            type Value = Members<'de>;
            fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                f.write_str("a JSON object")
            }
            fn visit_map<A: serde::de::MapAccess<'de>>(
                self,
                mut map: A,
            ) -> Result<Members<'de>, A::Error> {
                let mut members = Vec::new();
                while let Some(key) = map.next_key::<String>()? {
                    let value: &'de RawValue = map.next_value()?;
                    members.push((key, value));
                }
                Ok(Members(members))
            }
        }
        d.deserialize_map(V)
    }
}

impl<'a> Split<'a> {
    /// `None` for a configuration it does not split: over a limit, not an
    /// object, a repeated top-level key, `flags` missing or not an object.
    fn of(json: &'a str, mode: ValidationMode) -> Option<Self> {
        crate::limits::check_config_size("Config", json.len()).ok()?;
        crate::limits::check_json_depth(json).ok()?;
        let Members(members) = serde_json::from_str(json).ok()?;
        let mut seen = std::collections::HashSet::with_capacity(members.len());
        if !members.iter().all(|(k, _)| seen.insert(k.as_str())) {
            return None;
        }
        let flags_at = members.iter().position(|(k, _)| k == "flags")?;
        let Members(flags) = serde_json::from_str(members[flags_at].1.get()).ok()?;
        let mut base = fnv1a128_update(FNV128_OFFSET, env!("CARGO_PKG_VERSION").as_bytes());
        base = fnv1a128_update(base, &[0, mode as u8]);
        for (i, (k, v)) in members.iter().enumerate() {
            if i != flags_at {
                base = hash_field(base, k.as_bytes());
                base = hash_field(base, v.get().as_bytes());
            }
        }
        Some(Split {
            members,
            flags_at,
            flags: flags.into_iter().collect(),
            base,
        })
    }

    /// The reuse hash of a flag.
    fn flag_hash(&self, key: &str, raw: &RawValue) -> u128 {
        hash_field(hash_field(self.base, key.as_bytes()), raw.get().as_bytes())
    }

    /// The configuration with only `flags` as its flags.
    fn reduced<'f>(&self, flags: impl Iterator<Item = (&'f str, &'f RawValue)>) -> String {
        let mut flags = Some(flags);
        let mut out = String::from("{");
        for (i, (k, v)) in self.members.iter().enumerate() {
            if i > 0 {
                out.push(',');
            }
            push_key(&mut out, k);
            match flags.take_if(|_| i == self.flags_at) {
                Some(flags) => {
                    out.push('{');
                    for (j, (key, raw)) in flags.enumerate() {
                        if j > 0 {
                            out.push(',');
                        }
                        push_key(&mut out, key);
                        out.push_str(raw.get());
                    }
                    out.push('}');
                }
                None => out.push_str(v.get()),
            }
        }
        out.push('}');
        out
    }
}

/// `"key":` (JSON-escaped).
fn push_key(out: &mut String, key: &str) {
    out.push_str(&serde_json::to_string(key).unwrap_or_default());
    out.push(':');
}

/// FNV-1a (128 bit) over a length-prefixed field, so fields cannot run
/// together.
fn hash_field(h: u128, bytes: &[u8]) -> u128 {
    fnv1a128_update(
        fnv1a128_update(h, &(bytes.len() as u64).to_le_bytes()),
        bytes,
    )
}

const FNV128_OFFSET: u128 = 0x6c62_272e_07bb_0142_62b8_2175_6295_c58d;
const FNV128_PRIME: u128 = 0x0000_0000_0100_0000_0000_0000_0000_013b;

/// FNV-1a, 128 bit, over `bytes`, continuing from `h`.
fn fnv1a128_update(mut h: u128, bytes: &[u8]) -> u128 {
    for b in bytes {
        h ^= u128::from(*b);
        h = h.wrapping_mul(FNV128_PRIME);
    }
    h
}
struct Cache {
    /// The binary result plan of each compiled flag, by payload hash.
    flags: HashMap<u64, Arc<BinaryPlan>>,
    evaluator: FlagEvaluator,
}

thread_local! {
    static CACHE: RefCell<Cache> = RefCell::new(Cache {
        flags: HashMap::new(),
        evaluator: FlagEvaluator::new(ValidationMode::Permissive),
    });
}

/// Evaluates the cached flag `hash` as a binary result (see
/// [`crate::binary_result`]), or `None` on a miss. The context is always
/// enriched with `$flagd.timestamp` = `timestamp` (see
/// `FlagEvaluator::evaluate_flag_by_index_bin`).
pub fn eval_cached_bin(hash: u64, context: &str, timestamp: i64) -> Option<BinaryResult> {
    let mut message = String::new();
    let code = eval_cached_into(hash, context, timestamp, &mut message)?;
    Some(with_message(code, message))
}

/// [`eval_cached_bin`] writing the message, if any, into `message`.
pub(crate) fn eval_cached_into(
    hash: u64,
    context: &str,
    timestamp: i64,
    message: &mut String,
) -> Option<u32> {
    CACHE.with(|c| {
        let c = c.borrow();
        let plan = c.flags.get(&hash)?;
        Some(
            c.evaluator
                .evaluate_plan_into(plan, context, timestamp, message),
        )
    })
}

/// Evaluates the cached flags `hashes` against one context (parsed once), in
/// order: `None` for a hash that is not cached (the host compiles it with
/// [`eval_compile_bin`]), else what [`eval_cached_bin`] gives for it.
pub fn eval_cached_batch_bin(
    hashes: &[u64],
    context: &str,
    timestamp: i64,
) -> Vec<Option<BinaryResult>> {
    let mut out = Vec::new();
    eval_cached_batch_into(
        hashes.iter().copied(),
        hashes.len(),
        Ok(context),
        timestamp,
        &mut out,
    );
    crate::binary_result::decode_batch(&out, hashes.len())
        .into_iter()
        .map(|r| (r.code != crate::binary_result::CACHE_MISS).then_some(r))
        .collect()
}

/// [`eval_cached_batch_bin`] writing the batch output (see
/// `FlagEvaluator::evaluate_batch_into`; a miss is the `CACHE_MISS` code) to
/// `out`. `hashes` yields `n` hashes.
pub(crate) fn eval_cached_batch_into(
    hashes: impl Iterator<Item = u64>,
    n: usize,
    context: Result<&str, EvaluationResult>,
    timestamp: i64,
    out: &mut Vec<u8>,
) {
    CACHE.with(|c| {
        let c = c.borrow();
        let mut hashes = hashes;
        c.evaluator.evaluate_batch_into(
            n,
            |_, _| {
                hashes
                    .next()
                    .and_then(|h| c.flags.get(&h))
                    .map(|plan| &**plan)
                    .ok_or(crate::binary_result::CACHE_MISS)
            },
            context,
            timestamp,
            out,
        )
    })
}

/// Compiles the flag `payload`, caches it under `hash` and evaluates it as a
/// binary result (see [`crate::binary_result`]), the context always enriched
/// as in [`eval_cached_bin`].
pub fn eval_compile_bin(hash: u64, payload: &str, context: &str, timestamp: i64) -> BinaryResult {
    let mut message = String::new();
    let code = eval_compile_into(hash, payload, context, timestamp, &mut message);
    with_message(code, message)
}

/// [`eval_compile_bin`] writing the message, if any, into `message`.
pub(crate) fn eval_compile_into(
    hash: u64,
    payload: &str,
    context: &str,
    timestamp: i64,
    message: &mut String,
) -> u32 {
    match compile(hash, payload) {
        Ok(plan) => CACHE.with(|c| {
            c.borrow()
                .evaluator
                .evaluate_plan_into(&plan, context, timestamp, message)
        }),
        Err(e) => {
            let result = BinaryResult::from_variantless(e);
            if let Some(m) = &result.message {
                message.push_str(m);
            }
            result.code
        }
    }
}

/// A [`BinaryResult`] of a code and the message written for it.
fn with_message(code: u32, message: String) -> BinaryResult {
    BinaryResult {
        code,
        message: (code & HAS_MESSAGE != 0).then_some(message),
    }
}

/// Compiles the flag `payload` and caches its binary result plan under `hash`
/// (the flag itself is not kept: the plan is all evaluation needs).
#[allow(clippy::result_large_err)]
fn compile(hash: u64, payload: &str) -> Result<Arc<BinaryPlan>, EvaluationResult> {
    let mut flag: FeatureFlag = match serde_json::from_str(payload) {
        Ok(f) => f,
        Err(e) => {
            return Err(EvaluationResult::error(
                ErrorCode::ParseError,
                format!("Failed to parse flag payload: {}", e),
            ))
        }
    };
    // A rule whose `$ref`s were over a resource limit is not compiled: the
    // plan reports `resolve_error`, as the stateful evaluator does.
    if flag.has_targeting() && flag.resolve_error.is_none() {
        if let Some(t) = flag.targeting.as_deref() {
            match engine().compile_arc(t.get()) {
                Ok(logic) => {
                    flag.compiled_targeting = Some(logic);
                    // The compiled rule is all evaluation needs; drop the JSON
                    // text (a non-empty placeholder keeps "has targeting").
                    flag.targeting = RawValue::from_string("true".into()).ok();
                }
                Err(e) => {
                    return Err(EvaluationResult::error(
                        ErrorCode::ParseError,
                        format!("Failed to compile targeting: {}", e),
                    ))
                }
            }
        }
    }
    let key = flag.key.as_deref().unwrap_or("");
    let plan = Arc::new(BinaryPlan::new(engine(), &flag, key));
    CACHE.with(|c| c.borrow_mut().flags.insert(hash, plan.clone()));
    Ok(plan)
}

/// Drops every cached flag; returns how many there were.
pub fn clear_cache() -> usize {
    CACHE.with(|c| {
        let mut c = c.borrow_mut();
        let n = c.flags.len();
        c.flags = HashMap::new();
        n
    })
}

/// Drops the cached flags of `hashes` (hashes not cached are ignored);
/// returns how many were dropped.
pub fn forget(hashes: impl IntoIterator<Item = u64>) -> usize {
    CACHE.with(|c| {
        let mut c = c.borrow_mut();
        hashes
            .into_iter()
            .filter(|h| c.flags.remove(h).is_some())
            .count()
    })
}

/// Number of cached flags.
pub fn cache_len() -> usize {
    CACHE.with(|c| c.borrow().flags.len())
}

#[cfg(test)]
mod prepare_since_tests {
    use super::*;
    use serde_json::json;
    use std::collections::BTreeMap;

    /// What a host holds after merging responses: per flag everything the
    /// response says about it, and its reuse token.
    #[derive(Debug, Default)]
    struct Held {
        flags: BTreeMap<String, Value>,
        tokens: BTreeMap<String, ReuseToken>,
        metadata: Value,
    }

    /// Everything a response says about one flag.
    fn bundle(r: &PrepareResponse, key: &str) -> Value {
        let mut keys = r
            .update
            .required_context_keys
            .as_ref()
            .and_then(|m| m.get(key).cloned());
        if let Some(k) = keys.as_mut() {
            k.sort();
        }
        json!({
            "cache": r.cache_flags.as_ref().and_then(|m| m.get(key)).map(|f| (f.hash, &f.payload)),
            "pre": r.update.pre_evaluated.as_ref().and_then(|m| m.get(key)).map(|p| serde_json::to_value(p).unwrap()),
            "keys": keys,
            "hash": r.hashes.as_ref().and_then(|m| m.get(key)),
        })
    }

    fn metadata(r: &PrepareResponse) -> Value {
        serde_json::to_value(&r.update.flag_set_metadata).unwrap()
    }

    /// The whole prepare of `config`, as a host would hold it.
    fn whole(config: &str, mode: ValidationMode) -> Held {
        let r = prepare_flags(config, mode);
        assert!(r.update.success, "{:?}", r.update.error);
        Held {
            flags: r
                .hashes
                .as_ref()
                .unwrap()
                .keys()
                .map(|k| (k.clone(), bundle(&r, k)))
                .collect(),
            tokens: BTreeMap::new(),
            metadata: metadata(&r),
        }
    }

    /// Syncs `held` to `config` with prepare_flags_since, as a host would;
    /// returns whether the response was incremental and how many flags it
    /// prepared.
    fn sync(held: &mut Held, config: &str, mode: ValidationMode) -> (bool, usize) {
        let order: Vec<String> = held.tokens.keys().cloned().collect();
        let known: Vec<ReuseToken> = order.iter().map(|k| held.tokens[k]).collect();
        let r = prepare_flags_since(config, mode, &known);
        assert!(r.prepare.update.success, "{:?}", r.prepare.update.error);
        if !r.incremental {
            held.flags.clear();
            held.tokens.clear();
        }
        for i in &r.stale {
            let key = &order[*i as usize];
            held.flags.remove(key);
            held.tokens.remove(key);
        }
        let prepared: Vec<String> = r.prepare.hashes.as_ref().unwrap().keys().cloned().collect();
        for key in &prepared {
            held.flags.insert(key.clone(), bundle(&r.prepare, key));
            match r.reuse.get(key) {
                Some(t) => held.tokens.insert(key.clone(), *t),
                None => held.tokens.remove(key),
            };
        }
        held.metadata = metadata(&r.prepare);
        (r.incremental, prepared.len())
    }

    /// Syncs `held` to `config` and checks it then holds what a whole
    /// prepare gives.
    fn check(held: &mut Held, config: &str, mode: ValidationMode) -> (bool, usize) {
        let out = sync(held, config, mode);
        let want = whole(config, mode);
        assert_eq!(held.flags, want.flags, "flags after {config}");
        assert_eq!(held.metadata, want.metadata);
        out
    }

    fn flag(i: usize, variant: &str) -> String {
        match i % 4 {
            0 => format!(
                r#""f{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}}}}"#
            ),
            1 => format!(
                r#""f{i}":{{"state":"ENABLED","defaultVariant":"{variant}","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"$ref":"premium"}},"on",null]}},"metadata":{{"n":{i}}}}}"#
            ),
            2 => format!(
                r#""f{i}":{{"state":"ENABLED","defaultVariant":"{variant}","variants":{{"on":"a","off":"b"}},"targeting":{{"fractional":[["on",50],["off",50]]}}}}"#
            ),
            _ => format!(
                r#""f{i}":{{"state":"DISABLED","defaultVariant":"{variant}","variants":{{"on":1,"off":0}}}}"#
            ),
        }
    }

    fn config(n: usize, changed: &[usize], evaluator: &str, set: &str) -> String {
        let flags: Vec<String> = (0..n)
            .map(|i| flag(i, if changed.contains(&i) { "off" } else { "on" }))
            .collect();
        format!(
            r#"{{"$evaluators":{{"premium":{{"==":[{{"var":"tier"}},"{evaluator}"]}}}},"flags":{{{}}},"metadata":{{"flagSetId":"{set}"}}}}"#,
            flags.join(",")
        )
    }

    #[test]
    fn incremental_equals_whole() {
        for mode in [ValidationMode::Strict, ValidationMode::Permissive] {
            let mut held = Held::default();
            // First call: whole, every flag gets a token.
            assert_eq!(
                check(&mut held, &config(20, &[], "p", "s"), mode),
                (false, 20)
            );
            assert_eq!(held.tokens.len(), 20);
            // Nothing changed: nothing prepared.
            assert_eq!(
                check(&mut held, &config(20, &[], "p", "s"), mode),
                (true, 0)
            );
            // One flag changed, then three.
            assert_eq!(
                check(&mut held, &config(20, &[5], "p", "s"), mode),
                (true, 1)
            );
            assert_eq!(
                check(&mut held, &config(20, &[1, 2, 3], "p", "s"), mode),
                (true, 4)
            );
            // Removed and added flags.
            assert_eq!(
                check(&mut held, &config(15, &[1, 2, 3], "p", "s"), mode),
                (true, 0)
            );
            assert_eq!(held.flags.len(), 15);
            assert_eq!(
                check(&mut held, &config(18, &[1, 2, 3], "p", "s"), mode),
                (true, 3)
            );
            // $evaluators or flag-set metadata changed: whole again.
            assert_eq!(
                check(&mut held, &config(18, &[], "q", "s"), mode),
                (false, 18)
            );
            assert_eq!(
                check(&mut held, &config(18, &[], "q", "t"), mode),
                (false, 18)
            );
            // Every flag that reads its variant changed (f0, f4, ... do not).
            assert_eq!(
                check(
                    &mut held,
                    &config(18, &(0..18).collect::<Vec<_>>(), "q", "t"),
                    mode
                ),
                (true, 13)
            );
        }
    }

    #[test]
    fn yaml_and_odd_configurations() {
        let mode = ValidationMode::Strict;
        let mut held = Held::default();
        check(&mut held, &config(8, &[], "p", "s"), mode);
        // The same flags as YAML (converted to compact JSON).
        let value: Value = serde_json::from_str(&config(8, &[2], "p", "s")).unwrap();
        let yaml = serde_yaml::to_string(&value).unwrap();
        check(&mut held, &yaml, mode);
        let (incremental, n) = check(
            &mut held,
            &serde_yaml::to_string(
                &serde_json::from_str::<Value>(&config(8, &[2, 3], "p", "s")).unwrap(),
            )
            .unwrap(),
            mode,
        );
        assert_eq!((incremental, n), (true, 1));
        // A repeated flag key: the last wins, as in the parser.
        let dup = config(8, &[], "p", "s").replacen(
            r#""f1":{"#,
            r#""f1":{"state":"ENABLED","defaultVariant":"x","variants":{"x":1}},"f1":{"#,
            1,
        );
        check(&mut held, &dup, mode);
        // A repeated top-level key is not split: whole.
        let top = config(8, &[], "p", "s").replacen(
            r#"{"$evaluators""#,
            r#"{"metadata":{},"$evaluators""#,
            1,
        );
        let r = prepare_flags_since(&top, mode, &[]);
        assert!(!r.incremental);
        assert_eq!(
            r.prepare.update.success,
            prepare_flags(&top, mode).update.success
        );
    }

    #[test]
    fn rejection_is_the_whole_configurations() {
        let mode = ValidationMode::Strict;
        let mut held = Held::default();
        check(&mut held, &config(8, &[], "p", "s"), mode);
        let known: Vec<ReuseToken> = held.tokens.values().copied().collect();
        for bad in [
            config(8, &[], "p", "s").replacen(
                r#""f0":{"state":"ENABLED""#,
                r#""f0":{"state":"BOGUS""#,
                1,
            ),
            config(8, &[], "p", "s").replacen(
                r#""f0":{"state":"ENABLED","defaultVariant":"on""#,
                r#""f0":{"state":"ENABLED","defaultVariant":"nope""#,
                1,
            ),
        ] {
            let r = prepare_flags_since(&bad, mode, &known);
            let want = prepare_flags(&bad, mode);
            assert!(!r.prepare.update.success);
            assert_eq!(r.prepare.update.error, want.update.error);
            assert!(r.stale.is_empty());
        }
    }

    /// Flags whose `$ref`s fan out over the configuration's budget: an
    /// incremental prepare gives what the whole one does, whichever flags
    /// change.
    #[test]
    fn ref_budget_is_the_whole_configurations() {
        let refs = |m: usize| vec![r#"{"$ref":"e"}"#; m].join(",");
        let items: Vec<String> = (0..60).map(|i| format!(r#""v{i}""#)).collect();
        let build = |costs: &[usize]| {
            let flags: Vec<String> = costs
                .iter()
                .enumerate()
                .map(|(i, m)| format!(r#""b{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"or":[{}]}},"on","off"]}}}}"#, refs(*m)))
                .collect();
            format!(
                r#"{{"$evaluators":{{"e":{{"in":[{{"var":"x"}},[{}]]}}}},"flags":{{{}}}}}"#,
                items.join(","),
                flags.join(",")
            )
        };
        let mode = ValidationMode::Strict;
        // Under the budget, then over it in different places: the path each
        // sync takes (incremental, flags prepared). Flags a limit stopped
        // have no token, so a configuration over the budget is prepared whole.
        type Step = (&'static [usize], (bool, usize));
        let sequences: &[&[Step]] = &[
            &[
                (&[2, 2, 2, 2], (false, 4)),
                (&[2, 3, 2, 2], (true, 1)),
                (&[2, 3, 40, 2], (true, 1)),
                (&[2, 3, 40, 3], (true, 1)),
                (&[2, 3, 2, 3], (true, 1)),
            ],
            &[
                (&[60, 60, 60, 60], (false, 4)),
                (&[60, 61, 60, 60], (false, 4)),
                (&[1, 61, 60, 60], (false, 4)),
                (&[1, 1, 1, 1], (true, 3)),
                (&[1, 1, 1, 90], (true, 1)),
            ],
        ];
        for seq in sequences {
            let mut held = Held::default();
            for (costs, path) in *seq {
                assert_eq!(check(&mut held, &build(costs), mode), *path, "{costs:?}");
            }
        }
        // The fan-out does run out of budget in the second sequence.
        let r = prepare_flags(&build(&[60, 60, 60, 60]), mode);
        assert!(r
            .cache_flags
            .unwrap()
            .values()
            .any(|f| f.payload.contains("resolveError")));
    }

    /// The `$ref` cost of every flag of a prepare of `config` with no
    /// shared budget limit (each flag's own cap still applies).
    fn total_cost(config: &str, mode: ValidationMode) -> usize {
        let (r, rec) =
            crate::model::resolve_scope::scoped(Some(usize::MAX), || prepare_flags(config, mode));
        assert!(r.update.success);
        rec.costs.values().sum()
    }

    /// A configuration whose flags fan out `$ref`s: flag i refers `refs[i]`
    /// times to an evaluator of `items` strings; `pad` trailing spaces.
    fn fan_out(refs: &[usize], items: usize, pad: usize) -> String {
        let list: Vec<String> = (0..items).map(|i| format!(r#""v{i}""#)).collect();
        let flags: Vec<String> = refs
            .iter()
            .enumerate()
            .map(|(i, m)| {
                format!(
                    r#""b{i}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"or":[{}]}},"on","off"]}}}}"#,
                    vec![r#"{"$ref":"e"}"#; *m].join(",")
                )
            })
            .collect();
        format!(
            r#"{{"$evaluators":{{"e":{{"in":[{{"var":"x"}},[{}]]}}}},"flags":{{{}}}}}{}"#,
            list.join(","),
            flags.join(","),
            " ".repeat(pad)
        )
    }

    /// Reused and changed flags that take exactly the whole budget: the
    /// incremental prepare is used and equals the whole one; one byte less
    /// of budget (16 bytes) and the whole prepare runs out, and so does the
    /// incremental one (it falls back).
    #[test]
    fn exact_budget_boundary() {
        let mode = ValidationMode::Strict;
        // Find a fan-out whose total cost is a multiple of MAX_REF_EXPANSION
        // and over 16x the configuration, then pad it to exactly that.
        let expansion = crate::limits::MAX_REF_EXPANSION;
        let (refs, items, cost) = (95..140)
            .flat_map(|items| (15..40).map(move |m| (vec![m, m, m + 1], items)))
            .map(|(r, items)| {
                let cost = total_cost(&fan_out(&r, items, 0), mode);
                (r, items, cost)
            })
            .find(|(r, items, c)| c % expansion == 0 && c / expansion > fan_out(r, *items, 0).len())
            .expect("a fan-out at an exact multiple");
        let exact = |r: &[usize], extra: isize| {
            let len = fan_out(r, items, 0).len() as isize;
            fan_out(
                r,
                items,
                (cost as isize / expansion as isize - len + extra) as usize,
            )
        };
        let mut previous = refs.clone();
        previous[2] -= 1;
        for (extra, fits) in [(0, true), (-1, false)] {
            let config = exact(&refs, extra);
            assert_eq!(crate::limits::resolve_budget(config.len()) >= cost, fits);
            let whole = prepare_flags(&config, mode);
            let over = whole
                .cache_flags
                .unwrap()
                .values()
                .any(|f| f.payload.contains("resolveError"));
            assert_eq!(over, !fits, "extra {extra}");
            let mut held = Held::default();
            // Same padding as `config`: only b2 differs, so its base matches.
            check(&mut held, &exact(&previous, extra), mode);
            let path = check(&mut held, &config, mode);
            if fits {
                assert_eq!(path, (true, 1), "at the exact budget");
            }
        }
    }

    /// A flag whose resolved rule is too deep (no token, prepared on every
    /// call) next to flags that are reused.
    #[test]
    fn too_deep_flag_next_to_reused_flags() {
        // Permissive: strict validation rejects rules this deep.
        let mode = ValidationMode::Permissive;
        let nest =
            |n: usize, leaf: &str| format!("{}{}{}", r#"{"!":"#.repeat(n), leaf, "}".repeat(n));
        let config = |v: &str| {
            format!(
                r#"{{"$evaluators":{{"e0":{},"e1":{},"e2":{}}},"flags":{{"deep":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{{"if":[{{"$ref":"e0"}},"on","off"]}}}},{},{}}}}}"#,
                nest(100, r#"{"$ref":"e1"}"#),
                nest(100, r#"{"$ref":"e2"}"#),
                nest(100, r#"{"var":"x"}"#),
                flag(1, v),
                flag(2, "on")
            )
        };
        let whole = prepare_flags(&config("on"), mode);
        assert!(whole.cache_flags.as_ref().unwrap()["deep"]
            .payload
            .contains("nests deeper"));
        let mut held = Held::default();
        check(&mut held, &config("on"), mode);
        assert!(!held.tokens.contains_key("deep"));
        // Unchanged: only the deep flag is prepared again.
        assert_eq!(check(&mut held, &config("on"), mode), (true, 1));
        assert_eq!(check(&mut held, &config("off"), mode), (true, 2));
    }

    /// YAML whose flags are all known: nothing is prepared.
    #[test]
    fn yaml_with_nothing_changed() {
        let mode = ValidationMode::Strict;
        let yaml = serde_yaml::to_string(
            &serde_json::from_str::<Value>(&config(8, &[], "p", "s")).unwrap(),
        )
        .unwrap();
        let mut held = Held::default();
        assert_eq!(check(&mut held, &yaml, mode), (false, 8));
        assert_eq!(check(&mut held, &yaml, mode), (true, 0));
    }

    /// A flag over its own `$ref` cap (not the shared budget) has no token
    /// and is prepared on every call, without making the others whole.
    #[test]
    fn flag_over_its_own_cap_keeps_others_incremental() {
        let mode = ValidationMode::Strict;
        // Over 1 MiB for one flag, in a configuration whose budget is over
        // 2 MiB (padding: a long string variant).
        let pad = "p".repeat(160 * 1024);
        let build = |v: &str| {
            fan_out(&[1, 1], 30, 0).replacen(
                r#""flags":{"#,
                &format!(
                    r#""flags":{{"big":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":"{pad}","off":"x"}},"targeting":{{"if":[{{"or":[{}]}},"on","off"]}}}},{},"#,
                    vec![r#"{"$ref":"e"}"#; 9000].join(","),
                    flag(1, v)
                ),
                1,
            )
        };
        let whole = prepare_flags(&build("on"), mode);
        assert!(whole.cache_flags.as_ref().unwrap()["big"]
            .payload
            .contains("for this flag"));
        let mut held = Held::default();
        check(&mut held, &build("on"), mode);
        assert_eq!(check(&mut held, &build("on"), mode), (true, 1));
        assert_eq!(check(&mut held, &build("off"), mode), (true, 2));
    }

    #[test]
    fn token_is_an_opaque_string() {
        let t = ReuseToken {
            hash: u128::MAX - 5,
            cost: u64::MAX - 7,
        };
        let s = serde_json::to_value(t).unwrap();
        let hex = s.as_str().unwrap();
        assert_eq!(hex.len(), 48);
        let bytes: Vec<u8> = (0..48)
            .step_by(2)
            .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
            .collect();
        assert_eq!(ReuseToken::from_record(&bytes), t);
    }
}

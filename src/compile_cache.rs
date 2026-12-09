//! Spike: "v5 + cold storage + per-instance compile cache".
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
//! - [`eval_cached`]: evaluates a cached flag, or reports a miss.
//! - [`eval_compile`]: compiles a payload, caches it, evaluates it.
//! - [`clear_cache`]: drops every cached flag (on configuration change).
//!
//! The hash covers everything evaluation reads, so a stale hit is impossible.

use crate::binary_result::BinaryResult;
use crate::binary_result::HAS_MESSAGE;
use crate::evaluator::{BinaryPlan, FlagEvaluator, ValidationMode};
use crate::model::FeatureFlag;
use crate::operators::engine;
use crate::types::{ErrorCode, EvaluationResult};
use serde::Serialize;
use serde_json::{Map, Value};
use std::cell::RefCell;
use std::collections::HashMap;
use std::sync::Arc;

/// FNV-1a, 64 bit.
pub fn fnv1a64(bytes: &[u8]) -> u64 {
    let mut h: u64 = 0xcbf2_9ce4_8422_2325;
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
/// JSON. (Ported from feat/host-compiled-blobs.)
pub fn flag_hash(flag: &FeatureFlag) -> u64 {
    let canonical = serde_json::json!([
        flag.key,
        flag.state,
        flag.default_variant,
        serde_json::to_value(&flag.variants).unwrap_or(Value::Null),
        flag.targeting,
        serde_json::to_value(&flag.metadata).unwrap_or(Value::Null),
    ]);
    fnv1a64(canonical.to_string().as_bytes())
}

/// True when a compiled rule's result cannot depend on the context: it reads
/// no data (no `var`, `missing`, `$flagd`, no context-reading custom operator
/// such as `fractional`, whose implicit bucketing key comes from the context
/// even with a single bucket) and reads no clock.
pub fn is_context_independent(logic: &datalogic_rs::Logic) -> bool {
    let facts = logic.facts();
    !facts.reads_data() && facts.is_deterministic()
}

/// Validates and parses `config` once and builds the per-flag payloads for
/// every flag that needs targeting evaluation (static and disabled flags are
/// in `preEvaluated`).
pub fn prepare_flags(config: &str, mode: ValidationMode) -> PrepareResponse {
    let mut ev = FlagEvaluator::new(mode);
    let update = match ev.update_state(config) {
        Ok(r) => r,
        Err(e) => {
            return PrepareResponse {
                update: crate::model::UpdateStateResponse {
                    success: false,
                    error: Some(e),
                    changed_flags: None,
                    pre_evaluated: None,
                    required_context_keys: None,
                    flag_indices: None,
                    flag_set_metadata: None,
                },
                cache_flags: None,
                hashes: None,
            }
        }
    };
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
    let state = ev.get_state().expect("state after successful update");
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
                )
            {
                pre.insert(key.clone(), r);
                continue;
            }
        }
        let targeting = match &flag.compiled_targeting {
            Some(logic) => serde_json::from_str::<Value>(&logic.to_json())
                .unwrap_or_else(|_| flag.targeting.clone().unwrap_or(Value::Null)),
            None => flag.targeting.clone().unwrap_or(Value::Null),
        };
        let metadata = FlagEvaluator::merge_metadata(&state.flag_set_metadata, &flag.metadata)
            .unwrap_or_default();
        let mut obj = Map::new();
        obj.insert("key".into(), Value::String(key.clone()));
        obj.insert("state".into(), Value::String(flag.state.clone()));
        if let Some(d) = &flag.default_variant {
            obj.insert("defaultVariant".into(), Value::String(d.clone()));
        }
        // Sorted for a stable hash (HashMap iteration order is not).
        let variants: std::collections::BTreeMap<_, _> = flag.variants.iter().collect();
        obj.insert("variants".into(), serde_json::to_value(variants).unwrap());
        let metadata: std::collections::BTreeMap<_, _> = metadata.iter().collect();
        obj.insert("metadata".into(), serde_json::to_value(metadata).unwrap());
        obj.insert("targeting".into(), targeting);
        let payload = Value::Object(obj).to_string();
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

/// A compiled flag with its binary result plan.
struct CachedFlag {
    flag: FeatureFlag,
    plan: BinaryPlan,
}

struct Cache {
    flags: HashMap<u64, Arc<CachedFlag>>,
    evaluator: FlagEvaluator,
}

thread_local! {
    static CACHE: RefCell<Cache> = RefCell::new(Cache {
        flags: HashMap::new(),
        evaluator: FlagEvaluator::new(ValidationMode::Permissive),
    });
}

/// Evaluates the cached flag `hash`, or `None` on a miss.
pub fn eval_cached(hash: u64, context: &str) -> Option<EvaluationResult> {
    CACHE.with(|c| {
        let c = c.borrow();
        let cached = c.flags.get(&hash)?.clone();
        let key = cached.flag.key.as_deref().unwrap_or("");
        Some(
            c.evaluator
                .evaluate_detached_str(&cached.flag, key, context),
        )
    })
}

/// [`eval_cached`] as a binary result (see [`crate::binary_result`]).
pub fn eval_cached_bin(hash: u64, context: &str) -> Option<BinaryResult> {
    let mut message = String::new();
    let code = eval_cached_into(hash, context, &mut message)?;
    Some(with_message(code, message))
}

/// [`eval_cached_bin`] writing the message, if any, into `message`.
pub(crate) fn eval_cached_into(hash: u64, context: &str, message: &mut String) -> Option<u32> {
    eval_cached_ts_into(hash, context, None, message)
}

/// [`eval_cached_bin`] with the host's `$flagd.timestamp` (prototype, see
/// `FlagEvaluator::evaluate_flag_by_index_bin_ts`).
pub fn eval_cached_bin_ts(hash: u64, context: &str, timestamp: i64) -> Option<BinaryResult> {
    let mut message = String::new();
    let code = eval_cached_ts_into(hash, context, Some(timestamp), &mut message)?;
    Some(with_message(code, message))
}

/// [`eval_cached_into`], with a host timestamp when given.
pub(crate) fn eval_cached_ts_into(
    hash: u64,
    context: &str,
    timestamp: Option<i64>,
    message: &mut String,
) -> Option<u32> {
    CACHE.with(|c| {
        let c = c.borrow();
        let cached = c.flags.get(&hash)?;
        Some(
            c.evaluator
                .evaluate_plan_ts_into(&cached.plan, context, timestamp, message),
        )
    })
}

/// Compiles the flag `payload`, caches it under `hash` and evaluates it.
pub fn eval_compile(hash: u64, payload: &str, context: &str) -> EvaluationResult {
    match compile(hash, payload) {
        Ok(cached) => CACHE.with(|c| {
            let key = cached.flag.key.as_deref().unwrap_or("");
            c.borrow()
                .evaluator
                .evaluate_detached_str(&cached.flag, key, context)
        }),
        Err(e) => e,
    }
}

/// [`eval_compile`] as a binary result (see [`crate::binary_result`]).
pub fn eval_compile_bin(hash: u64, payload: &str, context: &str) -> BinaryResult {
    let mut message = String::new();
    let code = eval_compile_into(hash, payload, context, &mut message);
    with_message(code, message)
}

/// [`eval_compile_bin`] writing the message, if any, into `message`.
pub(crate) fn eval_compile_into(
    hash: u64,
    payload: &str,
    context: &str,
    message: &mut String,
) -> u32 {
    eval_compile_ts_into(hash, payload, context, None, message)
}

/// [`eval_compile_bin`] with the host's `$flagd.timestamp` (prototype).
pub fn eval_compile_bin_ts(
    hash: u64,
    payload: &str,
    context: &str,
    timestamp: i64,
) -> BinaryResult {
    let mut message = String::new();
    let code = eval_compile_ts_into(hash, payload, context, Some(timestamp), &mut message);
    with_message(code, message)
}

/// [`eval_compile_into`], with a host timestamp when given.
pub(crate) fn eval_compile_ts_into(
    hash: u64,
    payload: &str,
    context: &str,
    timestamp: Option<i64>,
    message: &mut String,
) -> u32 {
    match compile(hash, payload) {
        Ok(cached) => CACHE.with(|c| {
            c.borrow()
                .evaluator
                .evaluate_plan_ts_into(&cached.plan, context, timestamp, message)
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

/// Compiles the flag `payload` and caches it under `hash`.
#[allow(clippy::result_large_err)]
fn compile(hash: u64, payload: &str) -> Result<Arc<CachedFlag>, EvaluationResult> {
    let mut flag: FeatureFlag = match serde_json::from_str(payload) {
        Ok(f) => f,
        Err(e) => {
            return Err(EvaluationResult::error(
                ErrorCode::ParseError,
                format!("Failed to parse flag payload: {}", e),
            ))
        }
    };
    if let Some(t) = &flag.targeting {
        if !t.as_object().is_some_and(|o| o.is_empty()) {
            match engine().compile_arc(t) {
                Ok(logic) => {
                    flag.compiled_targeting = Some(logic);
                    // The compiled rule is all evaluation needs; drop the JSON
                    // tree (a non-empty placeholder keeps "has targeting").
                    flag.targeting = Some(Value::Bool(true));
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
    let plan = BinaryPlan::new(engine(), &flag, key);
    let cached = Arc::new(CachedFlag { flag, plan });
    CACHE.with(|c| c.borrow_mut().flags.insert(hash, cached.clone()));
    Ok(cached)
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

/// Number of cached flags.
pub fn cache_len() -> usize {
    CACHE.with(|c| c.borrow().flags.len())
}

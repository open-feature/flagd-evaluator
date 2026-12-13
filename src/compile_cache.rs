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

//! Incremental stateful loads (#330): an update that loads only the flags
//! that changed since the loaded configuration, with the result of a whole
//! load.
//!
//! A flag is reused when its reuse token (see
//! [`ReuseToken`](crate::compile_cache::ReuseToken): a hash of its key and
//! source text, every other top-level member's source text, the validation
//! mode and the crate version, plus its `$ref` cost) is one the loaded
//! configuration's flags had. The others are validated, parsed and
//! compiled from the configuration with only them as its flags, under the
//! whole configuration's `$ref` budget less what the reused flags took, as
//! [`prepare_flags_since`](crate::compile_cache::prepare_flags_since) does.
//! The two sorted flag lists are then merged.
//!
//! - The Rust API ([`FlagEvaluator::update_state`]) keeps the tokens itself.
//! - The WASM load (`load_flags_since`) keeps none: the host sends the
//!   tokens of the flags the instance holds, in index order, so a token's
//!   position is the index of the plan it reuses. The instance it runs in is
//!   a copy of the current generation; a load it cannot make incremental
//!   is refused ([`LoadSince::Reload`]) and the host loads the whole
//!   configuration in a fresh instance, so a generation never holds the
//!   peak of a whole load on top of the previous one.

use super::{BinaryPlan, FlagEvaluator, LeanParts};
use crate::compile_cache::{tokens_of, Incremental, ReuseToken};
use crate::model::{resolve_scope, ParsingResult, UpdateStateResponse};
use std::collections::HashMap;

/// An incremental load in a copy of the current generation is refused when
/// the configuration with only the changed flags is over `1 / MAX_SHARE` of
/// the whole: its load would need most of a whole load's memory on top of
/// the state the instance holds.
const MAX_SHARE: usize = 2;

/// The outcome of [`FlagEvaluator::load_lean_since`].
pub(crate) enum LoadSince {
    /// Loaded: the response.
    Loaded(Vec<u8>),
    /// The configuration is rejected (a whole load only).
    Rejected(Box<UpdateStateResponse>),
    /// Not loaded incrementally, for the given reason: the host loads the
    /// whole configuration (without tokens) in a fresh instance.
    Reload(&'static str),
}

/// The order in which two lists of distinct sorted keys merge: per merged
/// position, `true` when it takes the next key of `right`. `None` when a key
/// is in both lists or a list is out of order.
fn merge_order<'a>(
    left: impl Iterator<Item = &'a str>,
    right: impl Iterator<Item = &'a str>,
) -> Option<Vec<bool>> {
    let (mut left, mut right) = (left.peekable(), right.peekable());
    let mut order = Vec::new();
    let mut last: Option<&str> = None;
    loop {
        let take_right = match (left.peek(), right.peek()) {
            (None, None) => return Some(order),
            (Some(_), None) => false,
            (None, Some(_)) => true,
            (Some(l), Some(r)) if l == r => return None,
            (Some(l), Some(r)) => r < l,
        };
        let key = if take_right {
            right.next()
        } else {
            left.next()
        }?;
        if last.is_some_and(|last| key <= last) {
            return None;
        }
        last = Some(key);
        order.push(take_right);
    }
}

/// `left` and `right` merged in `order` (see [`merge_order`]).
fn merged<T>(
    order: &[bool],
    left: impl Iterator<Item = T>,
    right: impl Iterator<Item = T>,
) -> Vec<T> {
    let (mut left, mut right) = (left, right);
    order
        .iter()
        .filter_map(|&r| if r { right.next() } else { left.next() })
        .collect()
}

/// The tokens of `keys`, flags just loaded from an incremental plan's
/// reduced configuration (`changed` are its keys and hashes): a flag a
/// limit stopped gets none.
fn new_tokens<'k>(
    keys: impl Iterator<Item = &'k str>,
    changed: &[(String, u128)],
    recorded: &resolve_scope::Recorded,
) -> Vec<ReuseToken> {
    let hashes: HashMap<&str, u128> = changed.iter().map(|(k, h)| (k.as_str(), *h)).collect();
    keys.map(|key| match hashes.get(key) {
        Some(&hash) if !recorded.limited.contains(key) => ReuseToken {
            hash,
            cost: recorded.costs.get(key).copied().unwrap_or(0) as u64,
        },
        _ => ReuseToken::NONE,
    })
    .collect()
}

/// `true` at each of `stale` (indices below `n`).
fn stale_mask(n: usize, stale: &[u32]) -> Vec<bool> {
    let mut mask = vec![false; n];
    for &i in stale {
        if let Some(m) = mask.get_mut(i as usize) {
            *m = true;
        }
    }
    mask
}

/// Writes `"name":[n,...]`, after a comma.
fn write_numbers(out: &mut Vec<u8>, name: &str, numbers: impl Iterator<Item = usize>) {
    use std::io::Write;
    let _ = write!(out, r#","{name}":["#);
    for (i, n) in numbers.enumerate() {
        if i > 0 {
            out.push(b',');
        }
        let _ = write!(out, "{n}");
    }
    out.push(b']');
}

/// Writes `"tokens":"<hex>"`, after a comma.
fn write_tokens(out: &mut Vec<u8>, tokens: &[ReuseToken]) {
    out.extend_from_slice(br#","tokens":""#);
    ReuseToken::write_hex(out, tokens.iter());
    out.push(b'"');
}

impl FlagEvaluator {
    /// The WASM load with reuse (`load_flags_since`, #330) of the JSON
    /// configuration `json`. `known` holds the reuse token of each flag
    /// this instance holds, by index, as the previous response gave them.
    ///
    /// - Without `known`: [`load_lean`](Self::load_lean)'s load and
    ///   response, plus `"tokens"`: the 24-byte record of each flag's token
    ///   in index order, hex-encoded (absent for a configuration that does
    ///   not split: no load can reuse it).
    /// - With `known`: only the flags without a known token are loaded, and
    ///   the response holds their entries (in index order of the new
    ///   configuration), plus `"incremental": true`, `"stale"` (the indices
    ///   of the flags held that are not kept: changed or removed), `"at"`
    ///   (the new index of each entry), `"count"` (the number of flags) and
    ///   `"tokens"` (one per entry). The kept flags take the remaining
    ///   indices, in their order. When that is not possible
    ///   ([`LoadSince::Reload`]), nothing is loaded.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    pub(crate) fn load_lean_since(&mut self, json: &str, known: &[ReuseToken]) -> LoadSince {
        if !known.is_empty() {
            return match self.load_lean_incremental(json, known) {
                Ok(response) => LoadSince::Loaded(response),
                Err(reason) => LoadSince::Reload(reason),
            };
        }
        let (parts, recorded) = resolve_scope::scoped(None, || self.lean_visit(json));
        let mut parts = match parts {
            Ok(parts) => parts,
            Err(rejected) => return LoadSince::Rejected(Box::new(rejected)),
        };
        // Hashed after the load, so the split adds nothing to its peak.
        let tokens = tokens_of(
            json,
            self.validation_mode,
            parts.plans.iter().map(|p| &*p.key),
            &recorded,
        );
        drop(recorded);
        let finished = parts.finish(|out| {
            if let Some(tokens) = &tokens {
                write_tokens(out, tokens);
            }
        });
        drop(tokens);
        match finished {
            Ok(()) => LoadSince::Loaded(self.store_lean(parts)),
            Err(rejected) => LoadSince::Rejected(Box::new(rejected)),
        }
    }

    /// The incremental case of [`load_lean_since`](Self::load_lean_since):
    /// the response, or why it is not incremental (nothing is changed).
    #[allow(clippy::result_large_err)] // once per load
    fn load_lean_incremental(
        &mut self,
        json: &str,
        known: &[ReuseToken],
    ) -> Result<Vec<u8>, &'static str> {
        if !self.loaded || known.len() != self.binary_plans.len() {
            return Err("the tokens are not those of the loaded flags");
        }
        let plan = Incremental::plan(json, self.validation_mode, known)
            .ok_or("no flag is reused (or the configuration does not split)")?;
        if plan.reduced.len().saturating_mul(MAX_SHARE) > json.len() {
            return Err("most of the configuration changed");
        }
        let (parts, recorded) =
            resolve_scope::scoped(Some(plan.budget), || self.lean_visit(&plan.reduced));
        // A rejection is reported for the whole configuration, as its whole
        // load reports it.
        let mut parts = parts.map_err(|_| "the changed flags are rejected")?;
        if recorded.exhausted {
            return Err("the changed flags ran out of the $ref budget");
        }
        let stale = stale_mask(self.binary_plans.len(), &plan.stale);
        let order = merge_order(
            self.binary_plans
                .iter()
                .zip(&stale)
                .filter(|(_, s)| !**s)
                .map(|(p, _)| &*p.key),
            parts.plans.iter().map(|p| &*p.key),
        )
        .ok_or("a loaded flag is also kept")?;
        let tokens = new_tokens(
            parts.plans.iter().map(|p| &*p.key),
            &plan.changed,
            &recorded,
        );
        drop(recorded);
        let at = order
            .iter()
            .enumerate()
            .filter(|(_, r)| **r)
            .map(|(i, _)| i);
        let count = order.len();
        parts
            .finish(|out| {
                out.extend_from_slice(br#","incremental":true"#);
                write_numbers(out, "stale", plan.stale.iter().map(|&i| i as usize));
                write_numbers(out, "at", at);
                use std::io::Write;
                let _ = write!(out, r#","count":{count}"#);
                write_tokens(out, &tokens);
            })
            .map_err(|_| "the response does not serialize")?;
        drop(tokens);
        drop(plan);
        let LeanParts { out, plans, .. } = parts;
        let old = std::mem::take(&mut self.binary_plans);
        self.binary_plans = merged(
            &order,
            old.into_iter()
                .zip(stale)
                .filter(|(_, s)| !*s)
                .map(|(p, _)| p),
            plans.into_iter(),
        );
        crate::alloc_stats::phase("store");
        Ok(out)
    }

    /// The incremental case of [`update_state`](Self::update_state): the
    /// changed flags, or `None` when it loads the whole configuration (no
    /// state or tokens, nothing reused, a rejection or the `$ref` budget
    /// running out, for the whole configuration's result). Changes nothing
    /// unless it loads.
    pub(super) fn load_since(&mut self, json: &str) -> Option<Vec<String>> {
        let n = self.flag_index_map.len();
        if self.state.is_none() || self.reuse.len() != n || n == 0 {
            return None;
        }
        let plan = Incremental::plan(json, self.validation_mode, &self.reuse)?;
        self.admit(&plan.reduced).ok()?;
        let (parsed, recorded) =
            resolve_scope::scoped(Some(plan.budget), || ParsingResult::parse(&plan.reduced));
        let parsed = parsed.ok()?;
        if recorded.exhausted {
            return None;
        }
        let stale = stale_mask(n, &plan.stale);
        let mut new_keys: Vec<String> = parsed.flags.keys().cloned().collect();
        new_keys.sort();
        let order = merge_order(
            self.flag_index_map
                .iter()
                .zip(&stale)
                .filter(|(_, s)| !**s)
                .map(|(k, _)| k.as_str()),
            new_keys.iter().map(String::as_str),
        )?;

        // Changed: the loaded flags that are new or differ, and the removed
        // ones. A reused flag has the text it had, under the same other
        // members: it is the same.
        let old = self.state.as_ref()?;
        let mut changed: Vec<String> = new_keys
            .iter()
            .filter(|k| {
                old.flags
                    .get(*k)
                    .is_none_or(|o| parsed.flags[*k].is_different_from(o))
            })
            .cloned()
            .collect();
        changed.extend(
            self.flag_index_map
                .iter()
                .zip(&stale)
                .filter(|(k, s)| **s && !parsed.flags.contains_key(*k))
                .map(|(k, _)| k.clone()),
        );
        changed.sort();

        let tokens = new_tokens(
            new_keys.iter().map(String::as_str),
            &plan.changed,
            &recorded,
        );
        drop(recorded);
        drop(plan);
        let engine = self.logic.engine();
        let plans: Vec<BinaryPlan> = new_keys
            .iter()
            .map(|k| BinaryPlan::new(engine, &parsed.flags[k], k))
            .collect();
        let required = Self::required_context_keys_of(&parsed);

        // Nothing below fails.
        let mut state = self.state.take()?;
        for (key, _) in self.flag_index_map.iter().zip(&stale).filter(|(_, s)| **s) {
            state.flags.remove(key);
            self.required_context_keys.remove(key);
        }
        let ParsingResult {
            flags,
            flag_set_metadata,
        } = parsed;
        state.flags.extend(flags);
        state.flag_set_metadata = flag_set_metadata;
        self.state = Some(state);
        self.required_context_keys.extend(required);
        let keep = |s: &bool| !*s;
        self.flag_index_map = merged(
            &order,
            std::mem::take(&mut self.flag_index_map)
                .into_iter()
                .zip(&stale)
                .filter(|(_, s)| keep(s))
                .map(|(k, _)| k),
            new_keys.into_iter(),
        );
        self.binary_plans = merged(
            &order,
            std::mem::take(&mut self.binary_plans)
                .into_iter()
                .zip(&stale)
                .filter(|(_, s)| keep(s))
                .map(|(p, _)| p),
            plans.into_iter(),
        );
        self.reuse = merged(
            &order,
            std::mem::take(&mut self.reuse)
                .into_iter()
                .zip(&stale)
                .filter(|(_, s)| keep(s))
                .map(|(t, _)| t),
            tokens.into_iter(),
        );
        self.loaded = true;
        Some(changed)
    }
}

#[cfg(test)]
mod tests;

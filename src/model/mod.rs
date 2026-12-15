//! Models for flagd feature flag configuration parsing.
//!
//! This module provides data structures for working with flagd feature flag configurations
//! according to the [flagd specification](https://flagd.dev/reference/flag-definitions/).

mod feature_flag;

pub(crate) use feature_flag::{resolve_scope, FlagSink};
pub use feature_flag::{FeatureFlag, ParsingResult};

use crate::types::EvaluationResult;
use serde::{Deserialize, Serialize};
use std::collections::HashMap;

/// Response from updating flag state indicating which flags have changed.
///
/// This is used for PROVIDER_CONFIGURATION_CHANGED events per the provider spec.
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct UpdateStateResponse {
    /// Whether the update was successful
    pub success: bool,

    /// Error message if the update failed
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,

    /// List of flag keys that were changed (added, removed, or mutated)
    #[serde(skip_serializing_if = "Option::is_none")]
    pub changed_flags: Option<Vec<String>>,

    /// Pre-evaluated results for static and disabled flags.
    ///
    /// These flags don't require targeting evaluation, so their results are
    /// computed during `update_state()` to allow host-side caching and avoid
    /// WASM boundary overhead on every evaluation call.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub pre_evaluated: Option<HashMap<String, EvaluationResult>>,

    /// Per-flag required context keys for host-side filtering.
    ///
    /// When present, the host should only serialize the listed context keys
    /// (plus `$flagd.*` enrichment and `targetingKey`) before calling evaluate.
    /// `None` for a flag means "send all context" (e.g., the rule uses `{"var": ""}`).
    #[serde(skip_serializing_if = "Option::is_none")]
    /// Flags whose rules read the same keys share one list.
    pub required_context_keys: Option<HashMap<String, std::sync::Arc<[String]>>>,

    /// Flag key to numeric index mapping for `evaluate_by_index_bin`.
    ///
    /// Allows the host to call `evaluate_by_index_bin(index, ...)` instead of
    /// passing flag key strings, avoiding string serialization overhead.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flag_indices: Option<HashMap<String, u32>>,

    /// Flag-set level metadata from the top-level `"metadata"` key in the flag configuration.
    ///
    /// Providers should cache this and return it from `getFlagSetMetadata()` / equivalent.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flag_set_metadata: Option<HashMap<String, serde_json::Value>>,
}

impl UpdateStateResponse {
    /// The response of a rejected update: `success: false` with `error`; the
    /// state that was loaded keeps serving.
    pub fn rejected(error: impl Into<String>) -> Self {
        Self {
            success: false,
            error: Some(error.into()),
            changed_flags: None,
            pre_evaluated: None,
            required_context_keys: None,
            flag_indices: None,
            flag_set_metadata: None,
        }
    }
}

//! Instance-based flag evaluator for Rust library usage.
//!
//! This module provides a `FlagEvaluator` struct that manages flag state
//! and validation mode per-instance, allowing multiple independent evaluators
//! in the same process without global state issues.

use crate::binary_result::{self, BinaryResult, VariantTableEntry};
use crate::limits::{check_config_size, check_context_size, check_json_depth, ContextSize};
use crate::model::{FeatureFlag, ParsingResult, UpdateStateResponse};
use crate::operators::resolve::{resolve_payload, ResolveExtras, ResolvePayload};
use crate::operators::{create_evaluator, FlagdLogic};
use crate::types::{ErrorCode, EvaluationResult, ResolutionReason};
#[cfg(feature = "validation")]
use crate::validation::validate_flags_config;
use datalogic_rs::bumpalo::collections::Vec as BumpVec;
use datalogic_rs::bumpalo::Bump;
use datalogic_rs::{ArenaExt, DataValue, Engine, Logic};
use serde_json::{Value as JsonValue, Value};
use std::borrow::Cow;
use std::cell::RefCell;
use std::collections::{HashMap, HashSet};
use std::sync::Arc;

thread_local! {
    /// Evaluation arena, reused across evaluations on this thread and reset
    /// before each one (datalogic-rs 5 evaluates into a `bumpalo::Bump`).
    static ARENA: RefCell<Bump> = RefCell::new(Bump::with_capacity(16 * 1024));
}

/// The error message of every evaluation before the first successful update
/// (error code `FLAG_NOT_FOUND`), in the Rust API, the WASM exports and every
/// wrapper alike.
pub const NO_STATE_MESSAGE: &str = "Flag state not initialized. Load a flag configuration first.";
/// Runs `f` with this thread's evaluation arena, freshly reset.
mod incremental;

pub(crate) use incremental::LoadSince;
pub use incremental::StateDelta;

fn with_arena<R>(f: impl FnOnce(&Bump) -> R) -> R {
    ARENA.with(|cell| match cell.try_borrow_mut() {
        Ok(mut bump) => {
            bump.reset();
            f(&bump)
        }
        // Re-entrant use (not expected): fall back to a private arena.
        Err(_) => f(&Bump::new()),
    })
}

thread_local! {
    /// The context arena of a batch evaluation: the context is parsed into
    /// it once and outlives the per-flag evaluation arena ([`ARENA`]).
    static CONTEXT_ARENA: RefCell<Bump> = RefCell::new(Bump::with_capacity(4 * 1024));
}

/// Runs `f` with this thread's batch context arena, freshly reset.
fn with_context_arena<R>(f: impl FnOnce(&Bump) -> R) -> R {
    CONTEXT_ARENA.with(|cell| match cell.try_borrow_mut() {
        Ok(mut bump) => {
            bump.reset();
            f(&bump)
        }
        Err(_) => f(&Bump::new()),
    })
}

/// An evaluation context as handed to the evaluator.
enum Ctx<'a> {
    /// A parsed `serde_json` context (Rust/Python API), borrowed: it is
    /// viewed in the evaluation arena, never cloned.
    Json(&'a Value),
    /// A context parsed straight into the evaluation arena from JSON text
    /// (WASM exports): strings borrow from the input.
    Data(&'a DataValue<'a>, &'a Bump),
}

/// What the targeting rule selected.
enum Selected {
    /// `null`: use the default variant.
    Null,
    /// A variant name.
    Variant(String),
    /// A `resolve` result: a variant name, or `None` to use the default
    /// variant, with the rule's reason and metadata, if any.
    Resolve {
        variant: Option<String>,
        extras: Option<Box<ResolveExtras>>,
    },
}

/// What a flag evaluation resolved to, before the result is built: shared by
/// the JSON result ([`EvaluationResult`]) and the binary result
/// ([`crate::binary_result`]), so both make the same decisions.
enum Resolution<'f> {
    /// The flag is disabled.
    Disabled,
    /// No variant: the flag has no default variant and none was selected
    /// (reason FALLBACK, no value).
    NoVariant {
        /// The reason and metadata of a `resolve` result.
        extras: Option<Box<ResolveExtras>>,
    },
    /// A variant of the flag, with reason STATIC, DEFAULT or TARGETING_MATCH.
    Variant {
        reason: ResolutionReason,
        name: Cow<'f, str>,
        value: &'f JsonValue,
        /// The reason and metadata of a `resolve` result: the reason
        /// replaces `reason`, the metadata is merged over the flag's.
        extras: Option<Box<ResolveExtras>>,
    },
    /// An error (no metadata).
    Error(ErrorCode, String),
}

impl Resolution<'_> {
    /// Attaches a `resolve` result's extras; an error drops them.
    fn with_extras(self, extras: Option<Box<ResolveExtras>>) -> Self {
        match self {
            Resolution::NoVariant { .. } => Resolution::NoVariant { extras },
            Resolution::Variant {
                reason,
                name,
                value,
                ..
            } => Resolution::Variant {
                reason,
                name,
                value,
                extras,
            },
            other => other,
        }
    }
}

/// The message of a targeting result that names the empty variant.
fn empty_variant_message(flag_key: &str) -> String {
    format!(
        "Targeting rule returned empty variant name for flag '{}'",
        flag_key
    )
}

/// The message of a targeting result that names a variant the flag lacks.
fn missing_variant_message(name: &str) -> String {
    format!(
        "Targeting rule returned variant '{}' which is not defined in flag variants",
        name
    )
}

/// What a flag's binary result needs, prepared when the flag is loaded
/// (#135): evaluating then takes no flag lookup by key, no variant name or
/// value clones and no message unless the result has one. Only the code and,
/// for an error, its message are produced.
pub(crate) struct BinaryPlan {
    /// The flag key (messages, `$flagd.flagKey` enrichment).
    key: Box<str>,
    /// The flag's variant names, sorted: a variant's position is its index in
    /// the code (see [`FlagEvaluator::variant_table`]).
    variant_names: Box<[String]>,
    rule: PlanRule,
}

/// How a [`BinaryPlan`] resolves.
enum PlanRule {
    /// The result doesn't depend on the context: a disabled flag, a flag
    /// without targeting, or a rule that doesn't compile.
    Fixed(BinaryResult),
    /// A compiled targeting rule.
    Targeting {
        logic: Arc<Logic>,
        /// The result when the rule returns `null`: the default variant.
        on_null: BinaryResult,
        /// The result when the rule returns an empty variant name.
        on_empty: BinaryResult,
        /// The context paths the rule reads, as compiled (`Facts::reads`,
        /// computed paths not counted): what decides whether a batch sorts
        /// a wide context ([`BATCH_SORT_MIN_READS`]). Counted on the first
        /// batch with a wide context that needs it, not at load: it walks
        /// the rule.
        reads: std::sync::OnceLock<u32>,
    },
}

impl BinaryPlan {
    /// The context paths the plan's rule reads (0 for a fixed result),
    /// counted on the first call.
    fn reads(&self) -> u32 {
        match &self.rule {
            PlanRule::Targeting { logic, reads, .. } => *reads
                .get_or_init(|| u32::try_from(logic.facts().reads().len()).unwrap_or(u32::MAX)),
            PlanRule::Fixed(_) => 0,
        }
    }

    /// The plan of `flag`: every outcome that doesn't depend on the context
    /// is resolved here, with the same decisions as [`FlagEvaluator::resolve_flag`].
    pub(crate) fn new(engine: &Engine, flag: &FeatureFlag, flag_key: &str) -> Self {
        Self::with_names(engine, flag, flag_key, sorted_variant_names(flag))
    }

    /// [`Self::new`] given the flag's sorted variant names.
    fn with_names(
        engine: &Engine,
        flag: &FeatureFlag,
        flag_key: &str,
        variant_names: Box<[String]>,
    ) -> Self {
        let encode =
            |resolution| FlagEvaluator::encode_resolution(resolution, flag_key, &variant_names);
        let rule = if flag.state == "DISABLED" {
            PlanRule::Fixed(encode(Resolution::Disabled))
        } else if let Some(message) = flag
            .resolve_error
            .as_deref()
            .filter(|_| flag.has_targeting())
        {
            // Its `$ref`s were over a resource limit: the rule is not evaluated.
            PlanRule::Fixed(encode(Resolution::Error(
                ErrorCode::ParseError,
                message.to_string(),
            )))
        } else {
            match &flag.targeting {
                Some(targeting) if flag.has_targeting() => {
                    let logic = match &flag.compiled_targeting {
                        Some(logic) => Ok(logic.clone()),
                        // Not compiled at load: compiling fails the same way
                        // on every evaluation, so it is done once here.
                        None => engine
                            .compile_arc(targeting.get())
                            .map_err(|e| e.to_string()),
                    };
                    match logic {
                        Ok(logic) => PlanRule::Targeting {
                            reads: std::sync::OnceLock::new(),
                            logic,
                            on_null: encode(FlagEvaluator::resolve_default(
                                flag,
                                ResolutionReason::Default,
                            )),
                            on_empty: match flag.default_variant.as_deref() {
                                None | Some("") => encode(Resolution::NoVariant { extras: None }),
                                Some(_) => encode(Resolution::Error(
                                    ErrorCode::General,
                                    empty_variant_message(flag_key),
                                )),
                            },
                        },
                        Err(e) => PlanRule::Fixed(encode(Resolution::Error(
                            ErrorCode::ParseError,
                            format!("Evaluation error: {}", e),
                        ))),
                    }
                }
                _ => PlanRule::Fixed(encode(FlagEvaluator::resolve_default(
                    flag,
                    ResolutionReason::Static,
                ))),
            }
        };
        Self {
            key: flag_key.into(),
            variant_names,
            rule,
        }
    }
}

/// A flag's variants as `[name, value]` pairs in `names` order (sorted: the
/// variant index of a binary result).
struct VariantPairs<'a>(&'a [String], &'a HashMap<String, JsonValue>);

impl serde::Serialize for VariantPairs<'_> {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_seq(
            self.0
                .iter()
                .map(|name| (name.as_str(), self.1.get(name).unwrap_or(&JsonValue::Null))),
        )
    }
}

/// The WASM load ([`FlagEvaluator::load_lean`], #309). Each flag, as it is
/// parsed, gets its binary plan and its entry in the response, and is
/// dropped: the instance keeps the plans, the host the rest. The response is
///
/// ```json
/// {"success": true,
///  "flags": [{"key", "hash", "variants": [[name, value]], "flagMetadata"?,
///             "preEvaluated"?, "requiredContextKeys"?}],
///  "flagSetMetadata"?: {}}
/// ```
///
/// with the flags in index order (sorted keys). Per flag: `hash` is
/// [`flag_hash`](crate::compile_cache::flag_hash) in hex, as `prepare_flags`
/// reports it (the host diffs it for `changedFlags`); `variants` and
/// `flagMetadata` are its variant table entry; `preEvaluated` is the result
/// of a static or disabled flag; `requiredContextKeys` the sorted context
/// keys its rule reads, absent when it reads the whole context. Each
/// distinct list is written once (#365): a flag whose list an earlier entry
/// of the response wrote has `"requiredContextKeysOf": i` instead, `i` that
/// entry's position in `flags` (not its flag index: in an incremental
/// response the two differ).
struct LeanLoad<'a> {
    evaluator: &'a FlagEvaluator,
    config_len: usize,
    out: Vec<u8>,
    plans: Vec<BinaryPlan>,
    error: Option<serde_json::Error>,
    key_lists: KeyLists,
    /// The position of the entry that wrote each list, by list id.
    written_at: Vec<u32>,
}

/// A [`LeanLoad`] that visited every flag: the response up to the end of
/// its flag entries, the plans in index order and the flag-set metadata.
pub(crate) struct LeanParts {
    pub(crate) out: Vec<u8>,
    pub(crate) plans: Vec<BinaryPlan>,
    pub(crate) flag_set_metadata: HashMap<String, JsonValue>,
}

impl LeanParts {
    /// Ends the response: the flags array, the fields `extra` writes (each
    /// starting with a comma), and the flag-set metadata. The buffer is
    /// then exactly the text, as `dealloc(ptr, len)` frees it.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    pub(crate) fn finish(
        &mut self,
        extra: impl FnOnce(&mut Vec<u8>),
    ) -> Result<(), UpdateStateResponse> {
        LeanLoad::finish(&mut self.out, &self.flag_set_metadata, extra).map_err(|e| {
            UpdateStateResponse::rejected(format!("Failed to serialize response: {}", e))
        })
    }
}

impl LeanLoad<'_> {
    /// Ends the response: the flags array, `extra`'s fields and the flag-set
    /// metadata. The buffer is then exactly the text, as `dealloc(ptr, len)`
    /// frees it.
    fn finish(
        out: &mut Vec<u8>,
        flag_set_metadata: &HashMap<String, JsonValue>,
        extra: impl FnOnce(&mut Vec<u8>),
    ) -> Result<(), serde_json::Error> {
        out.push(b']');
        extra(out);
        if !flag_set_metadata.is_empty() {
            out.extend_from_slice(br#","flagSetMetadata":"#);
            serde_json::to_writer(&mut *out, flag_set_metadata)?;
        }
        out.push(b'}');
        out.shrink_to_fit();
        Ok(())
    }
}

impl crate::model::FlagSink for LeanLoad<'_> {
    fn start(&mut self, flags: usize) {
        self.out = Vec::new();
        self.plans = Vec::new();
        self.error = None;
        self.key_lists = KeyLists::default();
        self.written_at = Vec::new();
        // Reserved before any flag is parsed, so the response sits below the
        // plans instead of being moved up past them as it grows. The entries
        // hold the variants and metadata of the configuration, which take
        // less than its text, plus a hash and keys per flag.
        let _ = self.out.try_reserve_exact(self.config_len + flags * 64);
        self.plans.reserve_exact(flags);
        self.out.extend_from_slice(br#"{"success":true,"flags":["#);
    }

    fn flag(
        &mut self,
        key: &str,
        flag: FeatureFlag,
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) {
        if self.error.is_some() {
            return;
        }
        let plan = BinaryPlan::new(self.evaluator.logic.engine(), &flag, key);
        if !self.plans.is_empty() {
            self.out.push(b',');
        }
        let position = u32::try_from(self.plans.len()).unwrap_or(u32::MAX);
        let written_at = &mut self.written_at;
        let keys = flag
            .compiled_targeting
            .as_ref()
            .and_then(|rule| self.key_lists.of(rule))
            .map(|(id, list)| match written_at.get(id as usize) {
                Some(&at) => RequiredKeys::Of(at),
                None => {
                    written_at.push(position);
                    RequiredKeys::List(list)
                }
            });
        let entry = LeanEntry {
            evaluator: self.evaluator,
            key,
            flag: &flag,
            names: &plan.variant_names,
            flag_set_metadata,
            keys,
        };
        if let Err(e) = serde_json::to_writer(&mut self.out, &entry) {
            self.error = Some(e);
        }
        self.plans.push(plan);
    }
}

/// A flag's entry in the [`LeanLoad`] response.
struct LeanEntry<'a> {
    evaluator: &'a FlagEvaluator,
    key: &'a str,
    flag: &'a FeatureFlag,
    names: &'a [String],
    flag_set_metadata: &'a HashMap<String, JsonValue>,
    keys: Option<RequiredKeys<'a>>,
}

/// A [`LeanEntry`]'s required context keys: the list, or the position of
/// the earlier entry that wrote the same list.
enum RequiredKeys<'a> {
    List(&'a [String]),
    Of(u32),
}

impl serde::Serialize for LeanEntry<'_> {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        use serde::ser::SerializeMap;
        let flag = self.flag;
        let mut map = serializer.serialize_map(None)?;
        map.serialize_entry("key", self.key)?;
        map.serialize_entry(
            "hash",
            &format!("{:016x}", crate::compile_cache::flag_hash(flag)),
        )?;
        map.serialize_entry("variants", &VariantPairs(self.names, &flag.variants))?;
        let metadata = MergedMetadata {
            flag_set: self.flag_set_metadata,
            flag: &flag.metadata,
        };
        if !metadata.is_empty() {
            map.serialize_entry("flagMetadata", &metadata)?;
        }
        if let Some(result) = self
            .evaluator
            .pre_evaluated(self.key, flag, self.flag_set_metadata)
        {
            map.serialize_entry("preEvaluated", &result)?;
        }
        match self.keys {
            Some(RequiredKeys::List(keys)) => map.serialize_entry("requiredContextKeys", keys)?,
            Some(RequiredKeys::Of(at)) => map.serialize_entry("requiredContextKeysOf", &at)?,
            None => {}
        }
        map.end()
    }
}

/// [`FlagEvaluator::merge_metadata`] as a JSON object written from both maps:
/// the flag-set entries not starting with `$` that the flag does not
/// override, then the flag's own.
pub(crate) struct MergedMetadata<'a> {
    pub(crate) flag_set: &'a HashMap<String, JsonValue>,
    pub(crate) flag: &'a HashMap<String, JsonValue>,
}

impl MergedMetadata<'_> {
    fn inherited(&self) -> impl Iterator<Item = (&String, &JsonValue)> {
        self.flag_set
            .iter()
            .filter(|(key, _)| !key.starts_with('$') && !self.flag.contains_key(*key))
    }

    /// True when the merged map is empty (`merge_metadata` returns `None`).
    pub(crate) fn is_empty(&self) -> bool {
        self.flag.is_empty() && self.inherited().next().is_none()
    }
}

impl serde::Serialize for MergedMetadata<'_> {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_map(self.inherited().chain(self.flag.iter()))
    }
}

/// Writes a precomputed binary result: its code, and its message into `message`.
fn emit(result: &BinaryResult, message: &mut String) -> u32 {
    if let Some(m) = &result.message {
        message.push_str(m);
    }
    result.code
}

/// Writes an error result without a variant: the code, and `text` into `message`.
fn emit_error(
    reason: &ResolutionReason,
    error: &ErrorCode,
    text: std::fmt::Arguments<'_>,
    message: &mut String,
) -> u32 {
    use std::fmt::Write;
    let _ = message.write_fmt(text);
    binary_result::NO_VARIANT
        | (binary_result::reason_code(reason) << binary_result::REASON_SHIFT)
        | (binary_result::error_code(Some(error)) << binary_result::ERROR_SHIFT)
        | binary_result::HAS_MESSAGE
}

/// How a load treats the JSON Schema validation of a configuration (#341).
///
/// Only [`Strict`](Self::Strict) validates during the load.
/// [`Permissive`](Self::Permissive) and [`Off`](Self::Off) load alike, without
/// the schema: the host of a `Permissive` evaluator validates afterwards, off
/// the load path, with [`validate_config`](crate::validation::validate_config)
/// (the `validate_flags` export) and reports the errors as warnings. Every
/// other check stays in every mode: the size limit, the JSON depth, the `$ref`
/// budget, the resolved depth and the parse (malformed JSON or YAML, a flag
/// without `state` or `variants`), so a configuration cannot exhaust memory or
/// the stack. A flag the schema would reject but that parses is loaded, and
/// its problem surfaces when it is evaluated.
///
/// Without the `validation` feature (the evaluator WASM module, #348) no mode
/// validates: a Strict host validates with the validator module's
/// `validate_flags` what the module loaded (the whole configuration, or the
/// reduced one of an incremental load, `take_load_reduced`, #362), and the
/// module keeps the default mode, whose byte its reuse tokens hash.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
#[repr(u8)]
pub enum ValidationMode {
    /// Validate during the load and reject an invalid configuration (the default).
    #[default]
    Strict = 0,
    /// Load without validation; the host validates in the background and
    /// reports the errors as warnings.
    Permissive = 1,
    /// Load without validation; for configurations validated upstream.
    Off = 2,
}

/// Instance-based flag evaluator.
///
/// This struct holds flag configuration and validation mode, allowing
/// multiple independent evaluators without global state conflicts.
///
/// # Evaluation entry points
///
/// The supported Rust API, by who prepares the context:
///
/// - **The evaluator enriches it** (adds `$flagd.flagKey` and `$flagd.timestamp`,
///   replacing a caller's `$flagd`; no default `targetingKey`):
///   [`evaluate_flag`](Self::evaluate_flag) (a borrowed `serde_json::Value`,
///   never cloned: only the keys the rule reads are viewed), and the type-checked
///   [`evaluate_bool`](Self::evaluate_bool),
///   [`evaluate_string`](Self::evaluate_string),
///   [`evaluate_int`](Self::evaluate_int),
///   [`evaluate_float`](Self::evaluate_float) and
///   [`evaluate_object`](Self::evaluate_object).
/// - **The host may have enriched it** (enriched only when it has no
///   `$flagd`): [`evaluate_flag_pre_enriched`](Self::evaluate_flag_pre_enriched),
///   [`evaluate_flag_by_index`](Self::evaluate_flag_by_index) (by the index
///   from `flagIndices`), and their JSON-text forms
///   [`evaluate_flag_by_index_str`](Self::evaluate_flag_by_index_str) and
///   [`evaluate_flag_str`](Self::evaluate_flag_str) (whose `always_enrich`
///   picks either rule).
/// - **Binary results** (what the WASM export `evaluate_by_index_bin` runs):
///   [`evaluate_flag_by_index_bin`](Self::evaluate_flag_by_index_bin), rebuilt
///   with [`variant_table`](Self::variant_table) and
///   [`crate::binary_result::decode`].
///
/// The per-instance compile cache ([`crate::compile_cache`]) is separate:
/// it evaluates host-held flag payloads without an evaluator state.
///
/// # Example
///
/// ```
/// use flagd_evaluator::FlagEvaluator;
/// use flagd_evaluator::ValidationMode;
///
/// let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
///
/// let config = r#"{
///     "flags": {
///         "myFlag": {
///             "state": "ENABLED",
///             "defaultVariant": "on",
///             "variants": {
///                 "on": true,
///                 "off": false
///             }
///         }
///     }
/// }"#;
///
/// evaluator.update_state(config);
/// ```
pub struct FlagEvaluator {
    state: Option<ParsingResult>,
    validation_mode: ValidationMode,
    /// Handle to the shared datalogic engine with the flagd operators
    logic: FlagdLogic,
    /// Index-to-flag-key mapping for O(1) evaluate_by_index_bin lookups
    flag_index_map: Vec<String>,
    /// Top-level context keys each targeting flag reads (always including
    /// `targetingKey`). Flags missing from the map need the full context.
    required_context_keys: HashMap<String, Arc<[String]>>,
    /// Binary result plan per flag index (sorted variant names and the
    /// outcomes that don't depend on the context).
    binary_plans: Vec<BinaryPlan>,
    /// A configuration is loaded: by [`update_state`](Self::update_state)
    /// (with the state above) or by the WASM load (binary plans only).
    loaded: bool,
    /// The reuse token of each flag by index, for an incremental
    /// [`update_state`](Self::update_state) (#330); empty when the next one
    /// loads the whole configuration. The WASM load keeps none (its host
    /// does).
    reuse: Vec<crate::compile_cache::ReuseToken>,
    /// Whether `update_state` keeps reuse tokens (see `reuse`).
    incremental: bool,
}

impl std::fmt::Debug for FlagEvaluator {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("FlagEvaluator")
            .field("state", &self.state)
            .field("validation_mode", &self.validation_mode)
            .field("logic", &"<Engine>")
            .field("flag_index_map", &self.flag_index_map)
            .field("required_context_keys", &self.required_context_keys)
            .finish()
    }
}

impl FlagEvaluator {
    /// Creates a new flag evaluator with the specified validation mode.
    ///
    /// # Arguments
    ///
    /// * `validation_mode` - The validation mode to use for this evaluator
    pub fn new(validation_mode: ValidationMode) -> Self {
        Self {
            state: None,
            validation_mode,
            logic: create_evaluator(),
            flag_index_map: Vec::new(),
            required_context_keys: HashMap::new(),
            binary_plans: Vec::new(),
            loaded: false,
            reuse: Vec::new(),
            incremental: true,
        }
    }

    /// Makes every [`update_state`](Self::update_state) a whole load that
    /// keeps no reuse tokens: for an evaluator that loads once
    /// (`prepare_flags`), which then neither hashes the flags nor opens a
    /// `$ref` scope of its own inside its caller's.
    pub(crate) fn load_whole_only(&mut self) {
        self.incremental = false;
    }

    /// Gets a reference to the DataLogic engine.
    /// This allows reusing the engine without recreation overhead.
    pub fn logic(&self) -> &'static Engine {
        self.logic.engine()
    }

    /// Updates the flag state with a new configuration.
    ///
    /// This validates and parses the provided JSON configuration, then stores it.
    /// The behavior when validation fails depends on the evaluator's validation mode.
    ///
    /// # Arguments
    ///
    /// * `json_config` - JSON string containing the flag configuration
    ///
    /// # Returns
    ///
    /// The [`UpdateStateResponse`]: `success` with the changed flag keys, or
    /// `success: false` and `error` when the configuration is rejected (the
    /// loaded state keeps serving). There is no `Err`.
    pub fn update_state(&mut self, json_config: &str) -> UpdateStateResponse {
        match self.load(json_config) {
            Ok((changed_flags, _)) => self.loaded_response(changed_flags),
            Err(rejected) => rejected,
        }
    }

    /// [`update_state_json_or_yaml`](Self::update_state_json_or_yaml), with
    /// a response in proportion to the flags the update loaded (#330) for a
    /// host that keeps the response's caches: after an incremental load, the
    /// [`StateDelta`] names the flags loaded and removed, the response's
    /// `pre_evaluated` and `required_context_keys` hold entries of the
    /// loaded flags only, and `flag_indices` is present only when the set of
    /// keys changed (whole then). Without a delta the response is
    /// `update_state`'s.
    pub fn update_state_delta(
        &mut self,
        config: &str,
    ) -> (UpdateStateResponse, Option<StateDelta>) {
        let converted;
        let json = if crate::yaml::is_json(config) {
            config
        } else {
            if let Err(e) = check_config_size("Config", config.len()) {
                return (UpdateStateResponse::rejected(e), None);
            }
            match crate::yaml::yaml_to_json(config) {
                Ok(json) => {
                    converted = json;
                    &converted
                }
                Err(e) => return (UpdateStateResponse::rejected(e), None),
            }
        };
        match self.load(json) {
            Ok((changed_flags, None)) => (self.loaded_response(changed_flags), None),
            Ok((changed_flags, Some(delta))) => {
                (self.delta_response(changed_flags, &delta), Some(delta))
            }
            Err(rejected) => (rejected, None),
        }
    }

    /// Validates, parses and stores `json_config` (see
    /// [`update_state`](Self::update_state)): the sorted keys of the changed
    /// flags, or the rejected update (the loaded state keeps serving).
    /// With the [`StateDelta`] of an incremental load.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    fn load(
        &mut self,
        json_config: &str,
    ) -> Result<(Vec<String>, Option<StateDelta>), UpdateStateResponse> {
        // Only the flags that changed since the loaded configuration, when
        // it can (#330); the result is the whole load's.
        if !self.incremental {
            return self.load_whole(json_config).map(|c| (c, None));
        }
        if let Some((changed_flags, delta)) = self.load_since(json_config) {
            return Ok((changed_flags, Some(delta)));
        }
        // The whole load, recording each flag's `$ref` cost for its reuse
        // token. The tokens are hashed after the load, so the split adds
        // nothing to its peak memory.
        let (loaded, recorded) =
            crate::model::resolve_scope::scoped(None, || self.load_whole(json_config));
        let changed_flags = loaded?;
        self.reuse = crate::compile_cache::tokens_of(
            json_config,
            self.validation_mode,
            self.flag_index_map.iter().map(String::as_str),
            &recorded,
        )
        .unwrap_or_default();
        Ok((changed_flags, None))
    }

    /// Validates, parses and stores the whole of `json_config` (see
    /// [`load`](Self::load)), without reuse tokens.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    fn load_whole(&mut self, json_config: &str) -> Result<Vec<String>, UpdateStateResponse> {
        self.admit(json_config)?;
        let new_parsing_result =
            ParsingResult::parse(json_config).map_err(UpdateStateResponse::rejected)?;
        crate::alloc_stats::phase("parse");

        // Detect changed flags
        let changed_flags = self.detect_changed_flags(&new_parsing_result);
        crate::alloc_stats::phase("changes");

        // Nothing below fails: the previous state is freed before the new
        // one's plans and maps are built, so they reuse its memory instead
        // of adding to a reload's high-water mark (#309).
        self.clear_state();
        crate::alloc_stats::phase("drop_old");

        // Binary result plans per flag index (flag keys in sorted order)
        let mut index_to_key: Vec<String> = new_parsing_result.flags.keys().cloned().collect();
        index_to_key.sort();
        let engine = self.logic.engine();
        self.binary_plans = index_to_key
            .iter()
            .map(|key| BinaryPlan::new(engine, &new_parsing_result.flags[key], key))
            .collect();
        crate::alloc_stats::phase("plans");

        // Store the index-to-key mapping for evaluate_by_index_bin lookups
        self.flag_index_map = index_to_key;

        // Keep the required keys to filter contexts passed to the native API
        self.required_context_keys = Self::required_context_keys_of(&new_parsing_result);
        crate::alloc_stats::phase("maps");

        // Store the new state
        self.state = Some(new_parsing_result);
        self.loaded = true;
        crate::alloc_stats::phase("store");
        Ok(changed_flags)
    }

    /// The WASM load (`load_flags`, #309): validates and parses `json_config`
    /// as [`update_state`](Self::update_state) does, keeping only the binary
    /// plans, and returns the response JSON written flag by flag as each flag
    /// is parsed (see [`LeanLoad`]). The flags themselves are not kept, so
    /// the native evaluation API answers no flag after it; the binary
    /// evaluations do. On a rejection the loaded configuration keeps serving.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    pub(crate) fn load_lean(&mut self, json_config: &str) -> Result<Vec<u8>, UpdateStateResponse> {
        let mut parts = self.lean_visit(json_config)?;
        parts.finish(|_| {})?;
        Ok(self.store_lean(parts))
    }

    /// The checks and the one pass of [`load_lean`](Self::load_lean): the
    /// response's flag entries, the plans and the flag-set metadata. Stores
    /// nothing.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    pub(crate) fn lean_visit(&self, json_config: &str) -> Result<LeanParts, UpdateStateResponse> {
        self.admit(json_config)?;
        let mut sink = LeanLoad {
            evaluator: self,
            config_len: json_config.len(),
            out: Vec::new(),
            plans: Vec::new(),
            error: None,
            key_lists: KeyLists::default(),
            written_at: Vec::new(),
        };
        let flag_set_metadata = ParsingResult::visit_flags(json_config, &mut sink)
            .map_err(UpdateStateResponse::rejected)?;
        crate::alloc_stats::phase("flags");
        let LeanLoad {
            out, plans, error, ..
        } = sink;
        if let Some(e) = error {
            return Err(UpdateStateResponse::rejected(format!(
                "Failed to serialize response: {}",
                e
            )));
        }
        Ok(LeanParts {
            out,
            plans,
            flag_set_metadata,
        })
    }

    /// Replaces the state with the plans of a finished [`LeanParts`]; its
    /// response.
    pub(crate) fn store_lean(&mut self, parts: LeanParts) -> Vec<u8> {
        let LeanParts {
            out,
            plans,
            flag_set_metadata,
        } = parts;
        drop(flag_set_metadata);
        self.clear_state();
        self.binary_plans = plans;
        self.loaded = true;
        crate::alloc_stats::phase("store");
        out
    }

    /// [`load_lean`](Self::load_lean) for JSON or YAML, as
    /// [`update_state_json_or_yaml`](Self::update_state_json_or_yaml).
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    pub(crate) fn load_lean_json_or_yaml(
        &mut self,
        config: &str,
    ) -> Result<Vec<u8>, UpdateStateResponse> {
        if crate::yaml::is_json(config) {
            self.load_lean(config)
        } else {
            check_config_size("Config", config.len()).map_err(UpdateStateResponse::rejected)?;
            let json = crate::yaml::yaml_to_json(config).map_err(UpdateStateResponse::rejected)?;
            self.load_lean(&json)
        }
    }

    /// The checks before a configuration is parsed: size, depth, and (in
    /// [`ValidationMode::Strict`] only) the schema.
    #[allow(clippy::result_large_err)] // once per load; the rejection is the response
    fn admit(&self, json_config: &str) -> Result<(), UpdateStateResponse> {
        // Reject oversized and too deeply nested configurations before parsing,
        // in every mode; the state that is loaded keeps serving.
        check_config_size("Config", json_config.len())
            .and_then(|()| check_json_depth(json_config))
            .map_err(UpdateStateResponse::rejected)?;
        crate::alloc_stats::phase("checks");

        #[cfg(feature = "validation")]
        if self.validation_mode == ValidationMode::Strict {
            let validation_result = validate_flags_config(json_config);
            crate::alloc_stats::phase("validate");
            if let Err(validation_error) = validation_result {
                return Err(UpdateStateResponse::rejected(
                    validation_error.to_json_string(),
                ));
            }
        }
        Ok(())
    }

    /// The response of a successful [`load`](Self::load), built from the
    /// stored state.
    fn loaded_response(&self, changed_flags: Vec<String>) -> UpdateStateResponse {
        let Some(state) = &self.state else {
            return UpdateStateResponse::rejected("No state after a successful update");
        };
        let pre_evaluated = self.pre_evaluate_static_flags(state);
        let required_context_keys: HashMap<String, Arc<[String]>> = self
            .required_context_keys
            .iter()
            .map(|(key, keys)| (key.clone(), Arc::clone(keys)))
            .collect();
        let flag_indices: HashMap<String, u32> = self
            .flag_index_map
            .iter()
            .enumerate()
            .map(|(index, key)| (key.clone(), index as u32))
            .collect();
        UpdateStateResponse {
            success: true,
            error: None,
            changed_flags: Some(changed_flags),
            pre_evaluated: (!pre_evaluated.is_empty()).then_some(pre_evaluated),
            required_context_keys: (!required_context_keys.is_empty())
                .then_some(required_context_keys),
            flag_indices: (!flag_indices.is_empty()).then_some(flag_indices),
            flag_set_metadata: (!state.flag_set_metadata.is_empty())
                .then(|| state.flag_set_metadata.clone()),
        }
    }

    /// [`loaded_response`](Self::loaded_response) after an incremental load,
    /// with the caches of the loaded flags only (see
    /// [`update_state_delta`](Self::update_state_delta)).
    fn delta_response(
        &self,
        changed_flags: Vec<String>,
        delta: &StateDelta,
    ) -> UpdateStateResponse {
        let Some(state) = &self.state else {
            return UpdateStateResponse::rejected("No state after a successful update");
        };
        let pre_evaluated: HashMap<String, EvaluationResult> = delta
            .loaded
            .iter()
            .filter_map(|key| {
                let flag = state.flags.get(key)?;
                self.pre_evaluated(key, flag, &state.flag_set_metadata)
                    .map(|result| (key.clone(), result))
            })
            .collect();
        let required_context_keys: HashMap<String, Arc<[String]>> = delta
            .loaded
            .iter()
            .filter_map(|key| {
                let keys = self.required_context_keys.get(key)?;
                Some((key.clone(), Arc::clone(keys)))
            })
            .collect();
        let flag_indices = delta.keys_changed.then(|| {
            self.flag_index_map
                .iter()
                .enumerate()
                .map(|(index, key)| (key.clone(), index as u32))
                .collect::<HashMap<String, u32>>()
        });
        UpdateStateResponse {
            success: true,
            error: None,
            changed_flags: Some(changed_flags),
            pre_evaluated: (!pre_evaluated.is_empty()).then_some(pre_evaluated),
            required_context_keys: (!required_context_keys.is_empty())
                .then_some(required_context_keys),
            flag_indices: flag_indices.filter(|m| !m.is_empty()),
            flag_set_metadata: (!state.flag_set_metadata.is_empty())
                .then(|| state.flag_set_metadata.clone()),
        }
    }

    /// Load flag configuration from a YAML string.
    ///
    /// Converts the YAML to JSON and calls [`update_state`](Self::update_state). The JSON Schema
    /// validation that runs inside `update_state` applies to the converted JSON.
    ///
    /// # Errors
    ///
    /// YAML that does not parse is a rejected update (`success: false`), as in
    /// [`update_state`](Self::update_state); the loaded state keeps serving.
    pub fn update_state_from_yaml(&mut self, yaml_config: &str) -> UpdateStateResponse {
        // Checked before conversion: the limit applies to the payload given.
        if let Err(e) = check_config_size("Config", yaml_config.len()) {
            return UpdateStateResponse::rejected(e);
        }
        match crate::yaml::yaml_to_json(yaml_config) {
            Ok(json) => self.update_state(&json),
            Err(e) => UpdateStateResponse::rejected(e),
        }
    }

    /// Load flag configuration from a JSON or YAML string.
    ///
    /// A configuration whose first non-whitespace character is `{` is JSON
    /// and goes to [`update_state`](Self::update_state); anything else is
    /// YAML and goes to [`update_state_from_yaml`](Self::update_state_from_yaml).
    ///
    /// # Errors
    ///
    /// A configuration that does not parse is a rejected update
    /// (`success: false`), as in [`update_state`](Self::update_state).
    pub fn update_state_json_or_yaml(&mut self, config: &str) -> UpdateStateResponse {
        if crate::yaml::is_json(config) {
            self.update_state(config)
        } else {
            self.update_state_from_yaml(config)
        }
    }

    /// Gets a reference to the current flag state.
    pub fn get_state(&self) -> Option<&ParsingResult> {
        self.state.as_ref()
    }

    /// Gets the validation mode for this evaluator.
    pub fn validation_mode(&self) -> ValidationMode {
        self.validation_mode
    }

    /// Sets the validation mode for this evaluator.
    ///
    /// This affects how subsequent `update_state` calls will handle validation errors.
    pub fn set_validation_mode(&mut self, mode: ValidationMode) {
        self.validation_mode = mode;
    }

    /// Clears the flag state.
    pub fn clear_state(&mut self) {
        // Assigned, not cleared: the memory is given back, not kept for reuse.
        self.state = None;
        self.flag_index_map = Vec::new();
        self.required_context_keys = HashMap::new();
        self.binary_plans = Vec::new();
        self.loaded = false;
        self.reuse = Vec::new();
    }

    /// True when a configuration is loaded (the binary evaluations answer
    /// from it).
    pub fn is_loaded(&self) -> bool {
        self.loaded
    }

    // =========================================================================
    // Core evaluation methods
    // =========================================================================

    /// Evaluates a feature flag against a context.
    ///
    /// This is the main evaluation method that handles all flag types.
    ///
    /// The context is borrowed and never cloned: only the context keys the
    /// flag's targeting rule reads (plus `targetingKey`) are viewed, so the
    /// cost does not grow with the size of the context. When the keys cannot
    /// be determined statically the full context is viewed. Static and
    /// disabled flags do not touch the context at all.
    ///
    /// A context over [`MAX_CONTEXT_BYTES`](crate::limits::MAX_CONTEXT_BYTES)
    /// or nested deeper than [`MAX_JSON_DEPTH`](crate::limits::MAX_JSON_DEPTH)
    /// is INVALID_CONTEXT. It is measured after filtering, like the bytes a
    /// WASM host sends: a large value the rule does not read does not count.
    /// [`evaluate_flag_str`](Self::evaluate_flag_str) measures its text as given.
    ///
    /// # Arguments
    /// * `flag_key` - The key of the flag to evaluate
    /// * `context` - The evaluation context (JSON object)
    ///
    /// # Returns
    /// An EvaluationResult containing the resolved value, variant, reason, and metadata
    ///
    /// # Example
    ///
    /// ```
    /// use flagd_evaluator::{FlagEvaluator, ValidationMode};
    /// use serde_json::json;
    ///
    /// let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
    /// evaluator.update_state(r#"{"flags": {"premium": {
    ///     "state": "ENABLED", "defaultVariant": "off",
    ///     "variants": {"on": true, "off": false},
    ///     "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}
    /// }}}"#);
    ///
    /// let context = json!({"tier": "gold", "attributes": {"many": "values"}});
    /// let result = evaluator.evaluate_flag("premium", &context);
    /// assert_eq!(result.value, json!(true));
    /// ```
    pub fn evaluate_flag(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, None, true)
    }

    /// Evaluates a boolean flag with type checking.
    pub fn evaluate_bool(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, Some(ExpectedType::Boolean), true)
    }

    /// Evaluates a string flag with type checking.
    pub fn evaluate_string(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, Some(ExpectedType::String), true)
    }

    /// Evaluates an integer flag with type checking.
    pub fn evaluate_int(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, Some(ExpectedType::Integer), true)
    }

    /// Evaluates a float flag with type checking.
    pub fn evaluate_float(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, Some(ExpectedType::Float), true)
    }

    /// Evaluates an object flag with type checking.
    pub fn evaluate_object(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, context, Some(ExpectedType::Object), true)
    }

    // =========================================================================
    // Internal evaluation logic
    // =========================================================================

    /// Internal method that handles evaluation with optional type checking.
    fn evaluate_with_type_check(
        &self,
        flag_key: &str,
        context: &Value,
        expected_type: Option<ExpectedType>,
        needs_enrichment: bool,
    ) -> EvaluationResult {
        self.evaluate_ctx(
            flag_key,
            Ctx::Json(context),
            expected_type,
            needs_enrichment,
        )
    }

    /// [`Self::evaluate_with_type_check`] over either context form.
    fn evaluate_ctx(
        &self,
        flag_key: &str,
        context: Ctx<'_>,
        expected_type: Option<ExpectedType>,
        needs_enrichment: bool,
    ) -> EvaluationResult {
        // Get flag and metadata from state - avoid cloning the flag!
        let state = match &self.state {
            Some(s) => s,
            None => {
                // No configuration means no flags: like any unknown key.
                return EvaluationResult::error(ErrorCode::FlagNotFound, NO_STATE_MESSAGE);
            }
        };

        // Look up flag by reference (no clone!)
        let flag = match state.flags.get(flag_key) {
            Some(f) => f,
            None => {
                // Flag not found - return flag-set metadata per spec (best effort)
                let flag_set_metadata =
                    Self::merge_metadata_flag_set_only(&state.flag_set_metadata);
                return EvaluationResult {
                    value: JsonValue::Null,
                    variant: None,
                    reason: ResolutionReason::Error,
                    error_code: Some(ErrorCode::FlagNotFound),
                    error_message: Some(format!("Flag '{}' not found in configuration", flag_key)),
                    flag_metadata: flag_set_metadata,
                };
            }
        };

        // Perform the evaluation
        let result = self.evaluate_flag_core(
            flag,
            flag_key,
            context,
            needs_enrichment,
            &state.flag_set_metadata,
        );

        // Apply type checking if requested
        match expected_type {
            Some(expected) => self.apply_type_check(result, expected),
            None => result,
        }
    }

    /// Core flag evaluation logic.
    fn evaluate_flag_core(
        &self,
        flag: &FeatureFlag,
        flag_key: &str,
        context: Ctx<'_>,
        needs_enrichment: bool,
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) -> EvaluationResult {
        let resolution = self.resolve_flag(flag, flag_key, context, needs_enrichment);
        Self::build_result(resolution, flag, flag_set_metadata)
    }

    /// Builds the [`EvaluationResult`] of a [`Resolution`].
    fn build_result(
        resolution: Resolution<'_>,
        flag: &FeatureFlag,
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) -> EvaluationResult {
        match resolution {
            // A disabled flag is not an error: reason DISABLED, no value, no
            // variant, and still its metadata, per spec.
            Resolution::Disabled => EvaluationResult {
                value: JsonValue::Null,
                variant: None,
                reason: ResolutionReason::Disabled,
                error_code: None,
                error_message: None,
                flag_metadata: Self::merge_metadata(flag_set_metadata, &flag.metadata),
            },
            Resolution::NoVariant { extras } => {
                Self::apply_extras(Self::no_variant(flag_set_metadata, flag), extras)
            }
            Resolution::Variant {
                reason,
                name,
                value,
                extras,
            } => {
                let result = EvaluationResult {
                    value: value.clone(),
                    variant: Some(name.into_owned()),
                    reason,
                    error_code: None,
                    error_message: None,
                    flag_metadata: None,
                };
                // Lazy metadata: only merge if there's actually metadata
                Self::apply_extras(
                    Self::with_lazy_metadata(flag_set_metadata, &flag.metadata, result),
                    extras,
                )
            }
            Resolution::Error(code, message) => EvaluationResult::error(code, message),
        }
    }

    /// Applies a `resolve` result's extras: its reason replaces the result's,
    /// its metadata is merged over the flag set and flag metadata.
    fn apply_extras(
        mut result: EvaluationResult,
        extras: Option<Box<ResolveExtras>>,
    ) -> EvaluationResult {
        if let Some(extras) = extras {
            let ResolveExtras { reason, metadata } = *extras;
            if let Some(reason) = reason {
                result.reason = ResolutionReason::Custom(reason);
            }
            if !metadata.is_empty() {
                result
                    .flag_metadata
                    .get_or_insert_with(HashMap::new)
                    .extend(metadata);
            }
        }
        result
    }

    /// Packs a [`Resolution`] into a binary result (see [`crate::binary_result`]),
    /// given the flag's sorted variant names.
    fn encode_resolution(
        resolution: Resolution<'_>,
        flag_key: &str,
        variant_names: &[String],
    ) -> BinaryResult {
        match resolution {
            Resolution::Disabled => BinaryResult::variant(&ResolutionReason::Disabled, None),
            Resolution::NoVariant { extras: None } => {
                BinaryResult::variant(&ResolutionReason::Fallback, None)
            }
            Resolution::NoVariant {
                extras: Some(extras),
            } => BinaryResult::variant_with_extras(
                &ResolutionReason::Fallback,
                None,
                extras.to_json(),
            ),
            Resolution::Variant {
                reason,
                name,
                extras,
                ..
            } => {
                // The name comes from the flag's variants, so it is in the
                // list, and 24 bits cover every list a WASM host can load
                // (2^24 names exceed the configuration size limit).
                match binary_result::variant_index(variant_names, &name) {
                    Some(i) if (i as u32) < binary_result::NO_VARIANT => match extras {
                        None => BinaryResult::variant(&reason, Some(i as u32)),
                        Some(extras) => BinaryResult::variant_with_extras(
                            &reason,
                            Some(i as u32),
                            extras.to_json(),
                        ),
                    },
                    _ => BinaryResult::error(
                        &ResolutionReason::Error,
                        &ErrorCode::General,
                        format!(
                            "Variant '{}' of flag '{}' has no binary result index",
                            name, flag_key
                        ),
                    ),
                }
            }
            Resolution::Error(code, message) => {
                BinaryResult::error(&ResolutionReason::Error, &code, message)
            }
        }
    }

    /// Decides what a flag evaluation resolves to, without building the
    /// result (no value or metadata clones): the logic shared by the JSON
    /// result and the binary result.
    fn resolve_flag<'f>(
        &self,
        flag: &'f FeatureFlag,
        flag_key: &str,
        context: Ctx<'_>,
        needs_enrichment: bool,
    ) -> Resolution<'f> {
        if flag.state == "DISABLED" {
            return Resolution::Disabled;
        }

        // No targeting rule, or an empty object "{}"
        if !flag.has_targeting() {
            return Self::resolve_default(flag, ResolutionReason::Static);
        }
        // Its `$ref`s were over a resource limit: the rule is not evaluated.
        if let Some(message) = &flag.resolve_error {
            return Resolution::Error(ErrorCode::ParseError, message.to_string());
        }

        let selected = match self.run_targeting(flag, flag_key, context, needs_enrichment) {
            Ok(selected) => selected,
            Err(TargetingError::Rule(e)) => {
                return Resolution::Error(ErrorCode::ParseError, format!("Evaluation error: {}", e))
            }
            Err(TargetingError::InvalidContext(message)) => {
                return Resolution::Error(ErrorCode::InvalidContext, message)
            }
        };

        // Targeting returned null: use the default variant
        let (variant_name, extras) = match selected {
            Selected::Null => return Self::resolve_default(flag, ResolutionReason::Default),
            Selected::Variant(name) => (name, None),
            Selected::Resolve {
                variant: None,
                extras,
            } => return Self::resolve_default(flag, ResolutionReason::Default).with_extras(extras),
            // Variant keys are never empty: `resolve("")` names a missing
            // variant, whether or not the flag has a default variant.
            Selected::Resolve {
                variant: Some(name),
                ..
            } if name.is_empty() => {
                return Resolution::Error(ErrorCode::General, empty_variant_message(flag_key))
            }
            Selected::Resolve {
                variant: Some(name),
                extras,
            } => (name, extras),
        };

        // Check for empty variant name
        if variant_name.is_empty() {
            return match flag.default_variant.as_deref() {
                None | Some("") => Resolution::NoVariant { extras: None },
                Some(_) => Resolution::Error(ErrorCode::General, empty_variant_message(flag_key)),
            };
        }

        // Look up the variant value
        match flag.variants.get(&variant_name) {
            Some(value) => Resolution::Variant {
                reason: ResolutionReason::TargetingMatch,
                name: Cow::Owned(variant_name),
                value,
                extras,
            },
            None => Resolution::Error(ErrorCode::General, missing_variant_message(&variant_name)),
        }
    }

    /// The flag's default variant with `reason` (STATIC or DEFAULT), or no
    /// variant when the flag has none.
    fn resolve_default(flag: &FeatureFlag, reason: ResolutionReason) -> Resolution<'_> {
        match flag.default_variant.as_deref() {
            None | Some("") => Resolution::NoVariant { extras: None },
            Some(default_variant) => match flag.variants.get_key_value(default_variant) {
                Some((name, value)) => Resolution::Variant {
                    reason,
                    name: Cow::Borrowed(name),
                    value,
                    extras: None,
                },
                None => Resolution::Error(
                    ErrorCode::General,
                    format!(
                        "Default variant '{}' not found in flag variants",
                        default_variant
                    ),
                ),
            },
        }
    }

    /// The result of a flag without a default variant when no variant was
    /// selected: reason FALLBACK, no value (the caller's code default), no
    /// error, with the flag's metadata.
    fn no_variant(
        flag_set_metadata: &HashMap<String, JsonValue>,
        flag: &FeatureFlag,
    ) -> EvaluationResult {
        Self::with_lazy_metadata(
            flag_set_metadata,
            &flag.metadata,
            EvaluationResult::no_variant(),
        )
    }

    /// Evaluates the flag's targeting rule and reads the selected variant.
    ///
    /// A parsed (`serde_json`) context that the core enriches is measured
    /// while it is filtered ([`Self::view_eval_context`]). A pre-enriched
    /// context (it carries `$flagd`) comes from a host that filtered, enriched
    /// and measured it, as a WASM host does, and is not measured again. A
    /// context given as text was checked on its length when it was parsed.
    fn run_targeting(
        &self,
        flag: &FeatureFlag,
        flag_key: &str,
        context: Ctx<'_>,
        needs_enrichment: bool,
    ) -> Result<Selected, TargetingError> {
        let engine = self.logic.engine();
        // Fallback: compile at runtime (for flags created without pre-compilation)
        let compiled_now;
        let compiled: &Logic = match flag.compiled_targeting {
            Some(ref compiled) => compiled,
            None => {
                let targeting = flag.targeting.as_deref().map_or("{}", |t| t.get());
                compiled_now = engine.compile(targeting).map_err(|e| e.to_string())?;
                &compiled_now
            }
        };

        match context {
            Ctx::Json(context) => with_arena(|arena| {
                // Filter and enrich the context, or view it as it is.
                let data = if needs_enrichment {
                    let required_keys = self.required_context_keys.get(flag_key).map(|k| &**k);
                    let timestamp = crate::get_current_time() as i64;
                    Self::view_eval_context(flag_key, context, required_keys, timestamp, arena)
                        .map_err(TargetingError::InvalidContext)?
                } else {
                    // Not measured (the host did), but depth-limited:
                    // the view recurses.
                    let view =
                        view_json(context, arena, 1).map_err(TargetingError::InvalidContext)?;
                    &*arena.alloc(view)
                };
                let result = engine
                    .evaluate(compiled, data, arena)
                    .map_err(|e| e.to_string())?;
                Ok(selected_of(result))
            }),
            Ctx::Data(data, arena) => {
                let data = if needs_enrichment {
                    Self::enrich_data(flag_key, data, crate::get_current_time() as i64, arena)
                } else {
                    data
                };
                let result = engine
                    .evaluate(compiled, data, arena)
                    .map_err(|e| e.to_string())?;
                Ok(selected_of(result))
            }
        }
    }

    /// Applies the typed-evaluation coercion rule (ARCHITECTURE.md, "Coercion
    /// rule") to an evaluation result.
    ///
    /// Integers are converted losslessly or not at all: `2.0` becomes `2`;
    /// `1.5`, values outside the `i64` range and non-numbers are a
    /// `TYPE_MISMATCH`. A mismatch keeps the flag's metadata.
    fn apply_type_check(
        &self,
        mut result: EvaluationResult,
        expected: ExpectedType,
    ) -> EvaluationResult {
        // If there's already an error or special status, return it as-is
        if result.reason == ResolutionReason::Error
            || result.reason == ResolutionReason::Fallback
            || result.reason == ResolutionReason::Disabled
            // No variant, no value: the caller's code default applies.
            || result.variant.is_none()
        {
            return result;
        }

        let accepted = match expected {
            ExpectedType::Boolean => result.value.is_boolean(),
            ExpectedType::String => result.value.is_string(),
            ExpectedType::Integer => match crate::types::as_lossless_i64(&result.value) {
                Some(i) => {
                    result.value = JsonValue::Number(i.into());
                    true
                }
                None => false,
            },
            ExpectedType::Float => {
                // An integer becomes a float (above 2^53 precision follows IEEE double).
                if let Some(num) = result
                    .value
                    .as_f64()
                    .filter(|_| !result.value.is_f64())
                    .and_then(serde_json::Number::from_f64)
                {
                    result.value = JsonValue::Number(num);
                }
                result.value.is_number()
            }
            ExpectedType::Object => result.value.is_object(),
        };

        if accepted {
            result
        } else {
            Self::type_mismatch(result, expected)
        }
    }

    /// The `TYPE_MISMATCH` result for `result`: reason ERROR, no value, no
    /// variant, and still the flag's metadata.
    fn type_mismatch(result: EvaluationResult, expected: ExpectedType) -> EvaluationResult {
        let expected_name = match expected {
            ExpectedType::Boolean => "boolean",
            ExpectedType::String => "string",
            ExpectedType::Integer => "integer",
            ExpectedType::Float => "float",
            ExpectedType::Object => "object",
        };
        let message = if expected == ExpectedType::Integer && result.value.is_number() {
            format!(
                "Flag value has incorrect type. Expected integer, got {} (not an integer in the i64 range)",
                result.value
            )
        } else {
            format!(
                "Flag value has incorrect type. Expected {}, got {}",
                expected_name,
                Self::type_name(&result.value)
            )
        };
        EvaluationResult {
            flag_metadata: result.flag_metadata,
            ..EvaluationResult::error(ErrorCode::TypeMismatch, message)
        }
    }

    // =========================================================================
    // Helper methods
    // =========================================================================

    /// Pre-evaluates static and disabled flags that don't require targeting evaluation.
    ///
    /// These results can be cached by the host (e.g., Java) to skip the WASM boundary
    /// entirely for flags that always return the same result regardless of context.
    fn pre_evaluate_static_flags(
        &self,
        parsing_result: &ParsingResult,
    ) -> HashMap<String, EvaluationResult> {
        parsing_result
            .flags
            .iter()
            .filter_map(|(flag_key, flag)| {
                self.pre_evaluated(flag_key, flag, &parsing_result.flag_set_metadata)
                    .map(|result| (flag_key.clone(), result))
            })
            .collect()
    }

    /// The result of a disabled or static flag (no targeting rule), which the
    /// host caches; `None` for a flag with targeting.
    fn pre_evaluated(
        &self,
        flag_key: &str,
        flag: &FeatureFlag,
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) -> Option<EvaluationResult> {
        Self::is_pre_evaluated(flag).then(|| {
            // Never read: a disabled or static flag does not touch its context.
            let context = Value::Null;
            self.evaluate_flag_core(
                flag,
                flag_key,
                Ctx::Json(&context),
                false,
                flag_set_metadata,
            )
        })
    }

    /// Whether `flag` is answered by the host: disabled, or without targeting.
    fn is_pre_evaluated(flag: &FeatureFlag) -> bool {
        flag.state == "DISABLED" || !flag.has_targeting()
    }

    /// Detects which flags have changed between the current and new state.
    fn detect_changed_flags(&self, new_state: &ParsingResult) -> Vec<String> {
        let mut changed_keys = HashSet::new();

        match &self.state {
            None => {
                // No previous state, all flags are new
                for key in new_state.flags.keys() {
                    changed_keys.insert(key.clone());
                }
            }
            Some(old) => {
                // Check for added and mutated flags
                for (key, new_flag) in &new_state.flags {
                    match old.flags.get(key) {
                        None => {
                            changed_keys.insert(key.clone());
                        }
                        Some(old_flag) => {
                            if new_flag.is_different_from(old_flag) {
                                changed_keys.insert(key.clone());
                            }
                        }
                    }
                }

                // Check for removed flags
                for key in old.flags.keys() {
                    if !new_state.flags.contains_key(key) {
                        changed_keys.insert(key.clone());
                    }
                }
            }
        }

        let mut result: Vec<String> = changed_keys.into_iter().collect();
        result.sort();
        result
    }

    /// Views the context a targeting rule is evaluated against in `arena`,
    /// without cloning it: keys and strings are borrowed from `context`.
    ///
    /// With `required_keys`, only those keys are taken from the caller's
    /// context; without, the whole context is used (but a caller's `$flagd`).
    /// A non-object context counts as empty. The standard flagd fields are
    /// then added: `$flagd.flagKey` and `$flagd.timestamp`, at the key's
    /// sorted position, so the rule sees the keys in the same order as in the
    /// (sorted) `serde_json` map. An absent `targetingKey` stays absent (as
    /// in flagd and the other providers).
    ///
    /// This mirrors the filtering the WASM wrappers do on the host side, and
    /// like the WASM exports it measures what a host would send: the filtered
    /// context, before `$flagd` is added. The size is summed while filtering
    /// (see [`ContextSize`]), so a typical context costs no extra walk. Over
    /// [`MAX_CONTEXT_BYTES`](crate::limits::MAX_CONTEXT_BYTES) or nested deeper
    /// than [`MAX_JSON_DEPTH`](crate::limits::MAX_JSON_DEPTH), the error message
    /// is returned (INVALID_CONTEXT).
    fn view_eval_context<'a>(
        flag_key: &str,
        context: &'a Value,
        required_keys: Option<&[String]>,
        timestamp: i64,
        arena: &'a Bump,
    ) -> Result<&'a DataValue<'a>, String> {
        let obj = match context {
            Value::Object(obj) => Some(obj),
            _ => None,
        };
        let capacity = match (obj, required_keys) {
            (Some(obj), Some(keys)) => keys.len().min(obj.len()) + 1,
            (Some(obj), None) => obj.len() + 1,
            (None, _) => 1,
        };
        let mut entries = BumpVec::with_capacity_in(capacity, arena);
        let flagd = Self::flagd_entry(flag_key, timestamp, arena);
        let mut flagd_placed = false;
        // Measured (and so depth-checked) before it is viewed: the view's own
        // depth check never fails here.
        let mut push = |key: &'a str, value: &'a Value| -> Result<(), String> {
            if !flagd_placed && key > "$flagd" {
                entries.push(flagd);
                flagd_placed = true;
            }
            entries.push((key, view_json(value, arena, 2)?));
            Ok(())
        };
        match (obj, required_keys) {
            (Some(obj), Some(keys)) => {
                // Search from the smaller side (#343), or walk both when
                // they are of similar size (#357).
                let walk = KeptWalk::for_sizes(obj.len(), keys.len());
                let kept = Self::kept_entries(obj, keys, walk, arena);
                let kept = || kept.iter().copied();
                // Measured before it is viewed: nesting over the limit is
                // rejected before anything walks it.
                let mut size = ContextSize::new();
                for (key, value) in kept() {
                    size.add_entry(key, value);
                }
                size.finish_entries(kept)?;
                for (key, value) in kept() {
                    push(key, value)?;
                }
            }
            (Some(obj), None) => {
                ContextSize::check_map(obj)?;
                for (key, value) in obj {
                    // The evaluator's own `$flagd` replaces the caller's.
                    if key != "$flagd" {
                        push(key, value)?;
                    }
                }
            }
            (None, _) => {}
        }
        if !flagd_placed {
            entries.push(flagd);
        }
        Ok(arena.alloc(DataValue::Object(entries.into_bump_slice())))
    }

    /// The entries of `obj` whose key is in `keys` (sorted), in the map's
    /// (sorted) order, by the walk `walk` (see [`KeptWalk`]). Every walk
    /// gives the same entries in the same order, as both sides are sorted
    /// (the map is a `BTreeMap`: serde_json's `preserve_order` is off, which
    /// `serde_json_map_iterates_sorted` guards).
    fn kept_entries<'a>(
        obj: &'a serde_json::Map<String, Value>,
        keys: &[String],
        walk: KeptWalk,
        arena: &'a Bump,
    ) -> BumpVec<'a, (&'a str, &'a Value)> {
        let mut kept = BumpVec::with_capacity_in(keys.len().min(obj.len()), arena);
        match walk {
            KeptWalk::Context => kept.extend(
                obj.iter()
                    .filter(|(key, _)| {
                        keys.binary_search_by(|k| k.as_str().cmp(key.as_str()))
                            .is_ok()
                    })
                    .map(|(key, value)| (key.as_str(), value)),
            ),
            KeptWalk::Keys => kept.extend(
                keys.iter()
                    .filter_map(|key| obj.get_key_value(key.as_str()))
                    .map(|(key, value)| (key.as_str(), value)),
            ),
            KeptWalk::Merge => {
                let mut keys = keys.iter().map(String::as_str).peekable();
                for (key, value) in obj {
                    while keys.next_if(|k| *k < key.as_str()).is_some() {}
                    match keys.peek() {
                        Some(k) if *k == key.as_str() => kept.push((key.as_str(), value)),
                        Some(_) => {}
                        None => break,
                    }
                }
            }
        }
        kept
    }

    /// The `$flagd` entry the core adds to a context: `flagKey` and `timestamp`.
    fn flagd_entry<'a>(
        flag_key: &str,
        timestamp: i64,
        arena: &'a Bump,
    ) -> (&'a str, DataValue<'a>) {
        let flagd = arena.object(&[
            ("flagKey", DataValue::String(arena.alloc_str(flag_key))),
            ("timestamp", DataValue::from_i64(timestamp)),
        ]);
        ("$flagd", *flagd)
    }

    /// [`Self::view_eval_context`] (unfiltered) for an arena context: a new top-level object
    /// with every input entry except `$flagd`, and `$flagd` before the first
    /// key that sorts after it. A non-object context becomes an object holding
    /// only `$flagd`.
    ///
    /// `$flagd` goes at its sorted position, like in `view_eval_context` (#357):
    /// a sorted wide context (a filtered one, or a batch's after
    /// [`sort_wide_object`]) stays sorted, so datalogic's ordered probe finds
    /// `$flagd.*` (`fractional` reads `$flagd.flagKey`) instead of scanning.
    /// In an unsorted context the position does not matter.
    fn enrich_data<'a>(
        flag_key: &str,
        context: &'a DataValue<'a>,
        timestamp: i64,
        arena: &'a Bump,
    ) -> &'a DataValue<'a> {
        let entries = context.as_object().unwrap_or(&[]);
        let mut out = BumpVec::with_capacity_in(entries.len() + 1, arena);
        let mut flagd = Some(Self::flagd_entry(flag_key, timestamp, arena));
        for &(key, value) in entries {
            if key == "$flagd" {
                continue;
            }
            // `key > "$flagd"`, deciding on the first byte when it can: most
            // keys start with a letter, past `$`.
            if flagd.is_some()
                && key
                    .as_bytes()
                    .first()
                    .is_some_and(|&b| b > b'$' || (b == b'$' && key > "$flagd"))
            {
                out.extend(flagd.take());
            }
            out.push((key, value));
        }
        if let Some(entry) = flagd {
            out.push(entry);
        }
        arena.alloc(DataValue::Object(out.into_bump_slice()))
    }

    /// Merges flag-set metadata with flag-level metadata.
    pub(crate) fn merge_metadata(
        flag_set_metadata: &HashMap<String, JsonValue>,
        flag_metadata: &HashMap<String, JsonValue>,
    ) -> Option<HashMap<String, JsonValue>> {
        // Filter out internal fields (those starting with $) from flag-set metadata
        let filtered_flag_set: HashMap<String, JsonValue> = flag_set_metadata
            .iter()
            .filter(|(key, _)| !key.starts_with('$'))
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();

        // If both are empty after filtering, return None
        if filtered_flag_set.is_empty() && flag_metadata.is_empty() {
            return None;
        }

        // Start with filtered flag-set metadata as the base
        let mut merged = filtered_flag_set;

        // Override with flag-level metadata (flag metadata takes priority)
        for (key, value) in flag_metadata {
            merged.insert(key.clone(), value.clone());
        }

        Some(merged)
    }

    /// Merges only flag-set metadata (no flag-level metadata).
    /// Used in flag-not-found paths to avoid creating an empty HashMap.
    fn merge_metadata_flag_set_only(
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) -> Option<HashMap<String, JsonValue>> {
        let filtered: HashMap<String, JsonValue> = flag_set_metadata
            .iter()
            .filter(|(key, _)| !key.starts_with('$'))
            .map(|(k, v)| (k.clone(), v.clone()))
            .collect();
        if filtered.is_empty() {
            None
        } else {
            Some(filtered)
        }
    }

    /// Lazy metadata attachment - only merges metadata if there's actually metadata to merge.
    /// This avoids the cost of creating HashMaps when both sources are empty.
    fn with_lazy_metadata(
        flag_set_metadata: &HashMap<String, JsonValue>,
        flag_metadata: &HashMap<String, JsonValue>,
        result: EvaluationResult,
    ) -> EvaluationResult {
        // Fast path: if both are empty, skip merging entirely
        if flag_set_metadata.is_empty() && flag_metadata.is_empty() {
            return result;
        }

        // Only merge if there's actual metadata
        match Self::merge_metadata(flag_set_metadata, flag_metadata) {
            Some(metadata) => result.with_metadata(metadata),
            None => result,
        }
    }

    /// Evaluates a flag by its numeric index (from `flag_indices` in `UpdateStateResponse`).
    ///
    /// This is a fast path that avoids flag key string handling by using O(1) Vec lookup.
    /// The context is expected to be pre-enriched with `$flagd.*` by the host.
    /// A pre-enriched context is not measured against the context limits: the host measured
    /// it while filtering, as a WASM host does (see [`ContextSize`]).
    pub fn evaluate_flag_by_index(&self, index: u32, context: &Value) -> EvaluationResult {
        let flag_key = match self.flag_index_map.get(index as usize) {
            Some(key) => key.as_str(),
            None => {
                return EvaluationResult::error(
                    ErrorCode::FlagNotFound,
                    format!("No flag at index {}", index),
                );
            }
        };

        self.evaluate_flag_pre_enriched(flag_key, context)
    }

    /// Evaluates a flag with a pre-enriched context (skips enrichment if `$flagd` is present).
    ///
    /// The host is expected to have added `$flagd.flagKey`, `$flagd.timestamp`,
    /// and to have filtered the context to the flag's required keys, and to have measured it
    /// against the context limits with [`ContextSize`] (as a WASM host does), so it is not
    /// measured again; its nesting is still limited to
    /// [`MAX_JSON_DEPTH`](crate::limits::MAX_JSON_DEPTH) (INVALID_CONTEXT). A context
    /// without `$flagd` is filtered, measured and enriched like in
    /// [`evaluate_flag`](Self::evaluate_flag).
    pub fn evaluate_flag_pre_enriched(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        // If context already has $flagd, skip enrichment
        let is_pre_enriched = context
            .as_object()
            .map(|o| o.contains_key("$flagd"))
            .unwrap_or(false);

        let needs_enrichment = !is_pre_enriched;
        self.evaluate_with_type_check(flag_key, context, None, needs_enrichment)
    }

    /// [`Self::evaluate_flag_by_index`] for a context given as JSON text: the
    /// context is parsed straight into the evaluation arena (no
    /// `serde_json::Value`), and enriched there unless it carries `$flagd`.
    pub fn evaluate_flag_by_index_str(&self, index: u32, context: &str) -> EvaluationResult {
        let flag_key = match self.flag_index_map.get(index as usize) {
            Some(key) => key.as_str(),
            None => {
                return EvaluationResult::error(
                    ErrorCode::FlagNotFound,
                    format!("No flag at index {}", index),
                );
            }
        };
        self.evaluate_flag_str(flag_key, context, false)
    }

    /// Evaluates a flag against a context given as JSON text (empty text is
    /// no context). With `always_enrich` the context is always enriched with
    /// `$flagd` (like [`Self::evaluate_flag`]); otherwise
    /// only when it has no `$flagd` (like [`Self::evaluate_flag_pre_enriched`]).
    ///
    /// The text stands for what a host sends, already filtered: its length is
    /// checked against [`MAX_CONTEXT_BYTES`](crate::limits::MAX_CONTEXT_BYTES)
    /// as given (INVALID_CONTEXT), before parsing. Unlike
    /// [`Self::evaluate_flag`], keys the rule does not read are not dropped first.
    pub fn evaluate_flag_str(
        &self,
        flag_key: &str,
        context: &str,
        always_enrich: bool,
    ) -> EvaluationResult {
        with_arena(|arena| {
            let (data, needs_enrichment) = match parse_context(context, always_enrich, arena) {
                Ok(parsed) => parsed,
                Err(e) => return e,
            };
            self.evaluate_ctx(flag_key, Ctx::Data(data, arena), None, needs_enrichment)
        })
    }

    /// [`Self::evaluate_flag_by_index_str`] as a binary result (see
    /// [`crate::binary_result`]): the same evaluation, packed into a `u32`
    /// (plus the error message, if any) instead of an [`EvaluationResult`].
    /// No value or metadata is cloned.
    ///
    /// The context is always enriched here: `$flagd.flagKey` from the flag,
    /// `$flagd.timestamp` = `timestamp` (Unix seconds, given by the caller,
    /// so the WASM module needs no clock import), a `$flagd` of the caller
    /// replaced; no default `targetingKey` is added. Hosts send the
    /// context without `$flagd`.
    ///
    /// A host rebuilds the result from the code and [`Self::variant_table`].
    pub fn evaluate_flag_by_index_bin(
        &self,
        index: u32,
        context: &str,
        timestamp: i64,
    ) -> BinaryResult {
        let mut message = String::new();
        let code = self.evaluate_by_index_into(index, context, timestamp, &mut message);
        BinaryResult {
            code,
            message: (code & binary_result::HAS_MESSAGE != 0).then_some(message),
        }
    }

    /// [`Self::evaluate_flag_by_index_bin`] writing the message, if any, into
    /// `message` (appended): the WASM export keeps it in a reused buffer.
    pub(crate) fn evaluate_by_index_into(
        &self,
        index: u32,
        context: &str,
        timestamp: i64,
        message: &mut String,
    ) -> u32 {
        // The same checks in the same order as `evaluate_flag_by_index_str`.
        let Some(plan) = self.binary_plans.get(index as usize) else {
            return emit_error(
                &ResolutionReason::Error,
                &ErrorCode::FlagNotFound,
                format_args!("No flag at index {}", index),
                message,
            );
        };
        self.evaluate_plan_into(plan, context, timestamp, message)
    }

    /// Evaluates a [`BinaryPlan`] against a context given as JSON text,
    /// always enriched (see [`Self::evaluate_flag_by_index_bin`]): the code,
    /// and the message, if any, appended to `message`.
    pub(crate) fn evaluate_plan_into(
        &self,
        plan: &BinaryPlan,
        context: &str,
        timestamp: i64,
        message: &mut String,
    ) -> u32 {
        with_arena(|arena| {
            let data = match parse_context(context, true, arena) {
                Ok((data, _)) => data,
                Err(e) => return emit(&BinaryResult::from_variantless(e), message),
            };
            self.evaluate_parsed_plan_into(plan, data, timestamp, arena, message)
        })
    }

    /// Evaluates a batch of `n` binary plans against one context given as
    /// JSON text: the context is parsed once (into its own arena), and each
    /// plan evaluated against it as [`Self::evaluate_plan_into`] would (the
    /// evaluation arena reset per plan). `lookup(i, message)` gives item
    /// `i`'s plan, or its code (with any message written to `message`) when
    /// there is none.
    ///
    /// Writes the batch output to `out` (cleared first): a little-endian u32
    /// status ([`binary_result::BATCH_OK`], or
    /// [`binary_result::BATCH_CONTEXT_REJECTED`] when the context could not
    /// be read or parsed), `n` little-endian u32 codes, then, for each code
    /// with `HAS_MESSAGE` in item order, its message as a little-endian u32
    /// byte length and the UTF-8 bytes.
    ///
    /// `context` is the context text, or the error reading it gave (size,
    /// UTF-8). A rejected context gives each item what its single
    /// evaluation gives, in the same order of checks: an error reading it
    /// reaches every item (read before the lookup), an error parsing it
    /// only the items that have a plan (an item without one gets its own
    /// code: the lookup comes first). A host that filters contexts per flag
    /// retries a rejected batch per flag instead (a key no rule reads may be
    /// what the core rejected).
    #[allow(clippy::result_large_err)]
    pub(crate) fn evaluate_batch_into<'p>(
        &self,
        n: usize,
        mut lookup: impl FnMut(usize, &mut String) -> Result<&'p BinaryPlan, u32>,
        context: Result<&str, EvaluationResult>,
        timestamp: i64,
        out: &mut Vec<u8>,
    ) {
        out.clear();
        out.resize(4 + 4 * n, 0);
        let mut message = String::new();
        with_context_arena(|ctx_arena| {
            let unread = context.is_err();
            let mut data = context
                .and_then(|text| parse_context(text, true, ctx_arena))
                .map(|(data, _)| data)
                .map_err(BinaryResult::from_variantless);
            // The context is sent in full and in the host's order. Sorted
            // (#357) once the batch's rules read enough of it to pay for the
            // sort: from then on, every plan probes instead of scanning.
            let mut reads = 0u32;
            let status = if data.is_ok() {
                binary_result::BATCH_OK
            } else {
                binary_result::BATCH_CONTEXT_REJECTED
            };
            out[..4].copy_from_slice(&status.to_le_bytes());
            for i in 0..n {
                message.clear();
                let item = match &data {
                    Err(e) if unread => Err(emit(e, &mut message)),
                    _ => lookup(i, &mut message),
                };
                let code = match item {
                    Err(code) => code,
                    Ok(plan) => match &mut data {
                        Err(e) => emit(e, &mut message),
                        Ok(data) => with_arena(|arena| {
                            if reads < BATCH_SORT_MIN_READS && is_wide_object(data) {
                                reads = reads.saturating_add(plan.reads());
                                if reads >= BATCH_SORT_MIN_READS {
                                    *data = sort_wide_object(data, ctx_arena);
                                }
                            }
                            self.evaluate_parsed_plan_into(
                                plan,
                                data,
                                timestamp,
                                arena,
                                &mut message,
                            )
                        }),
                    },
                };
                out[4 + 4 * i..8 + 4 * i].copy_from_slice(&code.to_le_bytes());
                if code & binary_result::HAS_MESSAGE != 0 {
                    out.extend_from_slice(&(message.len() as u32).to_le_bytes());
                    out.extend_from_slice(message.as_bytes());
                }
            }
        });
    }

    /// Batch form of [`Self::evaluate_flag_by_index_bin`]: the flags at
    /// `indices`, against one context, with the results in order (an index
    /// without a flag gives the same error as a single evaluation).
    pub fn evaluate_by_index_batch_bin(
        &self,
        indices: &[u32],
        context: &str,
        timestamp: i64,
    ) -> Vec<BinaryResult> {
        let mut out = Vec::new();
        self.evaluate_by_index_batch_into(indices, Ok(context), timestamp, &mut out);
        binary_result::decode_batch(&out, indices.len())
    }

    /// [`Self::evaluate_by_index_batch_bin`] writing the batch output (see
    /// [`Self::evaluate_batch_into`]) to `out`.
    pub(crate) fn evaluate_by_index_batch_into(
        &self,
        indices: &[u32],
        context: Result<&str, EvaluationResult>,
        timestamp: i64,
        out: &mut Vec<u8>,
    ) {
        self.evaluate_batch_into(
            indices.len(),
            |i, message| {
                self.binary_plans.get(indices[i] as usize).ok_or_else(|| {
                    emit_error(
                        &ResolutionReason::Error,
                        &ErrorCode::FlagNotFound,
                        format_args!("No flag at index {}", indices[i]),
                        message,
                    )
                })
            },
            context,
            timestamp,
            out,
        );
    }

    /// Evaluates a binary plan against a parsed context (in `arena` or one
    /// that outlives it), always enriched: the code, and the message, if
    /// any, appended to `message`.
    fn evaluate_parsed_plan_into<'a>(
        &self,
        plan: &BinaryPlan,
        data: &'a DataValue<'a>,
        timestamp: i64,
        arena: &'a Bump,
        message: &mut String,
    ) -> u32 {
        let (logic, on_null, on_empty) = match &plan.rule {
            PlanRule::Fixed(result) => return emit(result, message),
            PlanRule::Targeting {
                logic,
                on_null,
                on_empty,
                ..
            } => (logic, on_null, on_empty),
        };
        let data = Self::enrich_data(&plan.key, data, timestamp, arena);
        let selected = match self.logic.engine().evaluate(logic, data, arena) {
            Ok(selected) => selected,
            Err(e) => {
                return emit_error(
                    &ResolutionReason::Error,
                    &ErrorCode::ParseError,
                    format_args!("Evaluation error: {}", e),
                    message,
                )
            }
        };
        // The selected variant name, as `selected_of` reads it, without
        // copying a string result.
        let owned;
        let name: &str = match selected {
            DataValue::Null => return emit(on_null, message),
            DataValue::String(s) => s,
            other => match resolve_payload(other) {
                Some(payload) => return Self::emit_resolve(plan, on_null, payload, message),
                None => {
                    owned = other.to_string();
                    owned.trim_matches('"')
                }
            },
        };
        if name.is_empty() {
            return emit(on_empty, message);
        }
        Self::emit_variant(plan, name, message)
    }

    /// The code of a targeting result naming the variant `name` (not empty).
    fn emit_variant(plan: &BinaryPlan, name: &str, message: &mut String) -> u32 {
        match binary_result::variant_index(&plan.variant_names, name) {
            Some(i) if (i as u32) < binary_result::NO_VARIANT => {
                (i as u32)
                    | (binary_result::reason_code(&ResolutionReason::TargetingMatch)
                        << binary_result::REASON_SHIFT)
            }
            Some(_) => emit_error(
                &ResolutionReason::Error,
                &ErrorCode::General,
                format_args!(
                    "Variant '{}' of flag '{}' has no binary result index",
                    name, plan.key
                ),
                message,
            ),
            None => emit_error(
                &ResolutionReason::Error,
                &ErrorCode::General,
                format_args!("{}", missing_variant_message(name)),
                message,
            ),
        }
    }

    /// The code of a `resolve` targeting result: the code of the equivalent
    /// plain result and, when it has no error and the rule gave a reason or
    /// metadata, the extras in `message` (see [`crate::binary_result`]).
    fn emit_resolve(
        plan: &BinaryPlan,
        on_null: &BinaryResult,
        payload: ResolvePayload<'_>,
        message: &mut String,
    ) -> u32 {
        let code = match payload.variant {
            None => emit(on_null, message),
            Some("") => {
                return emit_error(
                    &ResolutionReason::Error,
                    &ErrorCode::General,
                    format_args!("{}", empty_variant_message(&plan.key)),
                    message,
                )
            }
            Some(name) => Self::emit_variant(plan, name, message),
        };
        let error = (code >> binary_result::ERROR_SHIFT) & binary_result::FIELD_MASK;
        if error != 0 || !payload.has_extras() {
            return code;
        }
        payload.write_extras(message);
        code | binary_result::HAS_MESSAGE
    }

    /// The variant table of the current configuration: one entry per flag
    /// index, with the flag's variants sorted by name (the variant index of a
    /// binary result) and the metadata of its results without an error.
    /// Empty without a configuration.
    pub fn variant_table(&self) -> Vec<VariantTableEntry<'_>> {
        self.variant_table_entries().collect()
    }

    /// The entries of [`Self::variant_table`], in flag index order.
    fn variant_table_entries(&self) -> impl Iterator<Item = VariantTableEntry<'_>> {
        let state = self.state.as_ref();
        self.flag_index_map
            .iter()
            .zip(&self.binary_plans)
            .filter_map(move |(key, plan)| {
                let state = state?;
                let names = &plan.variant_names;
                let flag = &state.flags[key];
                Some(VariantTableEntry {
                    key,
                    variants: names
                        .iter()
                        .map(|name| (name.as_str(), &flag.variants[name]))
                        .collect(),
                    flag_metadata: Self::merge_metadata(&state.flag_set_metadata, &flag.metadata),
                })
            })
    }

    /// The top-level context keys each targeting rule reads, sorted, by flag
    /// key. A flag without a compiled rule, or whose rule reads the whole
    /// context (e.g. `{"var": ""}`), has no entry: it needs the full context.
    /// Flags whose rules read the same keys share one list ([`KeyLists`]).
    fn required_context_keys_of(parsing_result: &ParsingResult) -> HashMap<String, Arc<[String]>> {
        let mut lists = KeyLists::default();
        parsing_result
            .flags
            .iter()
            .filter_map(|(flag_key, flag)| {
                let (_, keys) = lists.of(flag.compiled_targeting.as_ref()?)?;
                Some((flag_key.clone(), Arc::clone(keys)))
            })
            .collect()
    }

    /// Helper function to get a human-readable type name from a JSON value.
    fn type_name(value: &JsonValue) -> &'static str {
        match value {
            JsonValue::Null => "null",
            JsonValue::Bool(_) => "boolean",
            JsonValue::Number(n) => {
                if n.is_i64() || n.is_u64() {
                    "integer"
                } else {
                    "float"
                }
            }
            JsonValue::String(_) => "string",
            JsonValue::Array(_) => "array",
            JsonValue::Object(_) => "object",
        }
    }
}

impl Default for FlagEvaluator {
    fn default() -> Self {
        Self::new(ValidationMode::Strict)
    }
}

/// The retained bytes of a loaded configuration by component (#309), as
/// `(component, bytes)`: each component is built on its own and measured as
/// the change in live bytes, less the `Vec` that holds the copies. Needs the
/// `alloc-stats` counting allocator.
///
/// - `evaluator`: what a `FlagEvaluator` keeps after `update_state` (the
///   compiled schema and the engine are warmed up first, so not counted);
/// - `parsing_result`: the parsed flags (compiled rules included);
/// - `logic`, `targeting_text`, `variants`, `metadata`, `key_copy`: one copy
///   of each per flag;
/// - `binary_plans`: the plans, sharing the parsed rules;
/// - `required_context_keys`: the evaluator's map.
#[cfg(feature = "alloc-stats")]
pub fn footprint_breakdown(config: &str) -> Vec<(&'static str, usize)> {
    use crate::alloc_stats::live;
    use std::mem::size_of;

    fn measure<T>(f: impl FnOnce() -> Vec<T>) -> (usize, Vec<T>) {
        let before = live();
        let v = f();
        let bytes = live()
            .saturating_sub(before)
            .saturating_sub(v.capacity() * size_of::<T>());
        (bytes, v)
    }

    let mut out = Vec::new();
    // Warm up: the engine, the compiled schema and the arenas.
    let mut warm = FlagEvaluator::new(ValidationMode::Permissive);
    warm.update_state(r#"{"flags":{"w":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true},"targeting":{"==":[1,1]}}}}"#);
    let engine = warm.logic();

    let before = live();
    let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
    let response = ev.update_state(config);
    drop(response);
    out.push(("evaluator", live().saturating_sub(before)));
    drop(ev);

    let before = live();
    let Ok(parsed) = ParsingResult::parse(config) else {
        return out;
    };
    out.push(("parsing_result", live().saturating_sub(before)));
    out.push(("flags", parsed.flags.len()));
    out.push((
        "rules",
        parsed
            .flags
            .values()
            .filter(|f| f.compiled_targeting.is_some())
            .count(),
    ));

    let flags: Vec<(&String, &FeatureFlag)> = parsed.flags.iter().collect();
    let (b, logic) = measure(|| {
        flags
            .iter()
            .filter_map(|(_, f)| f.targeting.as_ref())
            .filter_map(|t| engine.compile_arc(t.get()).ok())
            .collect()
    });
    out.push(("logic", b));
    drop(logic);
    let (b, v) = measure(|| {
        flags
            .iter()
            .filter_map(|(_, f)| f.targeting.clone())
            .collect()
    });
    out.push(("targeting_text", b));
    drop(v);
    let (b, v) = measure(|| flags.iter().map(|(_, f)| f.variants.clone()).collect());
    out.push(("variants", b));
    drop(v);
    let (b, v) = measure(|| flags.iter().map(|(_, f)| f.metadata.clone()).collect());
    out.push(("metadata", b));
    drop(v);
    let (b, v) = measure(|| flags.iter().map(|(k, _)| (*k).clone()).collect());
    out.push(("key_copy", b));
    drop(v);
    let (b, v) = measure(|| {
        flags
            .iter()
            .map(|(k, f)| BinaryPlan::new(engine, f, k))
            .collect()
    });
    out.push(("binary_plans", b));
    drop(v);

    let before = live();
    let required = FlagEvaluator::required_context_keys_of(&parsed);
    out.push(("required_context_keys", live().saturating_sub(before)));
    drop(required);
    out
}

/// Why a targeting rule could not be evaluated.
enum TargetingError {
    /// The rule failed (PARSE_ERROR).
    Rule(String),
    /// The context is over the size or depth limit (INVALID_CONTEXT).
    InvalidContext(String),
}

impl From<String> for TargetingError {
    fn from(message: String) -> Self {
        TargetingError::Rule(message)
    }
}

/// Expected type for type-checked evaluation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ExpectedType {
    Boolean,
    String,
    Integer,
    Float,
    Object,
}

/// The flag's variant names, sorted (byte-wise over UTF-8).
pub(crate) fn sorted_variant_names(flag: &FeatureFlag) -> Box<[String]> {
    let mut names: Vec<String> = flag.variants.keys().cloned().collect();
    names.sort_unstable();
    names.into_boxed_slice()
}

/// Views a `serde_json` value as an arena value: strings and object keys are
/// borrowed from `value`, only the array and object spines are built in
/// `arena`. Numbers convert as datalogic converts a `serde_json` input.
///
/// `depth` is the nesting level of `value`, counted as [`ContextSize`]
/// counts it (the context itself is level 1): a container deeper than
/// [`MAX_JSON_DEPTH`](crate::limits::MAX_JSON_DEPTH) is the INVALID_CONTEXT
/// error message, so the recursion is bounded even for a context that was
/// not measured (a pre-enriched one).
fn view_json<'a>(value: &'a Value, arena: &'a Bump, depth: usize) -> Result<DataValue<'a>, String> {
    let deeper = |depth: usize| {
        if depth > crate::limits::MAX_JSON_DEPTH {
            Err(crate::limits::too_deep_message())
        } else {
            Ok(depth + 1)
        }
    };
    Ok(match value {
        Value::String(s) => DataValue::String(s),
        Value::Array(items) => {
            let inner = deeper(depth)?;
            let mut out = BumpVec::with_capacity_in(items.len(), arena);
            for item in items {
                out.push(view_json(item, arena, inner)?);
            }
            DataValue::Array(out.into_bump_slice())
        }
        Value::Object(map) => {
            let inner = deeper(depth)?;
            let mut out = BumpVec::with_capacity_in(map.len(), arena);
            for (key, item) in map {
                out.push((key.as_str(), view_json(item, arena, inner)?));
            }
            DataValue::Object(out.into_bump_slice())
        }
        scalar => DataValue::from_serde_value_in(scalar, arena),
    })
}

/// How [`FlagEvaluator::kept_entries`] finds the context entries a flag
/// reads: both the context map and the required keys are sorted.
#[derive(Clone, Copy, Debug, PartialEq)]
enum KeptWalk {
    /// Walk the context, binary-searching the keys (#343): a rule may read
    /// thousands of keys of a context that has two.
    Context,
    /// Look each key up in the context map.
    Keys,
    /// Walk both sorted sides together (#357): O(context + keys), for sides
    /// of similar size, where either lookup walk costs a search per entry.
    Merge,
}

impl KeptWalk {
    /// The cheapest walk for a context of `context` entries and `keys`
    /// required keys: a search per entry of the smaller side (about
    /// log2 of the larger side's compares each), or one step per entry of
    /// both.
    fn for_sizes(context: usize, keys: usize) -> Self {
        let (small, large) = (context.min(keys), context.max(keys));
        let log2 = (usize::BITS - large.leading_zeros()) as usize;
        if small.saturating_mul(log2) > context + keys {
            KeptWalk::Merge
        } else if context < keys {
            KeptWalk::Context
        } else {
            KeptWalk::Keys
        }
    }
}

/// The fewest pairs at which a batch's context object is sorted by key
/// ([`sort_wide_object`]). datalogic-rs looks keys up in objects of this many
/// pairs or more with an ordered probe first (its `ORDERED_PROBE_MIN_PAIRS`,
/// not exported): a binary search, trusted only when it lands on the key, else
/// a linear scan. Smaller objects are always scanned, so their order does not
/// matter.
const WIDE_CONTEXT_PAIRS: usize = 32;

/// The fewest context paths a batch's rules read, together, before the batch
/// sorts a wide context ([`sort_wide_object`]). Measured at 1,000 keys
/// (#357), a sort costs about what 70 reads of an unsorted context scan, and
/// both grow linearly with the context: a batch of a few cheap flags is
/// faster unsorted, one whose rules read many keys much faster sorted.
const BATCH_SORT_MIN_READS: u32 = 64;

/// `value` with its pairs sorted by key bytes when it is an object of
/// [`WIDE_CONTEXT_PAIRS`] or more pairs that is not already sorted (#357).
///
/// The text parser keeps document order. On an unsorted wide object
/// datalogic's ordered probe misses and every `var` scans the whole object:
/// O(reads × keys). Sorted, each read that hits is O(log keys). A sorted
/// object costs one compare per pair and no copy.
///
/// Used for a batch's context: the host sends it in full and in its map's
/// order (insertion order for JS, .NET and Python, any order for Java), and
/// every flag of the batch reads it, so one sort pays for many reads (from
/// [`BATCH_SORT_MIN_READS`] on). A
/// single evaluation's context is not sorted: a filtered one comes sorted
/// already (hosts write the sorted required keys), and an unfiltered rule
/// (computed paths, custom operators) usually reads a few keys, which scan
/// faster than a sort.
///
/// The sort is stable: a repeated key keeps its pairs in document order, and
/// the probe lands on the first of a run, so a lookup still finds the first
/// occurrence, as the linear scan does. Only the top level is sorted: that is
/// where the rules' `var` paths start.
fn sort_wide_object<'a>(value: &'a DataValue<'a>, arena: &'a Bump) -> &'a DataValue<'a> {
    match value {
        DataValue::Object(pairs)
            if pairs.len() >= WIDE_CONTEXT_PAIRS
                && !pairs.is_sorted_by(|a, b| a.0.as_bytes() <= b.0.as_bytes()) =>
        {
            arena.alloc(DataValue::Object(sorted_pairs(pairs, arena)))
        }
        _ => value,
    }
}

/// Whether `value` is an object of [`WIDE_CONTEXT_PAIRS`] or more pairs.
fn is_wide_object(value: &DataValue<'_>) -> bool {
    value
        .as_object()
        .is_some_and(|pairs| pairs.len() >= WIDE_CONTEXT_PAIRS)
}

/// `pairs` stably sorted by key bytes, in `arena`.
///
/// Sorted by a radix-like key: the 8 bytes after the prefix every key
/// shares (`user.`, `CellValue-`), big-endian, as a `u64`. That orders most
/// pairs in one integer compare, and only keys with the same 8 bytes compare
/// their bytes. The pair's position breaks ties, which keeps the sort stable.
fn sorted_pairs<'a>(
    pairs: &[(&'a str, DataValue<'a>)],
    arena: &'a Bump,
) -> &'a [(&'a str, DataValue<'a>)] {
    let first = pairs[0].0.as_bytes();
    let shared = pairs[1..].iter().fold(first.len(), |n, (key, _)| {
        n.min(
            first
                .iter()
                .zip(key.as_bytes())
                .take_while(|(a, b)| a == b)
                .count(),
        )
    });
    let radix = |key: &str| {
        let mut bytes = [0u8; 8];
        let tail = &key.as_bytes()[shared..];
        let n = tail.len().min(8);
        bytes[..n].copy_from_slice(&tail[..n]);
        u64::from_be_bytes(bytes)
    };
    // A context is at most MAX_CONTEXT_BYTES (`check_context_size`), so its
    // pair count fits a u32 with room to spare.
    debug_assert!(u32::try_from(pairs.len()).is_ok());
    let mut order = BumpVec::with_capacity_in(pairs.len(), arena);
    order.extend(
        pairs
            .iter()
            .enumerate()
            .map(|(i, (key, _))| (radix(key), i as u32)),
    );
    order.sort_unstable_by(|a, b| {
        a.0.cmp(&b.0)
            .then_with(|| {
                let (x, y) = (pairs[a.1 as usize].0, pairs[b.1 as usize].0);
                x.as_bytes().cmp(y.as_bytes())
            })
            .then(a.1.cmp(&b.1))
    });
    arena.alloc_slice_fill_iter(order.iter().map(|&(_, i)| pairs[i as usize]))
}

/// Parses an evaluation context given as JSON text (empty text is no context)
/// into the arena, and tells whether it needs enrichment: always with
/// `always_enrich`, otherwise only when it has no `$flagd`.
#[allow(clippy::result_large_err)]
fn parse_context<'a>(
    context: &'a str,
    always_enrich: bool,
    arena: &'a Bump,
) -> Result<(&'a DataValue<'a>, bool), EvaluationResult> {
    if let Err(e) = check_context_size(context.len()) {
        return Err(EvaluationResult::error(ErrorCode::InvalidContext, e));
    }
    let data: &DataValue<'_> = if context.is_empty() {
        arena.null()
    } else {
        match DataValue::from_str(context, arena) {
            Ok(v) => arena.alloc(v),
            Err(e) => {
                return Err(EvaluationResult::error(
                    ErrorCode::ParseError,
                    format!("Failed to parse context JSON: {}", e),
                ))
            }
        }
    };
    let needs_enrichment = always_enrich
        || !data
            .as_object()
            .is_some_and(|o| o.iter().any(|(k, _)| *k == "$flagd"));
    Ok((data, needs_enrichment))
}

/// Reads a targeting result as a variant selection.
fn selected_of(result: &DataValue<'_>) -> Selected {
    match result {
        DataValue::Null => Selected::Null,
        DataValue::String(s) => Selected::Variant((*s).to_string()),
        other => match resolve_payload(other) {
            Some(payload) => Selected::Resolve {
                variant: payload.variant.map(str::to_string),
                extras: payload.extras(),
            },
            None => Selected::Variant(other.to_string().trim_matches('"').to_string()),
        },
    }
}

/// Extracts the set of user-context keys that a compiled targeting rule references.
///
/// Returns `None` if the keys the rule reads cannot be determined statically,
/// meaning the host must send the full context: whole-context reads
/// (`{"var": ""}`), paths computed at runtime (`{"var": {"var": "which"}}`),
/// non-literal `missing` / `missing_some` key lists, and custom operators
/// other than the flagd ones. Returns `Some(keys)` otherwise.
///
/// The returned keys are top-level context field names (first path segment),
/// excluding `$flagd` (injected by enrichment). `targetingKey` is always
/// included since the fractional operator uses it.
///
/// Built on datalogic's [`Logic::facts`], which already lists the keys of
/// literal `missing` / `missing_some` arguments, keeps `val` / `exists` paths
/// as single literal keys, and flags computed paths.
pub fn extract_required_context_keys(compiled: &Logic) -> Option<HashSet<String>> {
    let facts = compiled.facts();
    if facts.has_computed_reads() {
        return None;
    }
    // `reads_complete` is false for every context-reading custom operator,
    // including `fractional`; only the flagd operators are known to read the
    // context through their arguments plus `targetingKey` / `$flagd.flagKey`.
    if facts
        .custom_operators()
        .iter()
        .any(|op| !CONTEXT_SAFE_CUSTOM_OPERATORS.contains(&op.as_str()))
    {
        return None;
    }
    let mut keys = HashSet::new();
    // Always include targetingKey (used by fractional operator)
    keys.insert("targetingKey".to_string());
    for path in facts.reads() {
        let first = path.segments().first()?; // the root: entire context access
        insert_context_key(&mut keys, first);
    }
    Some(keys)
}

/// The required context keys of one load's rules ([`extract_required_context_keys`],
/// sorted), each extracted once per compiled rule (flags with equal rules
/// share one, #309) and each distinct list kept once: flags whose rules read
/// the same keys share one list (#365).
#[derive(Default)]
pub(crate) struct KeyLists {
    /// By rule address: the rule (held, so the address is not reused while
    /// this lives) and its list's id in `lists`, `None` when it reads the
    /// whole context.
    by_rule: HashMap<usize, (Arc<Logic>, Option<u32>)>,
    /// Each distinct list, by id.
    lists: Vec<Arc<[String]>>,
    /// The id of each distinct list.
    ids: HashMap<Arc<[String]>, u32>,
}

impl KeyLists {
    /// The list of `rule` and its id (ids count up from 0 in the order the
    /// lists are first met), or `None` when the rule reads the whole context.
    pub(crate) fn of(&mut self, rule: &Arc<Logic>) -> Option<(u32, &Arc<[String]>)> {
        let address = Arc::as_ptr(rule) as usize;
        let id = match self.by_rule.get(&address) {
            Some((_, id)) => *id,
            None => {
                let id = extract_required_context_keys(rule).and_then(|keys| {
                    let mut keys: Vec<String> = keys.into_iter().collect();
                    keys.sort();
                    let keys: Arc<[String]> = keys.into();
                    if let Some(id) = self.ids.get(&keys) {
                        return Some(*id);
                    }
                    let id = u32::try_from(self.lists.len()).ok()?;
                    self.ids.insert(Arc::clone(&keys), id);
                    self.lists.push(keys);
                    Some(id)
                });
                self.by_rule.insert(address, (Arc::clone(rule), id));
                id
            }
        }?;
        Some((id, self.lists.get(id as usize)?))
    }
}

/// Custom operators whose context reads are covered by walking their arguments.
///
/// `fractional` also reads `targetingKey` and `$flagd.flagKey` from the root
/// context when no bucketing key is given; both are always part of the
/// filtered context. `sem_ver`, `starts_with` and `ends_with` only read their
/// (evaluated) arguments, whose var reads datalogic reports like any other;
/// so does `resolve`.
const CONTEXT_SAFE_CUSTOM_OPERATORS: &[&str] = &[
    "fractional",
    "sem_ver",
    "starts_with",
    "ends_with",
    "resolve",
];

/// Records a top-level context key as required.
///
/// `$flagd` is skipped: the evaluator injects it during enrichment, replacing
/// any user-supplied value. Keys that merely start with `$flagd` are user keys.
fn insert_context_key(keys: &mut HashSet<String>, key: &str) {
    if key != "$flagd" {
        keys.insert(key.to_string());
    }
}

/// The flag entries of a [`LeanLoad`] response with each
/// `requiredContextKeysOf` replaced by the list it refers to, as hosts read
/// them. Checks that a reference points at an earlier entry with a list.
#[cfg(test)]
pub(crate) fn resolve_key_refs(flags: &[JsonValue]) -> Vec<JsonValue> {
    let mut out: Vec<JsonValue> = Vec::with_capacity(flags.len());
    for (i, flag) in flags.iter().enumerate() {
        let mut flag = flag.clone();
        if let Some(at) = flag
            .as_object_mut()
            .and_then(|f| f.remove("requiredContextKeysOf"))
        {
            let at = at.as_u64().unwrap() as usize;
            assert!(at < i, "entry {i} refers to entry {at}");
            let keys = flags[at]["requiredContextKeys"].clone();
            assert!(keys.is_array(), "entry {at} has no list");
            flag["requiredContextKeys"] = keys;
        }
        out.push(flag);
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// The WASM export's response, written from the loaded state, is the
    /// JSON of `update_state`'s response, and its variant table the JSON of
    /// `variant_table`: for every testbed configuration
    /// loaded after the previous one (changed flags), YAML, and rejections,
    /// in both modes (#309).
    /// Flags with the same rule share one compiled rule (#309), and the rule
    /// still reads each flag's own `$flagd.flagKey` when it is evaluated: the
    /// same targeting key lands in different buckets for the two flags.
    #[test]
    fn a_shared_rule_buckets_per_flag_key() {
        let rule = serde_json::json!({"fractional": [
            {"cat": [{"var": "$flagd.flagKey"}, {"var": "targetingKey"}]},
            ["on", 50], ["off", 50]
        ]});
        let flag = |rule: &serde_json::Value| {
            serde_json::json!({
                "state": "ENABLED",
                "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": rule
            })
        };
        let config = serde_json::json!({"flags": {"a": flag(&rule), "b": flag(&rule)}});
        let mut ev = FlagEvaluator::new(ValidationMode::Strict);
        assert!(ev.update_state(&config.to_string()).success);

        let flags = &ev.get_state().unwrap().flags;
        let (a, b) = (&flags["a"], &flags["b"]);
        assert!(Arc::ptr_eq(
            a.compiled_targeting.as_ref().unwrap(),
            b.compiled_targeting.as_ref().unwrap()
        ));

        let differs = (0..64).any(|i| {
            let context = serde_json::json!({"targetingKey": format!("user-{i}")});
            ev.evaluate_flag("a", &context).variant != ev.evaluate_flag("b", &context).variant
        });
        assert!(differs, "both flags bucketed every key alike");
    }

    /// Each distinct key list is written once (#365): equal rules, and
    /// different rules reading the same keys, refer to the first entry.
    #[test]
    fn the_lean_load_writes_each_key_list_once() {
        let flag = |rule: &str| {
            format!(
                r#"{{"state":"ENABLED","defaultVariant":"off","variants":{{"on":true,"off":false}},"targeting":{rule}}}"#
            )
        };
        let tier = r#"{"if":[{"==":[{"var":"tier"},"gold"]},"on","off"]}"#;
        let tier_too = r#"{"if":[{"==":[{"var":"tier"},"silver"]},"on","off"]}"#;
        let email = r#"{"if":[{"==":[{"var":"email"},"a@b.c"]},"on","off"]}"#;
        let config = format!(
            r#"{{"flags":{{"a":{},"b":{},"c":{},"d":{},"e":{}}}}}"#,
            flag(tier),
            flag(email),
            flag(tier),
            flag(tier_too),
            flag(r#"{"if":[{"var":""},"on","off"]}"#),
        );
        let mut ev = FlagEvaluator::new(ValidationMode::Strict);
        let r: serde_json::Value =
            serde_json::from_slice(&ev.load_lean_json_or_yaml(&config).unwrap()).unwrap();
        let flags = r["flags"].as_array().unwrap();
        let keys: Vec<_> = flags
            .iter()
            .map(|f| {
                (
                    f["key"].clone(),
                    f.get("requiredContextKeys").cloned(),
                    f.get("requiredContextKeysOf").cloned(),
                )
            })
            .collect();
        assert_eq!(
            keys,
            vec![
                (json!("a"), Some(json!(["targetingKey", "tier"])), None),
                (json!("b"), Some(json!(["email", "targetingKey"])), None),
                (json!("c"), None, Some(json!(0))),
                (json!("d"), None, Some(json!(0))),
                (json!("e"), None, None),
            ]
        );
    }

    /// The WASM load writes what `update_state` and `variant_table` give the
    /// host, per flag, with the definition hash `prepare_flags` reports; and
    /// its plans answer as the full state's. Every testbed configuration,
    /// loaded after the previous one, YAML, the array form, and rejections,
    /// in both modes (#309).
    #[test]
    fn the_lean_load_is_the_update_state_response() {
        let dir = concat!(env!("CARGO_MANIFEST_DIR"), "/testbed/flags");
        let mut paths: Vec<_> = std::fs::read_dir(dir)
            .expect("testbed/flags is missing: run `git submodule update --init testbed`")
            .map(|entry| entry.unwrap().path())
            .filter(|path| path.extension().is_some_and(|ext| ext == "json"))
            .collect();
        paths.sort();
        let mut configs: Vec<String> = paths
            .iter()
            .map(|path| std::fs::read_to_string(path).unwrap())
            .collect();
        configs.extend([
            "flags:\n  y:\n    state: ENABLED\n    defaultVariant: on\n    variants:\n      on: true\n".to_string(),
            r#"{"flags":{"bad":{"state":"BOGUS","variants":{"on":true}}}}"#.to_string(),
            // Array form: the document-based parser, flags sorted by key.
            r#"{"flags":[{"key":"z","state":"ENABLED","defaultVariant":"a","variants":{"a":1}},{"key":"m","state":"DISABLED","defaultVariant":"a","variants":{"a":2}}],"metadata":{"$id":"x","team":"t"}}"#.to_string(),
            "not: [valid".to_string(),
            "{".to_string(),
            r#"{"flags":{}}"#.to_string(),
            // A duplicate field in the second flag: the streaming parser
            // fails after it has visited the first, and the document parser
            // (which keeps the last value) starts the load again.
            r#"{"flags":{"a":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true}},"b":{"state":"ENABLED","state":"DISABLED","defaultVariant":"on","variants":{"on":true}}}}"#.to_string(),
            // A resolved and an unresolved $ref, and flag-set metadata.
            r#"{"$evaluators":{"gold":{"==":[{"var":"tier"},"gold"]}},"metadata":{"team":"t"},"flags":{"r":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"gold"},"on","off"]}},"u":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"missing"},"on","off"]}}}}"#.to_string(),
            configs[0].clone(),
        ]);
        let contexts = [
            "",
            r#"{"targetingKey":"user-1","email":"a@example.com","tier":"gold","version":"1.2.3"}"#,
            r#"{"targetingKey":"user-2","color":"yellow","age":30}"#,
        ];
        for mode in [ValidationMode::Strict, ValidationMode::Permissive] {
            let mut full = FlagEvaluator::new(mode);
            let mut lean = FlagEvaluator::new(mode);
            for config in &configs {
                let update = full.update_state_json_or_yaml(config);
                let actual: serde_json::Value = match lean.load_lean_json_or_yaml(config) {
                    Ok(bytes) => {
                        let mut r: serde_json::Value = serde_json::from_slice(&bytes).unwrap();
                        r["flags"] = json!(resolve_key_refs(r["flags"].as_array().unwrap()));
                        r
                    }
                    Err(rejected) => serde_json::to_value(&rejected).unwrap(),
                };
                let expected = if update.success {
                    lean_response(&full, &update)
                } else {
                    serde_json::to_value(&update).unwrap()
                };
                assert_eq!(actual, expected, "{mode:?}: {config}");
                assert_eq!(lean.is_loaded(), full.is_loaded());

                // The hashes are the ones prepare_flags reports, which the
                // hosts compare across modes.
                let prepared = crate::compile_cache::prepare_flags(config, mode);
                assert_eq!(
                    prepared.update.success, update.success,
                    "{mode:?}: {config}"
                );
                if update.success {
                    let hashes: HashMap<String, String> = actual["flags"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|flag| {
                            let field = |name: &str| flag[name].as_str().unwrap().to_string();
                            (field("key"), field("hash"))
                        })
                        .collect();
                    assert_eq!(Some(hashes), prepared.hashes, "{mode:?}: {config}");
                }

                // The plans answer as the full state's do, also after a
                // rejection (the previous configuration keeps serving).
                let (mut a, mut b) = (String::new(), String::new());
                for index in 0..=full.binary_plans.len() as u32 {
                    for context in contexts {
                        a.clear();
                        b.clear();
                        assert_eq!(
                            lean.evaluate_by_index_into(index, context, 1_700_000_000, &mut a),
                            full.evaluate_by_index_into(index, context, 1_700_000_000, &mut b),
                            "{mode:?}: index {index}, {context}: {config}"
                        );
                        assert_eq!(a, b);
                    }
                }
            }
        }
    }

    /// The `load_flags` response of `full`'s configuration, made from its
    /// `update_state` response, variant table and flags.
    fn lean_response(full: &FlagEvaluator, update: &UpdateStateResponse) -> serde_json::Value {
        let state = full.get_state().unwrap();
        let table = full.variant_table();
        let mut indexed: Vec<(&String, &u32)> = update.flag_indices.iter().flatten().collect();
        indexed.sort_by_key(|(_, index)| **index);
        let flags: Vec<serde_json::Value> = indexed
            .into_iter()
            .map(|(key, index)| {
                let entry = &table[*index as usize];
                assert_eq!(entry.key, key);
                let mut flag = json!({
                    "key": key,
                    "hash": format!("{:016x}", crate::compile_cache::flag_hash(&state.flags[key])),
                    "variants": entry.variants,
                });
                if let Some(metadata) = &entry.flag_metadata {
                    flag["flagMetadata"] = json!(metadata);
                }
                if let Some(result) = update.pre_evaluated.as_ref().and_then(|p| p.get(key)) {
                    flag["preEvaluated"] = serde_json::to_value(result).unwrap();
                }
                if let Some(keys) = update
                    .required_context_keys
                    .as_ref()
                    .and_then(|r| r.get(key))
                {
                    flag["requiredContextKeys"] = json!(keys);
                }
                flag
            })
            .collect();
        let mut response = json!({"success": true, "flags": flags});
        if let Some(metadata) = &update.flag_set_metadata {
            response["flagSetMetadata"] = json!(metadata);
        }
        response
    }

    fn required_keys(rule: serde_json::Value) -> Option<Vec<String>> {
        let compiled = create_evaluator().compile(&rule).unwrap();
        extract_required_context_keys(&compiled).map(|keys| {
            let mut keys: Vec<String> = keys.into_iter().collect();
            keys.sort();
            keys
        })
    }

    fn keys(list: &[&str]) -> Option<Vec<String>> {
        let mut keys: Vec<String> = list.iter().map(|s| s.to_string()).collect();
        keys.sort();
        Some(keys)
    }

    #[test]
    fn literal_var_paths_are_required() {
        assert_eq!(
            required_keys(json!({"==": [{"var": "user.tier"}, {"var": ["country", "US"]}]})),
            keys(&["country", "targetingKey", "user"])
        );
    }

    #[test]
    fn dynamic_var_path_needs_full_context() {
        // Regression: the inner {"var": "which"} was collected, the outer lookup
        // (whose key is only known at runtime) was skipped silently.
        assert_eq!(
            required_keys(json!({"==": [{"var": {"var": "which"}}, 1]})),
            None
        );
        assert_eq!(
            required_keys(json!({"var": {"cat": ["user.", {"var": "field"}]}})),
            None
        );
        // datalogic-rs 5 folds the `cat` into a literal but keeps the `var`
        // lookup dynamic (datalogic-rs 4 folded it into a static path), so a
        // path built from literals only also falls back to the full context.
        assert_eq!(
            required_keys(json!({"var": {"cat": ["user", ".", "tier"]}})),
            None
        );
        assert_eq!(
            required_keys(json!({"var": [{"var": "which"}, "fallback"]})),
            None
        );
    }

    #[test]
    fn dynamic_val_and_exists_paths_need_full_context() {
        assert_eq!(required_keys(json!({"val": {"var": "which"}})), None);
        assert_eq!(required_keys(json!({"exists": {"var": "which"}})), None);
    }

    #[test]
    fn missing_key_names_are_required() {
        // Regression: missing/missing_some take key names as strings, which were
        // never counted as required keys.
        assert_eq!(
            required_keys(json!({"if": [{"missing": ["x", "y.z"]}, "a", "b"]})),
            keys(&["targetingKey", "x", "y"])
        );
        assert_eq!(
            required_keys(json!({"missing": [["x", "y"]]})),
            keys(&["targetingKey", "x", "y"])
        );
        assert_eq!(
            required_keys(json!({"missing": "x"})),
            keys(&["targetingKey", "x"])
        );
        assert_eq!(
            required_keys(json!({"if": [{"missing_some": [1, ["x", "y"]]}, "a", "b"]})),
            keys(&["targetingKey", "x", "y"])
        );
        assert_eq!(
            required_keys(json!({"missing_some": [{"var": "min"}, ["x"]]})),
            keys(&["min", "targetingKey", "x"])
        );
    }

    #[test]
    fn non_literal_missing_key_names_need_full_context() {
        assert_eq!(required_keys(json!({"missing": {"var": "names"}})), None);
        assert_eq!(
            required_keys(json!({"missing": ["x", {"var": "which"}]})),
            None
        );
        assert_eq!(
            required_keys(json!({"missing_some": [1, {"var": "names"}]})),
            None
        );
        assert_eq!(
            required_keys(json!({"missing_some": [1, {"merge": [["x"], [{"var": "y"}]]}]})),
            None
        );
    }

    #[test]
    fn val_and_exists_keep_dotted_keys_literal() {
        // var splits on dots, val and exists treat the string as one literal key.
        assert_eq!(
            required_keys(json!({"var": "user.tier"})),
            keys(&["targetingKey", "user"])
        );
        assert_eq!(
            required_keys(json!({"val": "user.tier"})),
            keys(&["targetingKey", "user.tier"])
        );
        assert_eq!(
            required_keys(json!({"exists": "user.tier"})),
            keys(&["targetingKey", "user.tier"])
        );
        assert_eq!(
            required_keys(json!({"val": ["user", "tier"]})),
            keys(&["targetingKey", "user"])
        );
        assert_eq!(
            required_keys(json!({"exists": ["user", "tier"]})),
            keys(&["targetingKey", "user"])
        );
    }

    #[test]
    fn only_the_flagd_key_itself_is_skipped() {
        assert_eq!(
            required_keys(json!({"==": [{"var": "$flagd.flagKey"}, {"var": "$flagdUser"}]})),
            keys(&["$flagdUser", "targetingKey"])
        );
        assert_eq!(
            required_keys(json!({"missing": ["$flagd.timestamp", "$flagd_x"]})),
            keys(&["$flagd_x", "targetingKey"])
        );
    }

    #[test]
    fn known_custom_operators_are_analysed() {
        assert_eq!(
            required_keys(json!({"fractional": [["a", 50], ["b", 50]]})),
            keys(&["targetingKey"])
        );
        assert_eq!(
            required_keys(json!({"fractional": [
                {"cat": [{"var": "$flagd.flagKey"}, {"var": "email"}]},
                ["a", 50],
                ["b", 50]
            ]})),
            keys(&["email", "targetingKey"])
        );
        assert_eq!(
            required_keys(json!({"sem_ver": [{"var": "app.version"}, ">=", "1.0.0"]})),
            keys(&["app", "targetingKey"])
        );
    }

    #[test]
    fn resolve_keeps_filtering_and_reports_its_arguments_reads() {
        assert_eq!(
            required_keys(json!({"resolve": ["on", "R", [["details", "x"]]]})),
            keys(&["targetingKey"])
        );
        assert_eq!(
            required_keys(json!({"resolve": [
                {"var": "v"},
                {"cat": ["R_", {"var": "r"}]},
                [[{"var": "k"}, 1]]
            ]})),
            keys(&["k", "r", "targetingKey", "v"])
        );
        assert_eq!(
            required_keys(json!({"if": [
                {"==": [{"var": "tier"}, "gold"]},
                {"resolve": ["on", "ALLOWLIST"]},
                {"fractional": [[{"resolve": ["off", "SPLIT"]}, 1]]}
            ]})),
            keys(&["targetingKey", "tier"])
        );
    }

    #[test]
    fn unknown_custom_operators_need_full_context() {
        assert_eq!(
            required_keys(json!({"if": [{"no_such_op": ["x"]}, "a", "b"]})),
            None
        );
    }

    /// The entries of the context `view_eval_context` builds, in order.
    fn view(context: &Value, required: Option<&[&str]>) -> Result<Vec<(String, Value)>, String> {
        let required: Option<Vec<String>> =
            required.map(|keys| keys.iter().map(|k| k.to_string()).collect());
        let arena = Bump::new();
        let data = FlagEvaluator::view_eval_context("f", context, required.as_deref(), 7, &arena)?;
        Ok(data
            .as_object()
            .unwrap()
            .iter()
            .map(|(key, value)| (key.to_string(), value.to_serde_value()))
            .collect())
    }

    fn keys_of(entries: &[(String, Value)]) -> Vec<&str> {
        entries.iter().map(|(key, _)| key.as_str()).collect()
    }

    #[test]
    fn eval_context_keeps_only_required_keys() {
        let context = json!({"tier": "gold", "targetingKey": "u1", "other": [1, 2], "$flagd": 1});
        // Sorted, as the evaluator keeps them.
        let built = view(&context, Some(&["absent", "targetingKey", "tier"])).unwrap();
        assert_eq!(keys_of(&built), vec!["$flagd", "targetingKey", "tier"]);
        assert_eq!(built[0].1, json!({"flagKey": "f", "timestamp": 7}));
        assert_eq!(built[1].1, json!("u1"));
        assert_eq!(built[2].1, json!("gold"));
    }

    /// `enrich_data` puts `$flagd` before the first key that sorts after it,
    /// drops a caller's `$flagd`, and keeps the other entries' order (#357).
    #[test]
    fn enrich_data_places_flagd_in_sorted_position() {
        let arena = Bump::new();
        let keys = |text: &str| -> Vec<String> {
            let text = arena.alloc_str(text);
            let data = arena.alloc(DataValue::from_str(text, &arena).unwrap());
            let enriched = FlagEvaluator::enrich_data("f", data, 7, &arena);
            enriched
                .as_object()
                .unwrap()
                .iter()
                .map(|(k, _)| k.to_string())
                .collect()
        };
        assert_eq!(keys(r#"{"a":1,"$flagd":2,"!":3}"#), ["$flagd", "a", "!"]);
        assert_eq!(
            keys(r#"{"!":1,"$a":2,"$flagd":3,"$g":4,"b":5}"#),
            ["!", "$a", "$flagd", "$g", "b"]
        );
        assert_eq!(keys(r#"{"!":1}"#), ["!", "$flagd"]);
        assert_eq!(keys("[1]"), ["$flagd"]);
    }

    /// `sort_wide_object` sorts a wide unsorted object by key bytes, keeping
    /// repeated keys in document order, and leaves narrow, sorted and
    /// non-object values as they are (#357).
    #[test]
    fn sort_wide_object_sorts_only_wide_unsorted_objects() {
        let arena = Bump::new();
        let parse = |text: &str| {
            let text = arena.alloc_str(text);
            &*arena.alloc(DataValue::from_str(text, &arena).unwrap())
        };
        let object = |pairs: &[String]| format!("{{{}}}", pairs.join(","));
        let wide: Vec<String> = (0..WIDE_CONTEXT_PAIRS)
            .rev()
            .map(|i| format!(r#""k{i:02}":{i}"#))
            .collect();
        for text in [
            object(&wide[1..]),
            object(&wide.iter().rev().cloned().collect::<Vec<_>>()),
            "[3,2,1]".to_string(),
        ] {
            let value = parse(&text);
            assert!(
                std::ptr::eq(sort_wide_object(value, &arena), value),
                "{text}"
            );
        }
        let mut dup = wide.clone();
        dup.insert(0, r#""k05":"first""#.to_string());
        dup.push(r#""k05":"last""#.to_string());
        let sorted = sort_wide_object(parse(&object(&dup)), &arena);
        let pairs = sorted.as_object().unwrap();
        assert!(pairs.is_sorted_by(|a, b| a.0 <= b.0));
        let fives: Vec<String> = pairs
            .iter()
            .filter(|(k, _)| *k == "k05")
            .map(|(_, v)| v.to_string())
            .collect();
        assert_eq!(fives, [r#""first""#, "5", r#""last""#]);
        assert_eq!(
            sorted.get("k05").map(|v| v.to_string()),
            Some(r#""first""#.into())
        );
    }

    /// `sorted_pairs` orders like a stable sort by key bytes, also for keys
    /// that share more than 8 bytes after their common prefix, keys that are
    /// prefixes of others, and repeated keys (#357).
    #[test]
    fn sorted_pairs_matches_a_stable_byte_sort() {
        let arena = Bump::new();
        let mut keys: Vec<String> = Vec::new();
        for i in (0..40).rev() {
            keys.push(format!("user.attribute-{:03}", i * 7 % 40));
        }
        keys.extend(
            [
                "user.attribute-00",
                "user.attribute-005X",
                "user.attr",
                "user.attribute-005",
                "user.é",
                "user.",
            ]
            .map(String::from),
        );
        let pairs: Vec<(&str, DataValue)> = keys
            .iter()
            .enumerate()
            .map(|(i, k)| (k.as_str(), DataValue::from_i64(i as i64)))
            .collect();
        let mut want = pairs.clone();
        want.sort_by(|a, b| a.0.as_bytes().cmp(b.0.as_bytes()));
        let got = sorted_pairs(&pairs, &arena);
        let ids = |p: &[(&str, DataValue)]| -> Vec<(String, String)> {
            p.iter()
                .map(|(k, v)| (k.to_string(), v.to_string()))
                .collect()
        };
        assert_eq!(ids(got), ids(&want));
    }

    /// Every walk (#343, #357) keeps the same entries, in the same order, for
    /// the same input; `view_eval_context` walks the smaller side.
    #[test]
    fn eval_context_walks_give_the_same_entries() {
        let keys: Vec<String> = (0..64).map(|i| format!("k{i:02}")).collect();
        let contexts = [
            json!({"k07": 1, "zz": 2, "$flagd": 3, "k63": "x", "targetingKey": "u"}),
            json!({}),
            json!({"a": 1, "b": 2}),
            Value::Object((0..100).map(|i| (format!("k{i:02}"), json!(i))).collect()),
        ];
        let arena = Bump::new();
        for context in &contexts {
            let obj = context.as_object().unwrap();
            for keys in [&keys[..], &keys[..3], &[][..]] {
                let by_keys = FlagEvaluator::kept_entries(obj, keys, KeptWalk::Keys, &arena);
                let by_context = FlagEvaluator::kept_entries(obj, keys, KeptWalk::Context, &arena);
                let merged = FlagEvaluator::kept_entries(obj, keys, KeptWalk::Merge, &arena);
                assert_eq!(&by_keys[..], &by_context[..], "{context} {keys:?}");
                assert_eq!(&by_keys[..], &merged[..], "{context} {keys:?}");
            }
        }
        let small = &contexts[0];
        let wide: Vec<&str> = keys.iter().map(String::as_str).collect();
        let built = view(small, Some(&wide)).unwrap();
        assert_eq!(keys_of(&built), vec!["$flagd", "k07", "k63"]);
    }

    /// The context walk relies on the map iterating in key order: serde_json
    /// with `preserve_order` (an `IndexMap`, insertion order) would break it.
    #[test]
    fn serde_json_map_iterates_sorted() {
        let mut map = serde_json::Map::new();
        for key in ["b", "a", "$flagd", "c", " "] {
            map.insert(key.to_string(), Value::Null);
        }
        let keys: Vec<&str> = map.keys().map(String::as_str).collect();
        assert_eq!(keys, vec![" ", "$flagd", "a", "b", "c"]);
    }

    #[test]
    fn eval_context_without_required_keys_is_the_full_context() {
        let context = json!({"tier": "gold", "other": [1, {"a": 2.5}], "$flagd": "mine"});
        let built = view(&context, None).unwrap();
        // No default targetingKey: an absent one stays absent (#280).
        assert_eq!(keys_of(&built), vec!["$flagd", "other", "tier"]);
        assert_eq!(built[0].1, json!({"flagKey": "f", "timestamp": 7}));
        assert_eq!(built[1].1, json!([1, {"a": 2.5}]));
    }

    /// `$flagd` takes its sorted place, as in the `serde_json` map it replaces.
    #[test]
    fn eval_context_places_flagd_in_key_order() {
        let context = json!({" space": 1, "!bang": 2, "Zed": 3, "a": 4});
        let built = view(&context, None).unwrap();
        assert_eq!(
            keys_of(&built),
            vec![" space", "!bang", "$flagd", "Zed", "a"]
        );
        let built = view(&context, Some(&[" space", "a"])).unwrap();
        assert_eq!(keys_of(&built), vec![" space", "$flagd", "a"]);
    }

    #[test]
    fn eval_context_from_non_object_is_empty() {
        for context in [Value::Null, json!([1, 2]), json!("tier")] {
            let built = view(&context, Some(&["targetingKey"])).unwrap();
            assert_eq!(keys_of(&built), vec!["$flagd"]);
            let built = view(&context, None).unwrap();
            assert_eq!(keys_of(&built), vec!["$flagd"]);
        }
    }

    /// Only what is kept is measured: a large value the rule does not read
    /// passes, the same value under a key it reads is INVALID_CONTEXT.
    #[test]
    fn eval_context_measures_only_the_kept_keys() {
        let large = "a".repeat(crate::limits::MAX_CONTEXT_BYTES);
        let context = json!({"tier": "gold", "blob": large});
        assert!(view(&context, Some(&["tier"])).is_ok());
        let err = view(&context, Some(&["blob", "tier"])).unwrap_err();
        assert!(err.contains("exceeds"), "{err}");
        assert!(view(&context, None).is_err());
    }

    /// A pre-enriched context is not measured, but its view is depth-limited
    /// like a measured one: nesting past `MAX_JSON_DEPTH` is INVALID_CONTEXT,
    /// not a stack overflow.
    #[test]
    fn pre_enriched_context_nesting_is_limited() {
        use crate::limits::MAX_JSON_DEPTH;
        fn nest(levels: usize) -> Value {
            (0..levels).fold(Value::Null, |v, _| Value::Array(vec![v]))
        }
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
        assert!(
            evaluator
                .update_state(
                    r#"{"flags": {"f": {"state": "ENABLED", "defaultVariant": "off",
                    "variants": {"on": true, "off": false},
                    "targeting": {"if": [{"var": "x"}, "on", "off"]}}}}"#
                )
                .success
        );
        let flagd = json!({"flagKey": "f", "timestamp": 1});
        // The context is level 1, so its value may nest MAX - 1 levels.
        // Built by hand: `json!` would serialize the nested value recursively.
        let context = |x: Value| {
            let mut map = serde_json::Map::new();
            map.insert("$flagd".to_string(), flagd.clone());
            map.insert("x".to_string(), x);
            Value::Object(map)
        };
        let at_limit = context(nest(MAX_JSON_DEPTH - 1));
        let result = evaluator.evaluate_flag_pre_enriched("f", &at_limit);
        assert_eq!(result.error_code, None, "{result:?}");
        for levels in [MAX_JSON_DEPTH, 100_000] {
            let deep = context(nest(levels));
            let result = evaluator.evaluate_flag_pre_enriched("f", &deep);
            assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));
            assert!(result.error_message.unwrap().contains("depth"));
            // A deep `serde_json::Value` drops recursively too: leak it.
            std::mem::forget(deep);
        }
    }

    #[test]
    fn whole_context_reads_need_full_context() {
        assert_eq!(required_keys(json!({"var": ""})), None);
        assert_eq!(required_keys(json!({"var": null})), None);
        assert_eq!(required_keys(json!({"val": ""})), None);
        assert_eq!(required_keys(json!({"val": []})), None);
    }
}

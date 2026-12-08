//! Instance-based flag evaluator for Rust library usage.
//!
//! This module provides a `FlagEvaluator` struct that manages flag state
//! and validation mode per-instance, allowing multiple independent evaluators
//! in the same process without global state issues.

use crate::limits::check_json_depth;
use crate::model::{FeatureFlag, ParsingResult, UpdateStateResponse};
use crate::operators::create_evaluator;
use crate::types::{ErrorCode, EvaluationResult, ResolutionReason};
use crate::validation::validate_flags_config;
use datalogic_rs::{CompiledLogic, CompiledNode, DataLogic, OpCode, PathSegment};
use serde_json::{Map, Value as JsonValue, Value};
use std::collections::{HashMap, HashSet};

/// Validation mode determines how validation errors are handled.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ValidationMode {
    /// Reject invalid flag configurations (default, strict mode)
    Strict,
    /// Accept invalid flag configurations with warnings (permissive mode)
    Permissive,
}

/// Instance-based flag evaluator.
///
/// This struct holds flag configuration and validation mode, allowing
/// multiple independent evaluators without global state conflicts.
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
/// evaluator.update_state(config).unwrap();
/// ```
pub struct FlagEvaluator {
    state: Option<ParsingResult>,
    validation_mode: ValidationMode,
    /// The DataLogic engine with custom operators (created once, reused for all evaluations)
    logic: DataLogic,
    /// Index-to-flag-key mapping for O(1) evaluate_by_index lookups
    flag_index_map: Vec<String>,
    /// Top-level context keys each targeting flag reads (always including
    /// `targetingKey`). Flags missing from the map need the full context.
    required_context_keys: HashMap<String, Box<[String]>>,
}

/// Evaluation context as passed by the caller: owned (values can be moved out)
/// or borrowed (only the values that are needed get cloned).
enum ContextArg<'a> {
    Owned(Value),
    Borrowed(&'a Value),
}

impl ContextArg<'_> {
    fn into_owned(self) -> Value {
        match self {
            ContextArg::Owned(value) => value,
            ContextArg::Borrowed(value) => value.clone(),
        }
    }
}

impl std::fmt::Debug for FlagEvaluator {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("FlagEvaluator")
            .field("state", &self.state)
            .field("validation_mode", &self.validation_mode)
            .field("logic", &"<DataLogic>")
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
        }
    }

    /// Gets a reference to the DataLogic engine.
    /// This allows reusing the engine without recreation overhead.
    pub fn logic(&self) -> &DataLogic {
        &self.logic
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
    /// * `Ok(UpdateStateResponse)` - If successful, with changed flag keys
    /// * `Err(String)` - If there was an error
    pub fn update_state(&mut self, json_config: &str) -> Result<UpdateStateResponse, String> {
        // Validate JSON nesting depth before parsing to prevent stack overflows
        if let Err(e) = check_json_depth(json_config) {
            return Ok(UpdateStateResponse {
                success: false,
                error: Some(e),
                changed_flags: None,
                pre_evaluated: None,
                required_context_keys: None,
                flag_indices: None,
                flag_set_metadata: None,
            });
        }

        // Validate the configuration
        let validation_result = validate_flags_config(json_config);

        match self.validation_mode {
            ValidationMode::Strict => {
                if let Err(validation_error) = validation_result {
                    return Ok(UpdateStateResponse {
                        success: false,
                        error: Some(validation_error.to_json_string()),
                        changed_flags: None,
                        pre_evaluated: None,
                        required_context_keys: None,
                        flag_indices: None,
                        flag_set_metadata: None,
                    });
                }
            }
            ValidationMode::Permissive => {
                if let Err(validation_error) = validation_result {
                    eprintln!(
                        "Warning: Configuration has validation errors: {}",
                        validation_error.to_json_string()
                    );
                }
            }
        }

        // Parse the configuration
        let new_parsing_result = match ParsingResult::parse(json_config) {
            Ok(result) => result,
            Err(e) => {
                return Ok(UpdateStateResponse {
                    success: false,
                    error: Some(e),
                    changed_flags: None,
                    pre_evaluated: None,
                    required_context_keys: None,
                    flag_indices: None,
                    flag_set_metadata: None,
                });
            }
        };

        // Detect changed flags
        let changed_flags = self.detect_changed_flags(&new_parsing_result);

        // Pre-evaluate static and disabled flags (no targeting rules needed)
        let pre_evaluated = self.pre_evaluate_static_flags(&new_parsing_result);

        // Build required_context_keys and flag_indices for targeting flags
        let (required_context_keys, flag_indices, index_to_key) =
            Self::build_optimization_maps(&new_parsing_result);

        // Capture flag-set metadata before moving new_parsing_result into self.state
        let flag_set_metadata = if new_parsing_result.flag_set_metadata.is_empty() {
            None
        } else {
            Some(new_parsing_result.flag_set_metadata.clone())
        };

        // Store the index-to-key mapping for evaluate_by_index lookups
        self.flag_index_map = index_to_key;

        // Keep the required keys to filter contexts passed to the native API
        self.required_context_keys = required_context_keys
            .iter()
            .map(|(key, keys)| (key.clone(), keys.clone().into_boxed_slice()))
            .collect();

        // Store the new state
        self.state = Some(new_parsing_result);

        Ok(UpdateStateResponse {
            success: true,
            error: None,
            changed_flags: Some(changed_flags),
            pre_evaluated: if pre_evaluated.is_empty() {
                None
            } else {
                Some(pre_evaluated)
            },
            required_context_keys: if required_context_keys.is_empty() {
                None
            } else {
                Some(required_context_keys)
            },
            flag_indices: if flag_indices.is_empty() {
                None
            } else {
                Some(flag_indices)
            },
            flag_set_metadata,
        })
    }

    /// Load flag configuration from a YAML string.
    ///
    /// Converts the YAML to JSON and calls [`update_state`]. The JSON Schema
    /// validation that runs inside `update_state` applies to the converted JSON.
    ///
    /// # Errors
    ///
    /// Returns an error string if YAML parsing fails or if `update_state` returns an error.
    pub fn update_state_from_yaml(
        &mut self,
        yaml_config: &str,
    ) -> Result<UpdateStateResponse, String> {
        let json = crate::yaml::yaml_to_json(yaml_config)?;
        self.update_state(&json)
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
        self.state = None;
        self.flag_index_map.clear();
        self.required_context_keys.clear();
    }

    // =========================================================================
    // Core evaluation methods
    // =========================================================================

    /// Evaluates a feature flag against a context.
    ///
    /// This is the main evaluation method that handles all flag types.
    ///
    /// Only the context keys the flag's targeting rule reads (plus `targetingKey`)
    /// are kept; the rest of `context` is dropped.
    /// When the keys cannot be determined statically the full context is used.
    /// To avoid cloning a large context, use [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    ///
    /// # Arguments
    /// * `flag_key` - The key of the flag to evaluate
    /// * `context` - The evaluation context (JSON object)
    ///
    /// # Returns
    /// An EvaluationResult containing the resolved value, variant, reason, and metadata
    pub fn evaluate_flag(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, ContextArg::Owned(context), None, true)
    }

    /// Evaluates a boolean flag with type checking.
    pub fn evaluate_bool(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Owned(context),
            Some(ExpectedType::Boolean),
            true,
        )
    }

    /// Evaluates a string flag with type checking.
    pub fn evaluate_string(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Owned(context),
            Some(ExpectedType::String),
            true,
        )
    }

    /// Evaluates an integer flag with type checking.
    pub fn evaluate_int(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Owned(context),
            Some(ExpectedType::Integer),
            true,
        )
    }

    /// Evaluates a float flag with type checking.
    pub fn evaluate_float(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Owned(context),
            Some(ExpectedType::Float),
            true,
        )
    }

    /// Evaluates an object flag with type checking.
    pub fn evaluate_object(&self, flag_key: &str, context: Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Owned(context),
            Some(ExpectedType::Object),
            true,
        )
    }

    /// Evaluates a feature flag against a borrowed context.
    ///
    /// Same result as [`evaluate_flag`](Self::evaluate_flag), but only the values of
    /// the context keys the flag's targeting rule reads (plus `targetingKey`) are
    /// cloned, so the cost does not grow with the size of the context. Static and
    /// disabled flags do not touch the context at all. When the keys cannot be
    /// determined statically, the full context is cloned.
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
    /// }}}"#).unwrap();
    ///
    /// let context = json!({"tier": "gold", "attributes": {"many": "values"}});
    /// let result = evaluator.evaluate_flag_ref("premium", &context);
    /// assert_eq!(result.value, json!(true));
    /// ```
    pub fn evaluate_flag_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(flag_key, ContextArg::Borrowed(context), None, true)
    }

    /// Evaluates a boolean flag with type checking against a borrowed context.
    ///
    /// See [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    pub fn evaluate_bool_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Borrowed(context),
            Some(ExpectedType::Boolean),
            true,
        )
    }

    /// Evaluates a string flag with type checking against a borrowed context.
    ///
    /// See [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    pub fn evaluate_string_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Borrowed(context),
            Some(ExpectedType::String),
            true,
        )
    }

    /// Evaluates an integer flag with type checking against a borrowed context.
    ///
    /// See [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    pub fn evaluate_int_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Borrowed(context),
            Some(ExpectedType::Integer),
            true,
        )
    }

    /// Evaluates a float flag with type checking against a borrowed context.
    ///
    /// See [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    pub fn evaluate_float_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Borrowed(context),
            Some(ExpectedType::Float),
            true,
        )
    }

    /// Evaluates an object flag with type checking against a borrowed context.
    ///
    /// See [`evaluate_flag_ref`](Self::evaluate_flag_ref).
    pub fn evaluate_object_ref(&self, flag_key: &str, context: &Value) -> EvaluationResult {
        self.evaluate_with_type_check(
            flag_key,
            ContextArg::Borrowed(context),
            Some(ExpectedType::Object),
            true,
        )
    }

    // =========================================================================
    // Internal evaluation logic
    // =========================================================================

    /// Internal method that handles evaluation with optional type checking.
    fn evaluate_with_type_check(
        &self,
        flag_key: &str,
        context: ContextArg<'_>,
        expected_type: Option<ExpectedType>,
        needs_enrichment: bool,
    ) -> EvaluationResult {
        // Get flag and metadata from state - avoid cloning the flag!
        let state = match &self.state {
            Some(s) => s,
            None => {
                return EvaluationResult::error(ErrorCode::General, "No flag configuration loaded");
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
                    reason: ResolutionReason::FlagNotFound,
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
        context: ContextArg<'_>,
        needs_enrichment: bool,
        flag_set_metadata: &HashMap<String, JsonValue>,
    ) -> EvaluationResult {
        // Check if flag is disabled - still return metadata per spec
        if flag.state == "DISABLED" {
            let merged_metadata = Self::merge_metadata(flag_set_metadata, &flag.metadata);
            return EvaluationResult {
                value: JsonValue::Null,
                variant: None,
                reason: ResolutionReason::Disabled,
                error_code: Some(ErrorCode::FlagNotFound),
                error_message: Some(format!("flag: {} is disabled", flag_key)),
                flag_metadata: merged_metadata,
            };
        }

        // Check if there's no targeting rule or if it's an empty object "{}"
        let is_empty_targeting = match &flag.targeting {
            None => true,
            Some(JsonValue::Object(map)) if map.is_empty() => true,
            _ => false,
        };

        if is_empty_targeting {
            return match flag.default_variant.as_ref() {
                None => EvaluationResult::fallback(flag_key),
                Some(value) if value.is_empty() => EvaluationResult::fallback(flag_key),
                Some(default_variant) => match flag.variants.get(default_variant) {
                    Some(value) => {
                        let result =
                            EvaluationResult::static_result(value.clone(), default_variant.clone());
                        // Lazy metadata: only merge if there's actually metadata
                        Self::with_lazy_metadata(flag_set_metadata, &flag.metadata, result)
                    }
                    None => EvaluationResult::error(
                        ErrorCode::General,
                        format!(
                            "Default variant '{}' not found in flag variants",
                            default_variant
                        ),
                    ),
                },
            };
        }

        // Conditionally filter and enrich the context
        let eval_context = if needs_enrichment {
            let required_keys = self.required_context_keys.get(flag_key).map(|k| &**k);
            Self::build_eval_context(flag_key, context, required_keys)
        } else {
            context.into_owned()
        };

        // Evaluate targeting using the instance's DataLogic engine
        let eval_result = if let Some(ref compiled) = flag.compiled_targeting {
            // Fast path: use pre-compiled targeting with evaluate_owned (no JSON serialization)
            self.logic.evaluate_owned(compiled, eval_context)
        } else {
            // Fallback: compile at runtime (for flags created without pre-compilation)
            let targeting = flag.targeting.as_ref().unwrap();
            let rule_str = targeting.to_string();
            let context_str = eval_context.to_string();
            self.logic.evaluate_json(&rule_str, &context_str)
        };

        match eval_result {
            Ok(result) => {
                // Check if targeting returned null - this means use default variant
                if result.is_null() {
                    return match flag.default_variant.as_ref() {
                        None => EvaluationResult::fallback(flag_key),
                        Some(value) if value.is_empty() => EvaluationResult::fallback(flag_key),
                        Some(default_variant) => match flag.variants.get(default_variant) {
                            Some(value) => {
                                let result = EvaluationResult::default_result(
                                    value.clone(),
                                    default_variant.clone(),
                                );
                                Self::with_lazy_metadata(flag_set_metadata, &flag.metadata, result)
                            }
                            None => EvaluationResult::error(
                                ErrorCode::General,
                                format!(
                                    "Default variant '{}' not found in flag variants",
                                    default_variant
                                ),
                            ),
                        },
                    };
                }

                // The result should be a variant name (string)
                // Optimization: avoid clone if result is already a String
                let variant_name = match result {
                    JsonValue::String(s) => s,
                    other => match other.as_str() {
                        Some(s) => s.to_string(),
                        None => other.to_string().trim_matches('"').to_string(),
                    },
                };

                // Check for empty variant name
                if variant_name.is_empty() {
                    return match flag.default_variant.as_ref() {
                        None => EvaluationResult::fallback(flag_key),
                        Some(default_variant) if default_variant.is_empty() => {
                            EvaluationResult::fallback(flag_key)
                        }
                        Some(_) => EvaluationResult::error(
                            ErrorCode::General,
                            format!(
                                "Targeting rule returned empty variant name for flag '{}'",
                                flag_key
                            ),
                        ),
                    };
                }

                // Look up the variant value
                match flag.variants.get(&variant_name) {
                    Some(value) => {
                        let result = EvaluationResult::targeting_match(value.clone(), variant_name);
                        Self::with_lazy_metadata(flag_set_metadata, &flag.metadata, result)
                    }
                    None => EvaluationResult::error(
                        ErrorCode::General,
                        format!(
                            "Targeting rule returned variant '{}' which is not defined in flag variants",
                            variant_name
                        ),
                    ),
                }
            }
            Err(e) => {
                EvaluationResult::error(ErrorCode::ParseError, format!("Evaluation error: {}", e))
            }
        }
    }

    /// Applies type checking to an evaluation result.
    fn apply_type_check(
        &self,
        mut result: EvaluationResult,
        expected: ExpectedType,
    ) -> EvaluationResult {
        // If there's already an error or special status, return it as-is
        if result.reason == ResolutionReason::Error
            || result.reason == ResolutionReason::FlagNotFound
            || result.reason == ResolutionReason::Fallback
            || result.reason == ResolutionReason::Disabled
        {
            return result;
        }

        match expected {
            ExpectedType::Boolean => {
                if result.value.is_boolean() {
                    result
                } else {
                    EvaluationResult::error(
                        ErrorCode::TypeMismatch,
                        format!(
                            "Flag value has incorrect type. Expected boolean, got {}",
                            Self::type_name(&result.value)
                        ),
                    )
                }
            }
            ExpectedType::String => {
                if result.value.is_string() {
                    result
                } else {
                    EvaluationResult::error(
                        ErrorCode::TypeMismatch,
                        format!(
                            "Flag value has incorrect type. Expected string, got {}",
                            Self::type_name(&result.value)
                        ),
                    )
                }
            }
            ExpectedType::Integer => {
                // Type coercion: float to integer (Java-compatible behavior)
                if result.value.is_f64() {
                    if let Some(f) = result.value.as_f64() {
                        result.value = JsonValue::Number(serde_json::Number::from(f as i64));
                        return result;
                    }
                }
                if result.value.is_i64() || result.value.is_u64() {
                    result
                } else {
                    EvaluationResult::error(
                        ErrorCode::TypeMismatch,
                        format!(
                            "Flag value has incorrect type. Expected integer, got {}",
                            Self::type_name(&result.value)
                        ),
                    )
                }
            }
            ExpectedType::Float => {
                // Type coercion: integer to float (Java-compatible behavior)
                if result.value.is_i64() || result.value.is_u64() {
                    if let Some(i) = result.value.as_i64() {
                        if let Some(num) = serde_json::Number::from_f64(i as f64) {
                            result.value = JsonValue::Number(num);
                        }
                    } else if let Some(u) = result.value.as_u64() {
                        if let Some(num) = serde_json::Number::from_f64(u as f64) {
                            result.value = JsonValue::Number(num);
                        }
                    }
                    return result;
                }
                if result.value.is_number() {
                    result
                } else {
                    EvaluationResult::error(
                        ErrorCode::TypeMismatch,
                        format!(
                            "Flag value has incorrect type. Expected float, got {}",
                            Self::type_name(&result.value)
                        ),
                    )
                }
            }
            ExpectedType::Object => {
                if result.value.is_object() {
                    result
                } else {
                    EvaluationResult::error(
                        ErrorCode::TypeMismatch,
                        format!(
                            "Flag value has incorrect type. Expected object, got {}",
                            Self::type_name(&result.value)
                        ),
                    )
                }
            }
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
        let mut results = HashMap::new();

        for (flag_key, flag) in &parsing_result.flags {
            // Pre-evaluate disabled flags
            if flag.state == "DISABLED" {
                let result = self.evaluate_flag_core(
                    flag,
                    flag_key,
                    ContextArg::Owned(Value::Object(Map::new())),
                    false,
                    &parsing_result.flag_set_metadata,
                );
                results.insert(flag_key.clone(), result);
                continue;
            }

            // Pre-evaluate static flags (no targeting rules)
            let is_static = match &flag.targeting {
                None => true,
                Some(JsonValue::Object(map)) if map.is_empty() => true,
                _ => false,
            };

            if is_static {
                let result = self.evaluate_flag_core(
                    flag,
                    flag_key,
                    ContextArg::Owned(Value::Object(Map::new())),
                    false,
                    &parsing_result.flag_set_metadata,
                );
                results.insert(flag_key.clone(), result);
            }
        }

        results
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

    /// Builds the context a targeting rule is evaluated against.
    ///
    /// With `required_keys`, only those keys are taken from the caller's context
    /// (retained in an owned one, cloned from a borrowed one); without, the whole
    /// context is used. A non-object context counts as empty. The standard flagd
    /// fields are then added: `$flagd.flagKey`, `$flagd.timestamp`, and
    /// `targetingKey` (empty string unless provided).
    ///
    /// This mirrors the filtering the WASM wrappers do on the host side.
    fn build_eval_context(
        flag_key: &str,
        context: ContextArg<'_>,
        required_keys: Option<&[String]>,
    ) -> Value {
        let mut enriched = match (context, required_keys) {
            (ContextArg::Owned(Value::Object(obj)), None) => obj,
            (ContextArg::Borrowed(Value::Object(obj)), None) => obj.clone(),
            (ContextArg::Owned(Value::Object(mut obj)), Some(keys)) => {
                // Filter in place: no new map or key allocations.
                obj.retain(|key, _| keys.iter().any(|required| required == key));
                obj
            }
            (ContextArg::Borrowed(Value::Object(obj)), Some(keys)) => {
                let mut filtered = Map::new();
                for key in keys {
                    if let Some(value) = obj.get(key.as_str()) {
                        filtered.insert(key.clone(), value.clone());
                    }
                }
                filtered
            }
            _ => Map::new(),
        };

        // Get current Unix timestamp (seconds since epoch)
        let timestamp = crate::get_current_time();

        // Create $flagd object with nested properties
        let mut flagd_props = Map::new();
        flagd_props.insert("flagKey".to_string(), Value::String(flag_key.to_string()));
        flagd_props.insert("timestamp".to_string(), Value::Number(timestamp.into()));

        // Add $flagd object to context (replaces any user-supplied $flagd)
        enriched.insert("$flagd".to_string(), Value::Object(flagd_props));

        // Ensure targetingKey exists (use existing or empty string)
        if !enriched.contains_key("targetingKey") {
            enriched.insert("targetingKey".to_string(), Value::String(String::new()));
        }

        Value::Object(enriched)
    }

    /// Merges flag-set metadata with flag-level metadata.
    fn merge_metadata(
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
    /// The context is expected to be pre-enriched with `$flagd.*` and `targetingKey` by the host.
    pub fn evaluate_flag_by_index(&self, index: u32, context: Value) -> EvaluationResult {
        let flag_key = match self.flag_index_map.get(index as usize) {
            Some(key) => key.clone(),
            None => {
                return EvaluationResult::error(
                    ErrorCode::FlagNotFound,
                    format!("No flag at index {}", index),
                );
            }
        };

        self.evaluate_flag_pre_enriched(&flag_key, context)
    }

    /// Evaluates a flag with a pre-enriched context (skips enrichment if `$flagd` is present).
    ///
    /// The host is expected to have added `$flagd.flagKey`, `$flagd.timestamp`, and `targetingKey`,
    /// and to have filtered the context to the flag's required keys. A context without `$flagd`
    /// is filtered and enriched like in [`evaluate_flag`](Self::evaluate_flag).
    pub fn evaluate_flag_pre_enriched(&self, flag_key: &str, context: Value) -> EvaluationResult {
        // If context already has $flagd, skip enrichment
        let is_pre_enriched = context
            .as_object()
            .map(|o| o.contains_key("$flagd"))
            .unwrap_or(false);

        let needs_enrichment = !is_pre_enriched;
        self.evaluate_with_type_check(flag_key, ContextArg::Owned(context), None, needs_enrichment)
    }

    /// Builds required_context_keys and flag_indices maps from parsed flag config.
    ///
    /// Returns (required_context_keys, flag_indices, index_to_key_vec).
    #[allow(clippy::type_complexity)]
    fn build_optimization_maps(
        parsing_result: &ParsingResult,
    ) -> (
        HashMap<String, Vec<String>>,
        HashMap<String, u32>,
        Vec<String>,
    ) {
        let mut required_context_keys = HashMap::new();
        let mut flag_indices = HashMap::new();
        let mut index_to_key = Vec::new();

        // Sort keys for stable index assignment
        let mut flag_keys: Vec<&String> = parsing_result.flags.keys().collect();
        flag_keys.sort();

        for (index, flag_key) in flag_keys.iter().enumerate() {
            let flag = &parsing_result.flags[*flag_key];

            // Assign index to all flags (not just targeting ones)
            flag_indices.insert((*flag_key).clone(), index as u32);
            index_to_key.push((*flag_key).clone());

            // Extract required context keys for flags with compiled targeting
            if let Some(ref compiled) = flag.compiled_targeting {
                if let Some(keys) = extract_required_context_keys(compiled) {
                    let mut sorted_keys: Vec<String> = keys.into_iter().collect();
                    sorted_keys.sort();
                    required_context_keys.insert((*flag_key).clone(), sorted_keys);
                }
                // None means "send all context" (rule uses {"var": ""})
            }
        }

        (required_context_keys, flag_indices, index_to_key)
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

/// Expected type for type-checked evaluation.
#[derive(Debug, Clone, Copy)]
enum ExpectedType {
    Boolean,
    String,
    Integer,
    Float,
    Object,
}

/// Extracts the set of user-context keys that a compiled targeting rule references.
///
/// Returns `None` if the keys the rule reads cannot be determined statically,
/// meaning the host must send the full context: whole-context reads
/// (`{"var": ""}`), paths computed at runtime (`{"var": {"var": "which"}}`),
/// non-literal `missing` / `missing_some` key lists, and unknown custom
/// operators. Returns `Some(keys)` otherwise.
///
/// The returned keys are top-level context field names (first path segment),
/// excluding `$flagd` (injected by enrichment). `targetingKey` is always
/// included since the fractional operator uses it.
pub fn extract_required_context_keys(compiled: &CompiledLogic) -> Option<HashSet<String>> {
    let mut keys = HashSet::new();
    // Always include targetingKey (used by fractional operator)
    keys.insert("targetingKey".to_string());

    if walk_node_for_vars(&compiled.root, &mut keys) {
        Some(keys)
    } else {
        // Rule accesses entire context — host must send everything
        None
    }
}

/// Recursively walks a CompiledNode tree to collect referenced variable paths.
///
/// Returns `false` if the rule may read keys that cannot be determined statically
/// (meaning "send all context").
#[allow(unreachable_patterns)] // forward-compatibility: new CompiledNode variants in future datalogic-rs versions
fn walk_node_for_vars(node: &CompiledNode, keys: &mut HashSet<String>) -> bool {
    match node {
        CompiledNode::Value { .. } => true,

        CompiledNode::Array { nodes } => {
            for n in nodes.iter() {
                if !walk_node_for_vars(n, keys) {
                    return false;
                }
            }
            true
        }

        CompiledNode::BuiltinOperator { opcode, args } => {
            // datalogic-rs compiles every var/val/exists with a literal path into a
            // CompiledVar / CompiledExists node (handled below). One that is still a
            // BuiltinOperator has a path computed at runtime, e.g.
            // {"var": {"var": "which"}} or {"var": {"cat": [...]}}, or a form such as
            // {"val": ""} / {"var": null} that reads the whole context. Any key may be
            // read, so the host must send everything.
            if matches!(opcode, OpCode::Var | OpCode::Val | OpCode::Exists) {
                return false;
            }
            // missing / missing_some take key names as plain strings, not var nodes.
            // {"missing": ["a", "b"]} or {"missing": [["a", "b"]]}: every arg is a
            // key name or a list of key names.
            if *opcode == OpCode::Missing {
                return args.iter().all(|arg| collect_literal_key_names(arg, keys));
            }
            // {"missing_some": [min, ["a", "b"]]}: only the second arg holds key names.
            if *opcode == OpCode::MissingSome {
                return match &args[..] {
                    [min, names, ..] => {
                        walk_node_for_vars(min, keys) && collect_literal_key_names(names, keys)
                    }
                    // Fewer than two args: evaluates to [] without reading the context.
                    _ => args.iter().all(|arg| walk_node_for_vars(arg, keys)),
                };
            }
            // Walk all args
            for arg in args.iter() {
                if !walk_node_for_vars(arg, keys) {
                    return false;
                }
            }
            true
        }

        CompiledNode::CustomOperator(data) => {
            // Only operators known to read the context through their arguments (plus
            // fractional's implicit targetingKey / $flagd.flagKey, which are always
            // provided) can be analysed. Anything else may read any key.
            if !CONTEXT_SAFE_CUSTOM_OPERATORS.contains(&data.name.as_str()) {
                return false;
            }
            for arg in data.args.iter() {
                if !walk_node_for_vars(arg, keys) {
                    return false;
                }
            }
            true
        }

        CompiledNode::StructuredObject(data) => {
            for (_, field_node) in data.fields.iter() {
                if !walk_node_for_vars(field_node, keys) {
                    return false;
                }
            }
            true
        }

        // datalogic-rs 4.0.18: dedicated compiled var node (replaces BuiltinOperator { opcode: Var })
        CompiledNode::CompiledVar {
            segments,
            default_value,
            ..
        } => {
            // Segments are pre-split: var splits "a.b" into ["a", "b"], while val and
            // exists keep "a.b" as one literal key. The first segment is the
            // top-level context key either way.
            let Some(first) = segments.first() else {
                return false; // {"var": ""} — entire context access
            };
            insert_context_key(keys, &segment_key(first));
            if let Some(default) = default_value {
                if !walk_node_for_vars(default, keys) {
                    return false;
                }
            }
            true
        }

        // datalogic-rs 4.0.18: dedicated compiled exists node
        CompiledNode::CompiledExists(data) => {
            let Some(first) = data.segments.first() else {
                return false;
            };
            insert_context_key(keys, &segment_key(first));
            true
        }

        // datalogic-rs 4.0.18: split with pre-compiled regex — walk args only
        CompiledNode::CompiledSplitRegex(data) => {
            for arg in data.args.iter() {
                if !walk_node_for_vars(arg, keys) {
                    return false;
                }
            }
            true
        }

        // datalogic-rs 4.0.18: throw node — no variable references
        CompiledNode::CompiledThrow(_) => true,

        // Forward-compatibility: unknown future variants treated as needing full context.
        _ => false,
    }
}

/// Custom operators whose context reads are covered by walking their arguments.
///
/// `fractional` also reads `targetingKey` and `$flagd.flagKey` from the root
/// context when no bucketing key is given; both are always part of the
/// filtered context. `sem_ver` resolves `{"var": ...}` arguments, which are
/// walked like any other var node.
const CONTEXT_SAFE_CUSTOM_OPERATORS: &[&str] = &["fractional", "sem_ver"];

/// Returns the context key a path segment refers to.
fn segment_key(segment: &PathSegment) -> String {
    match segment {
        PathSegment::Field(f) | PathSegment::FieldOrIndex(f, _) => f.as_ref().to_string(),
        PathSegment::Index(i) => i.to_string(),
    }
}

/// Records a top-level context key as required.
///
/// `$flagd` is skipped: the evaluator injects it during enrichment, replacing
/// any user-supplied value. Keys that merely start with `$flagd` are user keys.
fn insert_context_key(keys: &mut HashSet<String>, key: &str) {
    if key != "$flagd" {
        keys.insert(key.to_string());
    }
}

/// Collects the key names passed to `missing` / `missing_some`.
///
/// The operators read dotted paths (`"user.tier"`) from the context, so the
/// top-level key is the first segment. Returns `false` if the names are not a
/// literal (string or array of strings) and are only known at runtime.
fn collect_literal_key_names(node: &CompiledNode, keys: &mut HashSet<String>) -> bool {
    let CompiledNode::Value { value } = node else {
        return false;
    };
    let mut insert = |path: &str| {
        // An empty path resolves to the whole context, which always exists.
        if path.is_empty() {
            return;
        }
        insert_context_key(keys, path.split('.').next().unwrap_or(path));
    };
    match value {
        JsonValue::String(path) => insert(path.as_str()),
        JsonValue::Array(items) => items.iter().filter_map(|v| v.as_str()).for_each(insert),
        // Other literals are ignored by the operators.
        _ => {}
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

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
        // A path built from literals only is constant-folded into a static path.
        assert_eq!(
            required_keys(json!({"var": {"cat": ["user", ".", "tier"]}})),
            keys(&["targetingKey", "user"])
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
    fn unknown_custom_operators_need_full_context() {
        assert_eq!(
            required_keys(json!({"if": [{"no_such_op": ["x"]}, "a", "b"]})),
            None
        );
    }

    fn context_keys(context: &Value) -> Vec<&str> {
        let mut keys: Vec<&str> = context
            .as_object()
            .unwrap()
            .keys()
            .map(String::as_str)
            .collect();
        keys.sort_unstable();
        keys
    }

    #[test]
    fn eval_context_keeps_only_required_keys() {
        let context = json!({"tier": "gold", "targetingKey": "u1", "other": [1, 2], "$flagd": 1});
        let required: Vec<String> = vec!["targetingKey".into(), "tier".into(), "absent".into()];

        let borrowed = FlagEvaluator::build_eval_context(
            "f",
            ContextArg::Borrowed(&context),
            Some(required.as_slice()),
        );
        let owned = FlagEvaluator::build_eval_context(
            "f",
            ContextArg::Owned(context.clone()),
            Some(required.as_slice()),
        );
        for built in [&borrowed, &owned] {
            assert_eq!(context_keys(built), vec!["$flagd", "targetingKey", "tier"]);
            assert_eq!(built["tier"], json!("gold"));
            assert_eq!(built["targetingKey"], json!("u1"));
            assert_eq!(built["$flagd"]["flagKey"], json!("f"));
        }
    }

    #[test]
    fn eval_context_without_required_keys_is_the_full_context() {
        let context = json!({"tier": "gold", "other": [1, 2]});
        let built = FlagEvaluator::build_eval_context("f", ContextArg::Borrowed(&context), None);
        assert_eq!(
            context_keys(&built),
            vec!["$flagd", "other", "targetingKey", "tier"]
        );
        assert_eq!(built["targetingKey"], json!(""));
    }

    #[test]
    fn eval_context_from_non_object_is_empty() {
        let required: Vec<String> = vec!["targetingKey".into()];
        for context in [Value::Null, json!([1, 2]), json!("tier")] {
            let built = FlagEvaluator::build_eval_context(
                "f",
                ContextArg::Borrowed(&context),
                Some(required.as_slice()),
            );
            assert_eq!(context_keys(&built), vec!["$flagd", "targetingKey"]);
            let built = FlagEvaluator::build_eval_context("f", ContextArg::Owned(context), None);
            assert_eq!(context_keys(&built), vec!["$flagd", "targetingKey"]);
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

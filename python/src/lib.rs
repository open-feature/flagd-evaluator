// pythonize::depythonize returns errors that auto-convert to PyErr via Into,
// which clippy flags as "useless conversion" when used with the ? operator.
#![allow(clippy::useless_conversion)]

use ::flagd_evaluator::limits::ContextSize;
use ::flagd_evaluator::{
    as_lossless_i64, ErrorCode, EvaluationResult, ResolutionReason, ValidationMode,
};
use pyo3::prelude::*;
use pyo3::types::PyDict;
use serde_json::{Map, Value};
use std::collections::{HashMap, HashSet};

/// The binding reports the core's FALLBACK (no variant, no value: the
/// caller's default applies) as DEFAULT, the reason flagd providers report.
fn report_fallback_as_default(mut result: EvaluationResult) -> EvaluationResult {
    if result.reason == ResolutionReason::Fallback {
        result.reason = ResolutionReason::Default;
    }
    result
}

/// FlagEvaluator - Stateful feature flag evaluator with host-side optimizations
///
/// This class maintains an internal state of feature flag configurations
/// and provides methods to evaluate flags against context data.
///
/// After `update_state()`, the evaluator caches:
/// - Pre-evaluated results for static/disabled flags (returned without calling Rust)
/// - Required context keys per flag (for filtered context serialization)
/// - Flag indices (for index-based evaluation that avoids flag key serialization)
///
/// Example:
///     >>> evaluator = FlagEvaluator()
///     >>> evaluator.update_state('{"flags": {"myFlag": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on"}}}')
///     >>> result = evaluator.evaluate_bool("myFlag", {}, False)
///     >>> print(result)
///     True
#[pyclass]
struct FlagEvaluator {
    /// Wrap the Rust FlagEvaluator directly
    inner: ::flagd_evaluator::FlagEvaluator,

    /// Cache of pre-evaluated results for static/disabled flags.
    /// These flags always return the same result regardless of context,
    /// so we skip the Rust evaluation call entirely.
    pre_evaluated_cache: HashMap<String, EvaluationResult>,

    /// Per-flag required context keys for host-side filtering.
    /// When present, only serialize these keys (plus $flagd enrichment and targetingKey)
    /// instead of the full context dict.
    required_context_keys: HashMap<String, HashSet<String>>,

    /// Flag key to numeric index mapping for evaluate_by_index_bin.
    /// Allows using O(1) Vec lookup on the Rust side instead of HashMap lookup.
    flag_indices: HashMap<String, u32>,

    /// Flag-set level metadata from the top-level "metadata" key in the config.
    flag_set_metadata: HashMap<String, serde_json::Value>,
}

/// Work prepared (while holding the GIL) for a single flag evaluation.
enum PreparedEvaluation {
    /// Result is already known (pre-evaluated static/disabled flag).
    Done(EvaluationResult),
    /// Filtered, pre-enriched context; evaluate by index when one is known.
    Filtered { index: Option<u32>, context: Value },
    /// Full context conversion; required keys unknown for this flag.
    Full(Value),
}

impl FlagEvaluator {
    /// Builds a filtered context Value containing only the required keys,
    /// plus $flagd enrichment and targetingKey.
    ///
    /// Only the values of the required keys are read from the Python dict and
    /// converted, so the cost is independent of the total context size.
    ///
    /// The filtered context is measured against the context limits while it
    /// is built, before `$flagd` and a default `targetingKey` are added: the
    /// same bytes a WASM host would send. The core does not measure a
    /// pre-enriched context again. `Err(message)` (INVALID_CONTEXT) when it is
    /// over the limits.
    fn build_filtered_context(
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        required_keys: &HashSet<String>,
    ) -> PyResult<Result<Value, String>> {
        let mut filtered = Map::new();
        let mut size = ContextSize::new();

        // Copy only the required keys from the original context
        for key in required_keys {
            if key.starts_with("$flagd") {
                continue;
            }
            if let Some(val) = context.get_item(key.as_str())? {
                let value: Value = pythonize::depythonize(&val)?;
                size.add_entry(key, &value);
                filtered.insert(key.clone(), value);
            }
        }

        // The caller's targetingKey is sent; a default one is not.
        if !filtered.contains_key("targetingKey") {
            if let Some(val) = context.get_item("targetingKey")? {
                let value: Value = pythonize::depythonize(&val)?;
                size.add_entry("targetingKey", &value);
                filtered.insert("targetingKey".to_string(), value);
            }
        }
        if let Err(message) = size.finish(&filtered) {
            return Ok(Err(message));
        }

        // Ensure targetingKey is always present (default to empty string)
        if !filtered.contains_key("targetingKey") {
            filtered.insert("targetingKey".to_string(), Value::String(String::new()));
        }

        // Add $flagd enrichment
        let timestamp = ::flagd_evaluator::get_current_time();
        let mut flagd_props = Map::new();
        flagd_props.insert("flagKey".to_string(), Value::String(flag_key.to_string()));
        flagd_props.insert("timestamp".to_string(), Value::Number(timestamp.into()));
        filtered.insert("$flagd".to_string(), Value::Object(flagd_props));

        Ok(Ok(Value::Object(filtered)))
    }

    /// Prepares an evaluation: checks the pre-evaluated cache first, then converts
    /// only the required context keys when they are known, falling back to a full
    /// context conversion otherwise. Requires the GIL (reads the Python dict).
    fn prepare(&self, flag_key: &str, context: &Bound<'_, PyDict>) -> PyResult<PreparedEvaluation> {
        // Fast path: return cached result for static/disabled flags
        // without touching the context at all.
        if let Some(cached) = self.pre_evaluated_cache.get(flag_key) {
            return Ok(PreparedEvaluation::Done(cached.clone()));
        }

        // Filtered path: only convert the context keys the targeting rule references
        if let Some(required_keys) = self.required_context_keys.get(flag_key) {
            let context = match Self::build_filtered_context(flag_key, context, required_keys)? {
                Ok(context) => context,
                Err(message) => {
                    return Ok(PreparedEvaluation::Done(EvaluationResult::error(
                        ErrorCode::InvalidContext,
                        message,
                    )))
                }
            };
            let index = self.flag_indices.get(flag_key).copied();
            return Ok(PreparedEvaluation::Filtered { index, context });
        }

        // Full path (no optimization data available for this flag)
        Ok(PreparedEvaluation::Full(pythonize::depythonize(
            context.as_any(),
        )?))
    }

    /// Runs the Rust evaluation for a prepared evaluation. Does not touch Python objects.
    fn run(&self, flag_key: &str, prepared: PreparedEvaluation) -> EvaluationResult {
        match prepared {
            PreparedEvaluation::Done(result) => result,
            // Index-based evaluation path (context already has $flagd)
            PreparedEvaluation::Filtered {
                index: Some(index),
                context,
            } => self.inner.evaluate_flag_by_index(index, context),
            // Pre-enriched evaluation (context already has $flagd)
            PreparedEvaluation::Filtered {
                index: None,
                context,
            } => self.inner.evaluate_flag_pre_enriched(flag_key, context),
            PreparedEvaluation::Full(context) => self.inner.evaluate_flag(flag_key, context),
        }
    }

    /// Evaluates a flag using the optimized path: pre-evaluated cache, filtered context,
    /// and index-based evaluation when possible. Falls back to full evaluation otherwise.
    fn evaluate_optimized(
        &self,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
    ) -> PyResult<EvaluationResult> {
        let prepared = self.prepare(flag_key, context)?;
        Ok(report_fallback_as_default(self.run(flag_key, prepared)))
    }

    /// Updates the host-side caches from an `UpdateStateResponse`.
    fn update_caches_from_response(&mut self, response: &::flagd_evaluator::UpdateStateResponse) {
        self.pre_evaluated_cache = response.pre_evaluated.as_ref().cloned().unwrap_or_default();
        self.required_context_keys = match &response.required_context_keys {
            Some(keys_map) => keys_map
                .iter()
                .map(|(k, v)| (k.clone(), v.iter().cloned().collect::<HashSet<String>>()))
                .collect(),
            None => HashMap::new(),
        };
        self.flag_indices = response.flag_indices.as_ref().cloned().unwrap_or_default();
    }
}

#[pymethods]
impl FlagEvaluator {
    /// Create a new FlagEvaluator instance
    ///
    /// Args:
    ///     permissive (bool, optional): If True, use permissive validation mode (accept invalid configs).
    ///                                   If False, use strict mode (reject invalid configs).
    ///                                   Defaults to False (strict mode).
    #[new]
    #[pyo3(signature = (permissive=false))]
    fn new(permissive: bool) -> Self {
        let mode = if permissive {
            ValidationMode::Permissive
        } else {
            ValidationMode::Strict
        };

        FlagEvaluator {
            inner: ::flagd_evaluator::FlagEvaluator::new(mode),
            pre_evaluated_cache: HashMap::new(),
            required_context_keys: HashMap::new(),
            flag_indices: HashMap::new(),
            flag_set_metadata: HashMap::new(),
        }
    }

    /// Update the flag configuration state.
    ///
    /// Accepts a JSON or YAML string. Format is auto-detected: strings starting
    /// with `{` are treated as JSON, everything else as YAML.
    ///
    /// Args:
    ///     config (str): Flag configuration in JSON or YAML format
    ///
    /// Returns:
    ///     dict: `success`, `error` (None on success) and `changedFlags` (a
    ///           list, empty when the configuration is rejected). An invalid
    ///           configuration does not raise: `success` is False and `error`
    ///           holds the message; the current configuration, host caches and
    ///           flag-set metadata keep serving.
    ///
    /// Raises:
    ///     ValueError: If the YAML cannot be parsed
    fn update_state(&mut self, py: Python, config: &str) -> PyResult<Py<PyAny>> {
        // Auto-detect format: JSON starts with '{', everything else is treated as YAML.
        let mut response = if config.trim_start().starts_with('{') {
            self.inner.update_state(config)
        } else {
            self.inner.update_state_from_yaml(config)
        }
        .map_err(|e| {
            PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                "Failed to update state: {}",
                e
            ))
        })?;

        // Only a successful update replaces the host caches and the flag-set
        // metadata: after a rejected one the core keeps its state, and so do we.
        if response.success {
            if let Some(pre_evaluated) = response.pre_evaluated.take() {
                response.pre_evaluated = Some(
                    pre_evaluated
                        .into_iter()
                        .map(|(key, result)| (key, report_fallback_as_default(result)))
                        .collect(),
                );
            }
            self.update_caches_from_response(&response);
            // The flag-set metadata without `$`-prefixed keys.
            self.flag_set_metadata = response
                .flag_set_metadata
                .take()
                .unwrap_or_default()
                .into_iter()
                .filter(|(key, _)| !key.starts_with('$'))
                .collect();
        }

        // The public result: success, error and changedFlags.
        let result = PyDict::new(py);
        result.set_item("success", response.success)?;
        result.set_item("error", response.error)?;
        let changed = if response.success {
            response.changed_flags.unwrap_or_default()
        } else {
            Vec::new()
        };
        result.set_item("changedFlags", changed)?;
        Ok(result.into_any().unbind())
    }

    /// Evaluate a feature flag
    ///
    /// Uses host-side optimizations when available:
    /// 1. Returns cached result for static/disabled flags (no Rust call)
    /// 2. Filters context to only required keys when possible
    /// 3. Uses index-based evaluation when both index and required keys are known
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///
    /// Returns:
    ///     dict: Evaluation result with value, variant, reason, and metadata
    fn evaluate(
        &self,
        py: Python,
        flag_key: String,
        context: &Bound<'_, PyDict>,
    ) -> PyResult<Py<PyAny>> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        // Convert result to Python dict
        pythonize::pythonize(py, &result)
            .map(|bound| bound.unbind())
            .map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert result: {}",
                    e
                ))
            })
    }

    /// Evaluate a boolean flag
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///     default_value (bool): Default value if evaluation fails
    ///
    /// Returns:
    ///     bool: The evaluated boolean value
    fn evaluate_bool(
        &self,
        flag_key: String,
        context: &Bound<'_, PyDict>,
        default_value: bool,
    ) -> PyResult<bool> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        if result.error_code.is_some() {
            return Ok(default_value);
        }

        match result.value {
            Value::Bool(b) => Ok(b),
            _ => Ok(default_value),
        }
    }

    /// Evaluate a string flag
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///     default_value (str): Default value if evaluation fails
    ///
    /// Returns:
    ///     str: The evaluated string value
    fn evaluate_string(
        &self,
        flag_key: String,
        context: &Bound<'_, PyDict>,
        default_value: String,
    ) -> PyResult<String> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        if result.error_code.is_some() {
            return Ok(default_value);
        }

        match result.value {
            Value::String(s) => Ok(s),
            _ => Ok(default_value),
        }
    }

    /// Evaluate an integer flag
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///     default_value (int): Default value if evaluation fails
    ///
    /// Returns:
    ///     int: The evaluated integer value
    fn evaluate_int(
        &self,
        flag_key: String,
        context: &Bound<'_, PyDict>,
        default_value: i64,
    ) -> PyResult<i64> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        if result.error_code.is_some() {
            return Ok(default_value);
        }

        // Lossless or the default: 2.0 is 2; 1.5, out-of-range values and
        // non-numbers are a type mismatch (the core's coercion rule).
        Ok(as_lossless_i64(&result.value).unwrap_or(default_value))
    }

    /// Evaluate a float flag
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///     default_value (float): Default value if evaluation fails
    ///
    /// Returns:
    ///     float: The evaluated float value
    fn evaluate_float(
        &self,
        flag_key: String,
        context: &Bound<'_, PyDict>,
        default_value: f64,
    ) -> PyResult<f64> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        if result.error_code.is_some() {
            return Ok(default_value);
        }

        match result.value {
            Value::Number(n) => Ok(n.as_f64().unwrap_or(default_value)),
            _ => Ok(default_value),
        }
    }

    /// The host-side caches built from the last successful update_state():
    /// `preEvaluated`, `requiredContextKeys` (sorted) and `flagIndices`.
    /// Diagnostics and tests only; not part of the public API.
    fn _host_caches(&self, py: Python) -> PyResult<Py<PyAny>> {
        let required: HashMap<&String, Vec<&String>> = self
            .required_context_keys
            .iter()
            .map(|(flag, keys)| {
                let mut keys: Vec<&String> = keys.iter().collect();
                keys.sort();
                (flag, keys)
            })
            .collect();
        let caches = serde_json::json!({
            "preEvaluated": self.pre_evaluated_cache,
            "requiredContextKeys": required,
            "flagIndices": self.flag_indices,
        });
        pythonize::pythonize(py, &caches)
            .map(|bound| bound.unbind())
            .map_err(|e| PyErr::new::<pyo3::exceptions::PyValueError, _>(e.to_string()))
    }

    /// Get the flag-set metadata of the current configuration.
    ///
    /// Returns:
    ///     dict: A copy of the flag-set metadata without `$`-prefixed keys: empty
    ///           before the first successful update_state(), and replaced only by
    ///           a successful one.
    fn get_flag_set_metadata(&self, py: Python) -> PyResult<Py<PyAny>> {
        pythonize::pythonize(py, &self.flag_set_metadata)
            .map(|bound| bound.unbind())
            .map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert metadata: {}",
                    e
                ))
            })
    }
}

/// Evaluate targeting rules (JSON Logic) against context data.
///
/// This is a helper function for the flagd provider to evaluate targeting rules.
/// For general flag evaluation, use the FlagEvaluator class instead.
///
/// Args:
///     targeting (dict): JSON Logic targeting rules
///     context (dict): Evaluation context data
///
/// Returns:
///     dict: Evaluation result with 'success', 'result', and optional 'error' fields
#[pyfunction]
fn evaluate_targeting(
    py: Python,
    targeting: &Bound<'_, PyDict>,
    context: &Bound<'_, PyDict>,
) -> PyResult<Py<PyAny>> {
    use ::flagd_evaluator::operators;

    // Convert Python dicts to JSON values
    let targeting_value: Value = pythonize::depythonize(targeting.as_any()).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!("Failed to parse targeting: {}", e))
    })?;

    let context_value: Value = pythonize::depythonize(context.as_any()).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!("Failed to parse context: {}", e))
    })?;

    // Convert to JSON strings for evaluation
    let targeting_str = serde_json::to_string(&targeting_value).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
            "Failed to serialize targeting: {}",
            e
        ))
    })?;

    let context_str = serde_json::to_string(&context_value).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
            "Failed to serialize context: {}",
            e
        ))
    })?;

    // Evaluate using JSON Logic with custom operators
    let logic = operators::create_evaluator();
    let result_dict = PyDict::new(py);

    match logic.evaluate_json(&targeting_str, &context_str) {
        Ok(result) => {
            result_dict.set_item("success", true)?;
            // Convert result back to Python
            let py_result = pythonize::pythonize(py, &result).map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert result: {}",
                    e
                ))
            })?;
            result_dict.set_item("result", py_result)?;
        }
        Err(e) => {
            result_dict.set_item("success", false)?;
            result_dict.set_item("result", py.None())?;
            result_dict.set_item("error", format!("{}", e))?;
        }
    }

    Ok(result_dict.into())
}

/// flagd_evaluator - Feature flag evaluation
///
/// This module provides native Python bindings for the flagd-evaluator library,
/// offering high-performance feature flag evaluation.
#[pymodule]
fn flagd_evaluator(m: &Bound<'_, PyModule>) -> PyResult<()> {
    m.add_class::<FlagEvaluator>()?;
    m.add_function(wrap_pyfunction!(evaluate_targeting, m)?)?;
    Ok(())
}

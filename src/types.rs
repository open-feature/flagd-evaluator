//! Evaluation result types for feature flag evaluation.
//!
//! This module provides the data structures for representing evaluation results
//! according to the flagd provider specification.

use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::HashMap;

/// The reason for the evaluation result.
///
/// The reasons and their meaning match the flagd-api (`github.com/open-feature/flagd/api`):
///
/// | Reason | When |
/// |---|---|
/// | `STATIC` | no targeting, the default variant is used |
/// | `TARGETING_MATCH` | targeting selected a variant |
/// | `DEFAULT` | targeting returned `null`, the default variant is used |
/// | `FALLBACK` | no variant: the flag has no default variant and targeting (if any) selected none; no value, the caller's code default applies |
/// | `DISABLED` | the flag is disabled |
/// | `ERROR` | an error, with an [`ErrorCode`]: flag not found (`FLAG_NOT_FOUND`), a variant that is not in `variants`, a type mismatch, a targeting error |
///
/// A `resolve` targeting result may replace the reason with a free-form one
/// ([`ResolutionReason::Custom`]).
#[derive(Debug, Clone, PartialEq)]
pub enum ResolutionReason {
    /// The resolved value is the default variant of a flag without targeting.
    Static,
    /// The resolved value is the default variant because targeting returned `null`.
    Default,
    /// The resolved value is the result of a successful targeting rule match.
    TargetingMatch,
    /// The flag is disabled.
    Disabled,
    /// An error occurred; the result's [`ErrorCode`] says which (an unknown
    /// flag is `FLAG_NOT_FOUND`).
    Error,
    /// No variant could be determined: the flag has no default variant and
    /// targeting (if any) selected none. The result has no value and no
    /// variant; the caller uses its code default (see
    /// [`EvaluationResult::no_variant`]).
    Fallback,
    /// The reason a targeting rule gave with `resolve`, passed through as
    /// is. It never changes the outcome, even when it is spelled like a
    /// standard reason (`Custom("DISABLED")` is a successful result): the
    /// value, variant and error code don't depend on it.
    Custom(String),
}

impl ResolutionReason {
    /// The reason as it is serialized: `STATIC`, `DEFAULT`, ..., or the
    /// custom reason's text.
    pub fn as_str(&self) -> &str {
        match self {
            ResolutionReason::Static => "STATIC",
            ResolutionReason::Default => "DEFAULT",
            ResolutionReason::TargetingMatch => "TARGETING_MATCH",
            ResolutionReason::Disabled => "DISABLED",
            ResolutionReason::Error => "ERROR",
            ResolutionReason::Fallback => "FALLBACK",
            ResolutionReason::Custom(reason) => reason,
        }
    }
}

impl Serialize for ResolutionReason {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(self.as_str())
    }
}

/// The standard names become their variants and any other text
/// [`ResolutionReason::Custom`], so a custom reason spelled like a standard
/// one doesn't round-trip: compare serialized reasons as strings.
impl<'de> Deserialize<'de> for ResolutionReason {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        let reason = String::deserialize(deserializer)?;
        Ok(match reason.as_str() {
            "STATIC" => ResolutionReason::Static,
            "DEFAULT" => ResolutionReason::Default,
            "TARGETING_MATCH" => ResolutionReason::TargetingMatch,
            "DISABLED" => ResolutionReason::Disabled,
            "ERROR" => ResolutionReason::Error,
            "FALLBACK" => ResolutionReason::Fallback,
            _ => ResolutionReason::Custom(reason),
        })
    }
}

/// Error codes matching the flagd provider specification.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "SCREAMING_SNAKE_CASE")]
pub enum ErrorCode {
    /// The flag key was not found in the configuration.
    FlagNotFound,
    /// Error parsing or evaluating the targeting rule.
    ParseError,
    /// The evaluated type does not match the expected type.
    TypeMismatch,
    /// Generic evaluation error.
    General,
    /// The evaluation context is invalid: larger than the limit (measured on
    /// the bytes the host sends, after filtering).
    InvalidContext,
}

/// The result of a feature flag evaluation.
///
/// This structure matches the flagd provider specification for evaluation results.
/// See: <https://flagd.dev/reference/specifications/providers/#evaluation-results>
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EvaluationResult {
    /// The resolved value of the flag.
    pub value: Value,

    /// The variant name that was selected (if applicable).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub variant: Option<String>,

    /// The reason for the resolution.
    pub reason: ResolutionReason,

    /// Error code if an error occurred.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error_code: Option<ErrorCode>,

    /// Error message if an error occurred.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error_message: Option<String>,

    /// Optional metadata associated with the flag.
    ///
    /// This is a merged representation of flag-set metadata (from the root level of the
    /// configuration) and flag-level metadata (from the specific flag definition), with
    /// flag-level metadata taking priority over flag-set metadata when keys conflict.
    ///
    /// Metadata is returned on a "best effort" basis:
    /// - For successful evaluations: both flag-set and flag metadata are merged
    /// - For disabled flags: both flag-set and flag metadata are merged
    /// - For missing flags (FLAG_NOT_FOUND): only flag-set metadata is returned
    /// - For error cases: metadata is omitted
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flag_metadata: Option<HashMap<String, Value>>,
}

impl EvaluationResult {
    /// Creates a successful static evaluation result.
    ///
    /// Used when no targeting rules exist and the default variant is used.
    pub fn static_result(value: Value, variant: String) -> Self {
        Self {
            value,
            variant: Some(variant),
            reason: ResolutionReason::Static,
            error_code: None,
            error_message: None,
            flag_metadata: None,
        }
    }

    /// Creates a successful default evaluation result.
    ///
    /// Used when targeting rules exist but didn't match, falling back to default variant.
    pub fn default_result(value: Value, variant: String) -> Self {
        Self {
            value,
            variant: Some(variant),
            reason: ResolutionReason::Default,
            error_code: None,
            error_message: None,
            flag_metadata: None,
        }
    }

    /// Creates a successful targeting match evaluation result.
    ///
    /// Used when targeting rules are evaluated and successfully match.
    pub fn targeting_match(value: Value, variant: String) -> Self {
        Self {
            value,
            variant: Some(variant),
            reason: ResolutionReason::TargetingMatch,
            error_code: None,
            error_message: None,
            flag_metadata: None,
        }
    }

    /// Creates a disabled flag evaluation result.
    pub fn disabled(value: Value, variant: String) -> Self {
        Self {
            value,
            variant: Some(variant),
            reason: ResolutionReason::Disabled,
            error_code: None,
            error_message: None,
            flag_metadata: None,
        }
    }

    /// Creates an error evaluation result.
    pub fn error(error_code: ErrorCode, error_message: impl Into<String>) -> Self {
        Self {
            value: Value::Null,
            variant: None,
            reason: ResolutionReason::Error,
            error_code: Some(error_code),
            error_message: Some(error_message.into()),
            flag_metadata: None,
        }
    }

    /// Creates a flag not found result: reason ERROR, error code FLAG_NOT_FOUND.
    pub fn flag_not_found(flag_key: &str) -> Self {
        Self {
            value: Value::Null,
            variant: None,
            reason: ResolutionReason::Error,
            error_code: Some(ErrorCode::FlagNotFound),
            error_message: Some(format!("Flag '{}' not found in configuration", flag_key)),
            flag_metadata: None,
        }
    }

    /// Creates a result without a variant, for a flag without a default
    /// variant whose targeting (if any) did not select one: reason FALLBACK,
    /// value `null`, no error. The caller uses its code default, as the flagd
    /// spec requires (flag definitions: `defaultVariant` may be null or
    /// omitted, in which case the code default is used).
    pub fn no_variant() -> Self {
        Self {
            value: Value::Null,
            variant: None,
            reason: ResolutionReason::Fallback,
            error_code: None,
            error_message: None,
            flag_metadata: None,
        }
    }

    /// Sets the flag metadata for this result.
    pub fn with_metadata(mut self, metadata: HashMap<String, Value>) -> Self {
        self.flag_metadata = Some(metadata);
        self
    }

    /// Serializes the result to a JSON string.
    pub fn to_json_string(&self) -> String {
        serde_json::to_string(self).unwrap_or_else(|e| {
            format!(
                r#"{{"value":null,"reason":"ERROR","errorCode":"GENERAL","errorMessage":"Serialization failed: {}"}}"#,
                e
            )
        })
    }
}

/// The `i64` a JSON number stands for exactly: an integer in the `i64`
/// range, or a float with an integral value inside it. `None` otherwise.
///
/// The integer half of the typed-evaluation coercion rule (ARCHITECTURE.md,
/// "Coercion rule"): lossless or not at all, never truncated or saturated.
/// `2.0` is `2`; `1.5`, values outside the `i64` range and non-numbers are `None`.
pub fn as_lossless_i64(value: &Value) -> Option<i64> {
    // 2^63 as f64: the exclusive upper bound of i64.
    const TWO_POW_63: f64 = 9_223_372_036_854_775_808.0;
    if let Some(i) = value.as_i64() {
        return Some(i);
    }
    if !value.is_f64() {
        // A u64 above i64::MAX, or not a number at all.
        return None;
    }
    let f = value.as_f64()?;
    if f.is_finite() && f.fract() == 0.0 && (-TWO_POW_63..TWO_POW_63).contains(&f) {
        Some(f as i64)
    } else {
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn test_static_result() {
        let result = EvaluationResult::static_result(json!(true), "on".to_string());
        assert_eq!(result.value, json!(true));
        assert_eq!(result.variant, Some("on".to_string()));
        assert_eq!(result.reason, ResolutionReason::Static);
        assert!(result.error_code.is_none());
    }

    #[test]
    fn test_default_result() {
        let result = EvaluationResult::default_result(json!(false), "off".to_string());
        assert_eq!(result.value, json!(false));
        assert_eq!(result.variant, Some("off".to_string()));
        assert_eq!(result.reason, ResolutionReason::Default);
    }

    #[test]
    fn test_targeting_match() {
        let result = EvaluationResult::targeting_match(json!("value"), "variant".to_string());
        assert_eq!(result.value, json!("value"));
        assert_eq!(result.variant, Some("variant".to_string()));
        assert_eq!(result.reason, ResolutionReason::TargetingMatch);
    }

    #[test]
    fn test_disabled() {
        let result = EvaluationResult::disabled(json!(null), "default".to_string());
        assert_eq!(result.value, json!(null));
        assert_eq!(result.reason, ResolutionReason::Disabled);
    }

    #[test]
    fn test_error() {
        let result = EvaluationResult::error(ErrorCode::ParseError, "Invalid rule");
        assert_eq!(result.value, Value::Null);
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::ParseError));
        assert_eq!(result.error_message, Some("Invalid rule".to_string()));
    }

    #[test]
    fn test_flag_not_found() {
        let result = EvaluationResult::flag_not_found("missing-flag");
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
        assert!(result.error_message.unwrap().contains("missing-flag"));
    }

    #[test]
    fn test_no_variant() {
        let result = EvaluationResult::no_variant();
        assert_eq!(result.reason, ResolutionReason::Fallback);
        assert_eq!(result.value, Value::Null);
        assert!(result.variant.is_none());
        assert!(result.error_code.is_none());
    }

    #[test]
    fn test_with_metadata() {
        let mut metadata = HashMap::new();
        metadata.insert("key".to_string(), json!("value"));

        let result =
            EvaluationResult::static_result(json!(true), "on".to_string()).with_metadata(metadata);
        assert!(result.flag_metadata.is_some());
        assert_eq!(
            result.flag_metadata.unwrap().get("key"),
            Some(&json!("value"))
        );
    }

    #[test]
    fn test_to_json_string() {
        let result = EvaluationResult::static_result(json!(42), "variant".to_string());
        let json_str = result.to_json_string();
        assert!(json_str.contains("\"value\":42"));
        assert!(json_str.contains("\"variant\":\"variant\""));
        assert!(json_str.contains("\"reason\":\"STATIC\""));
    }

    #[test]
    fn test_all_error_codes_serialize() {
        let error_codes = vec![
            ErrorCode::FlagNotFound,
            ErrorCode::ParseError,
            ErrorCode::TypeMismatch,
            ErrorCode::General,
            ErrorCode::InvalidContext,
        ];

        for error_code in error_codes {
            let result = EvaluationResult::error(error_code.clone(), "test error");
            let json_str = result.to_json_string();
            let parsed: Value = serde_json::from_str(&json_str).unwrap();

            assert_eq!(parsed["reason"], "ERROR");
            assert!(parsed["errorCode"].is_string());
        }
    }

    #[test]
    fn test_all_resolution_reasons_serialize() {
        let test_cases = vec![
            (
                EvaluationResult::static_result(json!(true), "on".to_string()),
                "STATIC",
            ),
            (
                EvaluationResult::default_result(json!(false), "off".to_string()),
                "DEFAULT",
            ),
            (
                EvaluationResult::targeting_match(json!(false), "off".to_string()),
                "TARGETING_MATCH",
            ),
            (
                EvaluationResult::disabled(json!(null), "default".to_string()),
                "DISABLED",
            ),
            (
                EvaluationResult::error(ErrorCode::General, "error"),
                "ERROR",
            ),
            (EvaluationResult::flag_not_found("test"), "ERROR"),
            (EvaluationResult::no_variant(), "FALLBACK"),
        ];

        for (result, expected_reason) in test_cases {
            let json_str = result.to_json_string();
            let parsed: Value = serde_json::from_str(&json_str).unwrap();
            assert_eq!(parsed["reason"], expected_reason);
        }
    }

    #[test]
    fn custom_reasons_serialize_as_their_text() {
        let reason = ResolutionReason::Custom("ALLOWLIST".into());
        assert_eq!(serde_json::to_value(&reason).unwrap(), json!("ALLOWLIST"));
        let back: ResolutionReason = serde_json::from_value(json!("ALLOWLIST")).unwrap();
        assert_eq!(back, reason);
        let standard: ResolutionReason = serde_json::from_value(json!("DISABLED")).unwrap();
        assert_eq!(standard, ResolutionReason::Disabled);
        assert_eq!(
            serde_json::to_value(ResolutionReason::Custom("DISABLED".into())).unwrap(),
            json!("DISABLED")
        );
        assert_ne!(
            ResolutionReason::Custom("DISABLED".into()),
            ResolutionReason::Disabled
        );
    }
}

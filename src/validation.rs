//! JSON Schema validation for feature flag configurations.
//!
//! This module provides validation of flag configurations against the official
//! flagd JSON schema from https://github.com/open-feature/flagd-schemas.

use boon::{Compiler, SchemaIndex, Schemas};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::cell::RefCell;

/// The embedded JSON Schema for flag definitions.
///
/// This schema is loaded from the official flagd-schemas repository at build time.
const FLAGS_SCHEMA: &str = include_str!("../schemas/flags.json");

/// The embedded JSON Schema for targeting rules.
///
/// This schema is referenced by the flags schema.
const TARGETING_SCHEMA: &str = include_str!("../schemas/targeting.json");

/// Fallback error JSON when serialization fails.
const VALIDATION_RESULT_FALLBACK: &str =
    r#"{"valid":false,"errors":[{"path":"","message":"Failed to serialize validation result"}]}"#;

/// Cached compiled schema data for boon
struct CompiledSchema {
    schemas: Schemas,
    schema_index: SchemaIndex,
}

thread_local! {
    /// Thread-local cached compiled schema.
    ///
    /// In WASM environments, there's a single thread, so we use RefCell for
    /// interior mutability without the overhead of multi-threading primitives.
    static COMPILED_SCHEMA: RefCell<Option<CompiledSchema>> = const { RefCell::new(None) };
}

/// Represents a validation error with location and message information.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ValidationError {
    /// The JSON path where the error occurred (e.g., "/flags/myFlag/state")
    pub path: String,
    /// A human-readable description of the validation error
    pub message: String,
}

impl ValidationError {
    /// Creates a new validation error.
    pub fn new(path: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            path: path.into(),
            message: message.into(),
        }
    }
}

/// Represents the result of schema validation.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ValidationResult {
    /// Whether the validation succeeded
    pub valid: bool,
    /// List of validation errors (empty if valid)
    pub errors: Vec<ValidationError>,
}

impl ValidationResult {
    /// Creates a successful validation result.
    pub fn success() -> Self {
        Self {
            valid: true,
            errors: Vec::new(),
        }
    }

    /// Creates a failed validation result with errors.
    pub fn failure(errors: Vec<ValidationError>) -> Self {
        Self {
            valid: false,
            errors,
        }
    }

    /// Converts the validation result to a JSON string.
    pub fn to_json_string(&self) -> String {
        serde_json::to_string(self).unwrap_or_else(|_| VALIDATION_RESULT_FALLBACK.to_string())
    }
}

/// Gets or compiles the JSON schema validator.
///
/// The validator is compiled once per thread and cached for subsequent use.
/// In WASM environments (single-threaded), this effectively caches it globally.
fn get_compiled_schema() -> Result<(), String> {
    COMPILED_SCHEMA.with(|schema| {
        let mut schema_ref = schema.borrow_mut();

        // If already compiled, return early
        if schema_ref.is_some() {
            return Ok(());
        }

        // Parse the schemas
        let schema_value: Value = serde_json::from_str(FLAGS_SCHEMA)
            .map_err(|e| format!("Failed to parse flags schema: {}", e))?;

        let targeting_schema_value: Value = serde_json::from_str(TARGETING_SCHEMA)
            .map_err(|e| format!("Failed to parse targeting schema: {}", e))?;

        // Create schemas storage and compiler
        let mut schemas = Schemas::new();
        let mut compiler = Compiler::new();

        // Add targeting schema as a resource
        // The flags schema references "./targeting.json", which relative to
        // "http://example.com/schema" becomes "http://example.com/targeting.json"
        compiler
            .add_resource("http://example.com/targeting.json", targeting_schema_value)
            .map_err(|e| format!("Failed to add targeting schema resource: {}", e))?;

        // Add and compile the main flags schema
        compiler
            .add_resource("http://example.com/schema", schema_value.clone())
            .map_err(|e| format!("Failed to add flags schema resource: {}", e))?;

        // `flagdConfig`, not the document root (`providerConfig`): the same
        // configuration with `flags` as an object or an array of flags with a
        // `key` (flagd ADR "Support for Duplicate Flag Keys", #278). Providers
        // behind flagd-proxy receive flagd's configurations as they are.
        let schema_index = compiler
            .compile(
                "http://example.com/schema#/definitions/flagdConfig",
                &mut schemas,
            )
            .map_err(|e| format!("Failed to compile flags schema: {}", e))?;

        *schema_ref = Some(CompiledSchema {
            schemas,
            schema_index,
        });
        Ok(())
    })
}

/// Validates using the cached schema.
fn validate_with_schema(config: &Value) -> Result<(), Vec<ValidationError>> {
    COMPILED_SCHEMA.with(|schema| {
        let schema_ref = schema.borrow();
        let compiled = schema_ref
            .as_ref()
            .ok_or_else(|| vec![ValidationError::new("", "Schema not initialized")])?;

        // Validate the instance against the compiled schema
        // Note: boon's API is schemas.validate(instance, schema_index)
        match compiled.schemas.validate(config, compiled.schema_index) {
            Ok(_) => Ok(()),
            Err(e) => {
                // Convert boon ValidationError to our ValidationError format
                // Boon returns a single ValidationError that may contain nested causes
                let mut errors = Vec::new();

                // Add the main error
                errors.push(ValidationError::new(
                    e.instance_location.to_string(),
                    format!("{}", e.kind),
                ));

                // Add any nested causes
                for cause in &e.causes {
                    errors.push(ValidationError::new(
                        cause.instance_location.to_string(),
                        format!("{}", cause.kind),
                    ));
                }

                Err(errors)
            }
        }
    })
}

/// Validates a JSON configuration string against the flagd schema.
///
/// # Arguments
///
/// * `json_str` - The JSON configuration string to validate
///
/// # Returns
///
/// Returns `Ok(())` if validation succeeds, or `Err(ValidationResult)` with detailed
/// error information if validation fails.
///
/// # Example
///
/// ```
/// use flagd_evaluator::validation::validate_flags_config;
///
/// let config = r#"{
///     "flags": {
///         "myFlag": {
///             "state": "ENABLED",
///             "variants": {"on": true, "off": false},
///             "defaultVariant": "on"
///         }
///     }
/// }"#;
///
/// let result = validate_flags_config(config);
/// assert!(result.is_ok());
/// ```
pub fn validate_flags_config(json_str: &str) -> Result<(), ValidationResult> {
    // Valid configurations are checked flag by flag; anything else is
    // validated as one document below, which also reports the errors.
    if validate_flag_by_flag(json_str).is_some() {
        return Ok(());
    }
    validate_document(json_str)
}

/// Validates the configuration as one document.
fn validate_document(json_str: &str) -> Result<(), ValidationResult> {
    // First, try to parse the JSON
    let config: Value = match serde_json::from_str(json_str) {
        Ok(v) => v,
        Err(e) => {
            let error = ValidationError::new("", format!("Invalid JSON: {}", e));
            return Err(ValidationResult::failure(vec![error]));
        }
    };

    // Ensure the schema is compiled (cached after first use)
    if let Err(e) = get_compiled_schema() {
        let error = ValidationError::new("", e);
        return Err(ValidationResult::failure(vec![error]));
    }

    // Validate the configuration using the cached schema
    validate_with_schema(&config).map_err(ValidationResult::failure)
}

/// Validates a configuration with `flags` as an object flag by flag, so the
/// document is never materialised as one `serde_json::Value` (~20x the size
/// of the JSON text, the high-water mark of a load; #277).
///
/// The `flagsMap` schema constrains each property on its own (pattern and
/// `additionalProperties`), so the document is valid when the document
/// without its flags (`"flags": {}`) is valid and every
/// `{"flags": {key: flag}}` is. `Some(())` when valid; `None` when the
/// configuration is invalid or not of this shape (e.g. `flags` as an array):
/// the caller then validates the whole document, for the same errors.
///
/// One difference from validating the whole document: a configuration
/// nested exactly 128 levels deep (the `MAX_JSON_DEPTH` limit, checked
/// before) is accepted, where parsing it as one `Value` hit serde_json's
/// recursion limit. Each flag's document is shallower, so it parses; the
/// documented limit and permissive mode accepted it already.
fn validate_flag_by_flag(json_str: &str) -> Option<()> {
    use serde_json::value::RawValue;
    use serde_json::Map;
    use std::collections::BTreeMap;

    get_compiled_schema().ok()?;
    if !json_str.trim_start().starts_with('{') {
        return None;
    }
    // Duplicate keys: the last one wins, as in a `serde_json::Value`.
    let mut top: BTreeMap<String, &RawValue> = serde_json::from_str(json_str).ok()?;
    let flags = top.remove("flags")?;
    if !flags.get().trim_start().starts_with('{') {
        return None;
    }
    let mut skeleton = Map::new();
    for (key, raw) in top {
        skeleton.insert(key, serde_json::from_str(raw.get()).ok()?);
    }
    skeleton.insert("flags".into(), Value::Object(Map::new()));
    validate_with_schema(&Value::Object(skeleton)).ok()?;

    let flags: BTreeMap<String, &RawValue> = serde_json::from_str(flags.get()).ok()?;
    for (key, raw) in flags {
        let mut one = Map::new();
        one.insert(key, serde_json::from_str(raw.get()).ok()?);
        let mut doc = Map::new();
        doc.insert("flags".into(), Value::Object(one));
        validate_with_schema(&Value::Object(doc)).ok()?;
    }
    Some(())
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Flag-by-flag validation accepts exactly the configurations the
    /// whole-document validation accepts (#277).
    /// Nested exactly 128 levels (`MAX_JSON_DEPTH`): too deep for serde_json
    /// as one document, accepted flag by flag (#296). Within the documented
    /// limit, so valid, as in permissive mode.
    fn flag_by_flag_accepts_the_depth_limit() {
        // Validation recurses per level: unoptimized frames need more than a
        // test thread's default stack.
        std::thread::Builder::new()
            .stack_size(64 << 20)
            .spawn(|| {
                let rule = format!(
                    "{}{{\"var\":\"x\"}}{}",
                    r#"{"!!":["#.repeat(62),
                    "]}".repeat(62)
                );
                let at_limit = format!(
                    r#"{{"flags":{{"f":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{rule}}}}}}}"#
                );
                assert!(crate::limits::check_json_depth(&at_limit).is_ok());
                assert!(validate_document(&at_limit).is_err(), "whole document");
                assert!(validate_flag_by_flag(&at_limit).is_some(), "flag by flag");
                assert!(validate_flags_config(&at_limit).is_ok());
                // One level deeper is rejected by the depth limit, as before.
                let over = at_limit.replacen(r#"{"!!":["#, r#"{"!!":[{"!!":["#, 1).replacen("]}", "]}]}", 1);
                assert!(crate::limits::check_json_depth(&over).is_err());
            })
            .unwrap()
            .join()
            .unwrap();
    }

    #[test]
    fn flag_by_flag_matches_whole_document() {
        let flag =
            r#"{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}"#;
        let mut configs: Vec<String> = vec![
            format!(r#"{{"flags":{{"a":{flag}}}}}"#),
            format!(
                r#"{{"flags":{{"a":{flag},"b":{flag}}},"metadata":{{"flagSetId":"x","n":1}}}}"#
            ),
            format!(r#"{{"flags":{{"a":{flag}}},"metadata":{{"bad":{{"nested":1}}}}}}"#),
            format!(r#"{{"flags":{{"a":{flag}}},"metadata":{{"flagSetId":1}}}}"#),
            format!(r#"{{"flags":{{"":{flag}}}}}"#),
            format!(
                r#"{{"flags":{{"
":{flag}}}}}"#
            ),
            format!(r#"{{"flags":{{"a":{flag},"b":{{"state":"ON","variants":{{}}}}}}}}"#),
            format!(
                r#"{{"flags":{{"a":{flag}}},"$evaluators":{{"r":{{"in":["@x",{{"var":"email"}}]}}}}}}"#
            ),
            format!(r#"{{"flags":{{"a":{flag}}},"$evaluators":{{"":true}}}}"#),
            format!(r#"{{"flags":{{"a":{flag}}},"$evaluators":[]}}"#),
            format!(
                r#"{{"flags":{{"a":{{"state":"ENABLED","variants":{{"on":1}},"defaultVariant":"on"}},"a":{flag}}}}}"#
            ),
            format!(
                r#"{{"flags":[{{"key":"a",{}}}]}}"#,
                &flag[1..flag.len() - 1]
            ),
            format!(r#"{{"flags":[{flag}]}}"#),
            r#"{"flags":{}}"#.to_string(),
            r#"{"flags":null}"#.to_string(),
            r#"{"flags":{"a":1}}"#.to_string(),
            r#"{}"#.to_string(),
            r#"[]"#.to_string(),
            r#"{"flags":{"a":"#.to_string(),
        ];
        let dir = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("testbed/flags");
        if let Ok(entries) = std::fs::read_dir(dir) {
            for entry in entries.flatten() {
                if entry.path().extension().is_some_and(|e| e == "json") {
                    configs.push(std::fs::read_to_string(entry.path()).unwrap());
                }
            }
        }
        for config in &configs {
            let whole = validate_document(config).is_ok();
            let by_flag = validate_flag_by_flag(config).is_some();
            if config.contains("\"flags\":{") || config.contains("\"flags\": {") {
                assert_eq!(by_flag, whole, "{config}");
            } else {
                assert!(!by_flag || whole, "{config}");
            }
            assert_eq!(validate_flags_config(config).is_ok(), whole, "{config}");
        }
        // The one difference: a configuration at the depth limit.
        flag_by_flag_accepts_the_depth_limit();
    }

    #[test]
    fn test_valid_configuration() {
        let config = r#"{
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "on"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        if let Err(ref e) = result {
            eprintln!("Validation failed: {}", e.to_json_string());
        }
        assert!(result.is_ok());
    }

    #[test]
    fn test_missing_required_fields() {
        let config = r#"{
            "flags": {
                "badFlag": {
                    "state": "ENABLED"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_err());

        let validation_result = result.unwrap_err();
        assert!(!validation_result.valid);
        assert!(!validation_result.errors.is_empty());
    }

    #[test]
    fn test_invalid_state_value() {
        let config = r#"{
            "flags": {
                "badFlag": {
                    "state": "INVALID_STATE",
                    "variants": {
                        "on": true
                    },
                    "defaultVariant": "on"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_err());

        let validation_result = result.unwrap_err();
        assert!(!validation_result.valid);
        assert!(!validation_result.errors.is_empty());
    }

    #[test]
    fn test_missing_flags_field() {
        let config = r#"{
            "other": "data"
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_err());

        let validation_result = result.unwrap_err();
        assert!(!validation_result.valid);
        assert!(!validation_result.errors.is_empty());
    }

    #[test]
    fn test_invalid_json() {
        let config = "not valid json";

        let result = validate_flags_config(config);
        assert!(result.is_err());

        let validation_result = result.unwrap_err();
        assert!(!validation_result.valid);
        assert_eq!(validation_result.errors.len(), 1);
        assert!(validation_result.errors[0].message.contains("Invalid JSON"));
    }

    #[test]
    fn test_mixed_variant_types_in_boolean_flag() {
        // Boolean flags should only have boolean variants
        let config = r#"{
            "flags": {
                "badFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": "false"
                    },
                    "defaultVariant": "on"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_err());
    }

    #[test]
    fn test_valid_string_flag() {
        let config = r#"{
            "flags": {
                "colorFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "red": "crimson",
                        "blue": "azure"
                    },
                    "defaultVariant": "red"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_ok());
    }

    #[test]
    fn test_valid_number_flag() {
        let config = r#"{
            "flags": {
                "numFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "small": 10,
                        "large": 100
                    },
                    "defaultVariant": "small"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_ok());
    }

    #[test]
    fn test_valid_object_flag() {
        let config = r#"{
            "flags": {
                "objFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "config1": {"timeout": 30},
                        "config2": {"timeout": 60}
                    },
                    "defaultVariant": "config1"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_ok());
    }

    #[test]
    fn test_valid_flag_with_targeting() {
        let config = r#"{
            "flags": {
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "email"}, "admin@example.com"]},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_ok());
    }

    #[test]
    fn test_valid_flag_with_metadata() {
        let config = r#"{
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "on",
                    "metadata": {
                        "description": "A test flag"
                    }
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_ok());
    }

    #[test]
    fn test_empty_variants() {
        let config = r#"{
            "flags": {
                "badFlag": {
                    "state": "ENABLED",
                    "variants": {},
                    "defaultVariant": "on"
                }
            }
        }"#;

        let result = validate_flags_config(config);
        assert!(result.is_err());
    }

    #[test]
    fn test_validation_result_serialization() {
        let result = ValidationResult::success();
        let json = result.to_json_string();
        assert!(json.contains("\"valid\":true"));

        let errors = vec![ValidationError::new(
            "/flags/myFlag",
            "Missing required field",
        )];
        let result = ValidationResult::failure(errors);
        let json = result.to_json_string();
        assert!(json.contains("\"valid\":false"));
        assert!(json.contains("Missing required field"));
    }
}

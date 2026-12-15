//! JSON Schema validation for feature flag configurations.
//!
//! This module provides validation of flag configurations against the official
//! flagd JSON schema from <https://github.com/open-feature/flagd-schemas>.

use crate::limits::{rule_depth_exceeds, MAX_RULE_DEPTH};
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
    /// `targeting.json` on its own: a flag's `targeting` (see
    /// [`validate_flag_by_flag`]).
    targeting_index: SchemaIndex,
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

        *schema_ref = Some(compile_schemas(FLAGS_SCHEMA, TARGETING_SCHEMA)?);
        Ok(())
    })
}

/// Compiles the flags schema `flags` (`flagdConfig`) and the targeting
/// schema `targeting` on its own.
fn compile_schemas(flags: &str, targeting: &str) -> Result<CompiledSchema, String> {
    // Parse the schemas
    let schema_value: Value =
        serde_json::from_str(flags).map_err(|e| format!("Failed to parse flags schema: {}", e))?;

    let targeting_schema_value: Value = serde_json::from_str(targeting)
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
    let targeting_index = compiler
        .compile("http://example.com/targeting.json", &mut schemas)
        .map_err(|e| format!("Failed to compile targeting schema: {}", e))?;

    Ok(CompiledSchema {
        schemas,
        schema_index,
        targeting_index,
    })
}

/// Validates using the cached schema.
///
/// Rules nested deeper than [`MAX_RULE_DEPTH`] are not given to the
/// validator, whose recursion would overflow the WASM stack on them (#303):
/// each is replaced, in place, by an empty rule (`{}`) and reported as an
/// error of its own, next to the errors of the rest of the configuration.
fn validate_with_schema(mut config: Value) -> Result<(), Vec<ValidationError>> {
    let mut errors = Vec::new();
    for_each_rule(&mut config, &mut |path, rule| {
        if rule_depth_exceeds(rule, MAX_RULE_DEPTH) {
            *rule = Value::Object(serde_json::Map::new());
            errors.push(ValidationError::new(
                path,
                format!(
                    "rule nests deeper than the maximum of {} objects (arrays inside arrays count too) that schema validation supports",
                    MAX_RULE_DEPTH
                ),
            ));
        }
    });
    if let Err(more) = run_schema(&config, |c| c.schema_index) {
        errors.extend(more);
    }
    if errors.is_empty() {
        Ok(())
    } else {
        Err(errors)
    }
}

/// Calls `f` with the JSON pointer and value of every targeting rule the
/// schema validates: each flag's `targeting` (`flags` as an object or an
/// array) and each `$evaluators` entry.
fn for_each_rule(config: &mut Value, f: &mut impl FnMut(String, &mut Value)) {
    fn escape(token: &str) -> String {
        token.replace('~', "~0").replace('/', "~1")
    }
    match config.get_mut("flags") {
        Some(Value::Object(flags)) => {
            for (key, flag) in flags {
                if let Some(rule) = flag.get_mut("targeting") {
                    f(format!("/flags/{}/targeting", escape(key)), rule);
                }
            }
        }
        Some(Value::Array(flags)) => {
            for (i, flag) in flags.iter_mut().enumerate() {
                if let Some(rule) = flag.get_mut("targeting") {
                    f(format!("/flags/{}/targeting", i), rule);
                }
            }
        }
        _ => {}
    }
    if let Some(Value::Object(evaluators)) = config.get_mut("$evaluators") {
        for (key, rule) in evaluators {
            f(format!("/$evaluators/{}", escape(key)), rule);
        }
    }
}

/// Whether `rule` is a valid targeting rule: within [`MAX_RULE_DEPTH`]
/// (see [`validate_with_schema`]) and valid against `targeting.json`.
fn rule_is_valid(rule: &Value) -> bool {
    !rule_depth_exceeds(rule, MAX_RULE_DEPTH) && run_schema(rule, |c| c.targeting_index).is_ok()
}

/// Runs the cached schema (the one `index` picks) on `config`.
fn run_schema(
    config: &Value,
    index: impl Fn(&CompiledSchema) -> SchemaIndex,
) -> Result<(), Vec<ValidationError>> {
    COMPILED_SCHEMA.with(|schema| {
        let schema_ref = schema.borrow();
        let compiled = schema_ref
            .as_ref()
            .ok_or_else(|| vec![ValidationError::new("", "Schema not initialized")])?;

        // Validate the instance against the compiled schema
        // Note: boon's API is schemas.validate(instance, schema_index)
        compiled
            .schemas
            .validate(config, index(compiled))
            .map_err(|e| reported_errors(&e))
    })
}

/// The errors reported for boon's error `e`: the error itself and its
/// direct causes, not the causes' causes.
fn reported_errors(e: &boon::ValidationError) -> Vec<ValidationError> {
    std::iter::once(e)
        .chain(&e.causes)
        .map(|e| ValidationError::new(e.instance_location.to_string(), e.kind.to_string()))
        .collect()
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
///
/// # Stack
///
/// The validator (boon) recurses on the calling thread, so a native build
/// (the Rust library, the Python/PyO3 bindings) validates on the stack of
/// whoever calls this. A native release build costs about 35 KiB per nested
/// rule operation: a rule at [`MAX_RULE_DEPTH`] needs up to ~700 KiB (the
/// worst shape, the `{"!":[...]}` shorthand chain; `{"!": {...}}` chains need
/// ~620 KiB, literal arrays ~12 KiB per array level), on top of what the caller already
/// uses. A stack overflow aborts the process; it cannot be caught. Call this
/// on a thread with at least 1 MiB (tight) and preferably 2 MiB of stack.
/// Rust's default for spawned threads is 2 MiB (overridable with
/// `RUST_MIN_STACK`) and Python's main thread has 8 MiB; Windows threads
/// default to 1 MiB, and a thread started with a smaller stack or musl's
/// 128 KiB default thread stack overflows. Unoptimized builds use several
/// times more (#313).
///
/// The WASM wrappers (Go, Java, .NET, JS) are not affected: they validate on
/// the module's own 512 KiB shadow stack, which a rule at the limit uses 68%
/// of (Go's `TestStackHeadroom`).
pub fn validate_flags_config(json_str: &str) -> Result<(), ValidationResult> {
    // Valid configurations are checked flag by flag; anything else is
    // validated as one document below, which also reports the errors.
    let flag_errors = match validate_flag_by_flag(json_str) {
        Ok(()) => return Ok(()),
        Err(errors) => errors,
    };
    let config = match parse_document(json_str) {
        Ok(config) => config,
        // The document parsed flag by flag, so it is valid JSON nested
        // exactly MAX_JSON_DEPTH levels, too deep for serde_json as one
        // document: report the errors found flag by flag.
        Err(_) if flag_errors.is_some() => {
            return Err(ValidationResult::failure(flag_errors.unwrap_or_default()))
        }
        Err(e) => return Err(e),
    };
    validate_parsed(config)
}

/// Validates a configuration (JSON, or YAML when it does not start with `{`)
/// without loading it: the background validation of
/// [`ValidationMode::Permissive`](crate::ValidationMode::Permissive) (#341), and the
/// `validate_flags` export. Touches no evaluator state.
///
/// The limits of a load apply first: a configuration over the size limit, or
/// nested deeper than the JSON depth limit, or YAML that does not convert, is
/// one error with an empty path (the loader rejects it in every mode).
///
/// ```
/// use flagd_evaluator::validation::validate_config;
///
/// assert!(validate_config(r#"{"flags":{}}"#).valid);
/// let result = validate_config(r#"{"flags":{"f":{"state":"ON","variants":{"a":1}}}}"#);
/// assert!(!result.valid);
/// assert!(result.errors.iter().any(|e| e.path.starts_with("/flags")));
/// ```
pub fn validate_config(config: &str) -> ValidationResult {
    validate_admitted(config, validate_flags_config)
}

/// [`validate_config`] for a host that holds the reuse tokens of the
/// configuration its evaluator module loaded last, after this module
/// validated it (Strict mode, #348): only the flags whose token is not in
/// `known` are validated, together with everything that is not a flag
/// (`$evaluators`, the flag-set `metadata`, the document's shape), as a
/// Strict incremental load validated them in the evaluator before the
/// split. The tokens are those of the evaluator module, which loads in
/// [`ValidationMode::Strict`](crate::ValidationMode::Strict): a flag's token
/// hashes its key and source text, the rest of the configuration's source
/// text and the crate version, so a change of anything but the flags changes
/// every token and the whole configuration is validated.
///
/// The host passes the tokens as they are and never splits the
/// configuration itself. Without a known token, or for a configuration that
/// does not split, the whole configuration is validated.
pub fn validate_config_since(
    config: &str,
    known: &[crate::compile_cache::ReuseToken],
) -> ValidationResult {
    validate_admitted(
        config,
        |json| match crate::compile_cache::unknown_flags_config(json, known) {
            Some(reduced) => validate_flags_config(&reduced),
            None => validate_flags_config(json),
        },
    )
}

/// The limits of a load and the YAML conversion, then `validate` on the
/// JSON text.
fn validate_admitted(
    config: &str,
    validate: impl FnOnce(&str) -> Result<(), ValidationResult>,
) -> ValidationResult {
    let limit =
        |message: String| ValidationResult::failure(vec![ValidationError::new("", message)]);
    if let Err(e) = crate::limits::check_config_size("Config", config.len()) {
        return limit(e);
    }
    let converted;
    let json = if crate::yaml::is_json(config) {
        config
    } else {
        match crate::yaml::yaml_to_json(config) {
            Ok(json) => {
                converted = json;
                converted.as_str()
            }
            Err(e) => return limit(e),
        }
    };
    if let Err(e) = crate::limits::check_json_depth(json) {
        return limit(e);
    }
    match validate(json) {
        Ok(()) => ValidationResult::success(),
        Err(result) => result,
    }
}

/// Validates the configuration as one document.
#[cfg(test)]
fn validate_document(json_str: &str) -> Result<(), ValidationResult> {
    validate_parsed(parse_document(json_str)?)
}

/// Parses the configuration as one document.
fn parse_document(json_str: &str) -> Result<Value, ValidationResult> {
    serde_json::from_str(json_str).map_err(|e| {
        ValidationResult::failure(vec![ValidationError::new(
            "",
            format!("Invalid JSON: {}", e),
        )])
    })
}

/// Validates a parsed configuration as one document.
fn validate_parsed(config: Value) -> Result<(), ValidationResult> {
    // Ensure the schema is compiled (cached after first use)
    if let Err(e) = get_compiled_schema() {
        let error = ValidationError::new("", e);
        return Err(ValidationResult::failure(vec![error]));
    }
    validate_with_schema(config).map_err(ValidationResult::failure)
}

/// Validates a configuration with `flags` as an object flag by flag, so the
/// document is never materialised as one `serde_json::Value` (~20x the size
/// of the JSON text, the high-water mark of a load; #277).
///
/// The `flagsMap` schema constrains each property on its own (pattern and
/// `additionalProperties`), so the document is valid when the document
/// without its flags (`"flags": {}`) is valid and every
/// `{"flags": {key: flag}}` is. `Ok(())` when valid; otherwise the caller
/// validates the whole document, for the same errors: `Err(Some(errors))`
/// carries the errors of the first invalid document of this pass (reported when the whole document is too deep
/// for serde_json to parse), `Err(None)` means the configuration does not
/// parse or is not of this shape (e.g. `flags` as an array).
///
/// A flag's `targeting` is an independent `$ref` to `targeting.json`, so
/// the flag is valid when the flag without it is valid and the rule is
/// valid on its own. Rules are checked once per distinct text: flags often
/// repeat a rule byte for byte (#342), and the text is borrowed from
/// `json_str`, so remembering it costs nothing. A flag that fails this is
/// validated whole, as one document, for the errors the schema reports.
///
/// One difference from validating the whole document: a configuration
/// nested exactly 128 levels deep (the `MAX_JSON_DEPTH` limit, checked
/// before) is accepted, where parsing it as one `Value` hit serde_json's
/// recursion limit. Each flag's document is shallower, so it parses; the
/// documented limit and permissive mode accepted it already.
fn validate_flag_by_flag(json_str: &str) -> Result<(), Option<Vec<ValidationError>>> {
    use serde_json::value::RawValue;
    use serde_json::Map;
    use std::collections::{BTreeMap, HashSet};

    get_compiled_schema().map_err(|_| None)?;
    crate::alloc_stats::phase("schema");
    if !json_str.trim_start().starts_with('{') {
        return Err(None);
    }
    // Duplicate keys: the last one wins, as in a `serde_json::Value`.
    let mut top: BTreeMap<String, &RawValue> = serde_json::from_str(json_str).map_err(|_| None)?;
    let flags = top.remove("flags").ok_or(None)?;
    if !flags.get().trim_start().starts_with('{') {
        return Err(None);
    }
    let mut skeleton = Map::new();
    for (key, raw) in top {
        skeleton.insert(key, serde_json::from_str(raw.get()).map_err(|_| None)?);
    }
    skeleton.insert("flags".into(), Value::Object(Map::new()));
    validate_with_schema(Value::Object(skeleton)).map_err(Some)?;

    let flags: BTreeMap<String, &RawValue> = serde_json::from_str(flags.get()).map_err(|_| None)?;
    let mut valid_rules: HashSet<&str> = HashSet::new();
    for (key, raw) in flags {
        if flag_is_valid(&key, raw, &mut valid_rules) {
            continue;
        }
        let mut one = Map::new();
        one.insert(key, serde_json::from_str(raw.get()).map_err(|_| None)?);
        let mut doc = Map::new();
        doc.insert("flags".into(), Value::Object(one));
        validate_with_schema(Value::Object(doc)).map_err(Some)?;
    }
    Ok(())
}

/// Whether the flag `key` (the JSON text `raw`) is valid: without its
/// `targeting` in `{"flags": {key: flag}}`, and its rule on its own unless
/// its text is in `valid_rules`, the rules found valid so far, which a
/// valid rule joins. `false` means invalid or not an object: the caller
/// validates the flag whole for the errors.
fn flag_is_valid<'a>(
    key: &str,
    raw: &'a serde_json::value::RawValue,
    valid_rules: &mut std::collections::HashSet<&'a str>,
) -> bool {
    use serde_json::value::RawValue;
    use serde_json::Map;
    use std::collections::BTreeMap;

    // Duplicate keys: the last one wins, as in a `serde_json::Value`.
    let Ok(fields) = serde_json::from_str::<BTreeMap<String, &'a RawValue>>(raw.get()) else {
        return false;
    };
    let mut flag = Map::new();
    let mut rule = None;
    for (name, value) in fields {
        if name == "targeting" {
            rule = Some(value.get());
        } else {
            let Ok(value) = serde_json::from_str(value.get()) else {
                return false;
            };
            flag.insert(name, value);
        }
    }
    let mut one = Map::new();
    one.insert(key.to_string(), Value::Object(flag));
    let mut doc = Map::new();
    doc.insert("flags".into(), Value::Object(one));
    if validate_with_schema(Value::Object(doc)).is_err() {
        return false;
    }
    match rule {
        Some(text) if !valid_rules.contains(text) => {
            let valid = serde_json::from_str::<Value>(text).is_ok_and(|rule| rule_is_valid(&rule));
            if valid {
                valid_rules.insert(text);
            }
            valid
        }
        _ => true,
    }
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
                // A rule can no longer reach 128 levels (objects and arrays
                // inside arrays count at MAX_RULE_DEPTH, #353): the depth is in
                // an object flag's variant value, which the schema leaves
                // open. The document's 4 levels (root, flags, f, variants)
                // and the nested objects make 128.
                let levels = crate::limits::MAX_JSON_DEPTH - 4;
                let value = format!("{}1{}", r#"{"n":"#.repeat(levels), "}".repeat(levels));
                let rule = r#"{"var":"x"}"#;
                let at_limit = format!(
                    r#"{{"flags":{{"f":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{value}}},"targeting":{rule}}}}}}}"#
                );
                assert!(crate::limits::check_json_depth(&at_limit).is_ok());
                assert!(validate_document(&at_limit).is_err(), "whole document");
                assert!(validate_flag_by_flag(&at_limit).is_ok(), "flag by flag");
                assert!(validate_flags_config(&at_limit).is_ok());
                // One level deeper is rejected by the depth limit, as before.
                let over = at_limit.replacen(r#"{"n":"#, r#"{"n":{"n":"#, 1).replacen("}}}", "}}}}", 1);
                assert!(crate::limits::check_json_depth(&over).is_err());
            })
            .unwrap()
            .join()
            .unwrap();
    }

    /// `{"!": ... {"var":"x"}}` with `objects` objects in all.
    fn not_chain(objects: usize) -> String {
        format!(
            "{}{{\"var\":\"x\"}}{}",
            r#"{"!":"#.repeat(objects - 1),
            "}".repeat(objects - 1)
        )
    }

    fn flag_with(rule: &str) -> String {
        format!(
            r#"{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{rule}}}"#
        )
    }

    /// Runs `f` on a thread with room for unoptimized validator frames.
    fn big_stack(f: impl FnOnce() + Send + 'static) {
        std::thread::Builder::new()
            .stack_size(64 << 20)
            .spawn(f)
            .unwrap()
            .join()
            .unwrap();
    }

    /// Rules nested deeper than MAX_RULE_DEPTH objects are not validated
    /// (their validation overflowed the WASM stack, #303): each is an error
    /// at its path, wherever the rule is.
    #[test]
    fn rule_depth_limit() {
        use crate::limits::MAX_RULE_DEPTH;
        big_stack(|| {
            let at = not_chain(MAX_RULE_DEPTH);
            let over = not_chain(MAX_RULE_DEPTH + 1);
            let cases = [
                (
                    format!(r#"{{"flags":{{"f/~":{}}}}}"#, flag_with("{}")),
                    "",
                    "",
                ),
                (
                    format!(r#"{{"flags":{{"f/~":{}}}}}"#, flag_with("RULE")),
                    "RULE",
                    "/flags/f~1~0/targeting",
                ),
                (
                    format!(r#"{{"flags":[{{"key":"f",{}]}}"#, &flag_with("RULE")[1..]),
                    "RULE",
                    "/flags/0/targeting",
                ),
                (
                    format!(
                        r#"{{"$evaluators":{{"e":RULE}},"flags":{{"f":{}}}}}"#,
                        flag_with(r#"{"if":[{"$ref":"e"},"on","off"]}"#)
                    ),
                    "RULE",
                    "/$evaluators/e",
                ),
            ];
            for (config, placeholder, path) in cases {
                if placeholder.is_empty() {
                    assert!(validate_flags_config(&config).is_ok(), "{config}");
                    continue;
                }
                let ok = config.replace(placeholder, &at);
                assert!(validate_flags_config(&ok).is_ok(), "at the limit: {path}");
                let deep = config.replace(placeholder, &over);
                let err = validate_flags_config(&deep).unwrap_err();
                assert_eq!(err.errors.len(), 1, "{:?}", err.errors);
                assert_eq!(err.errors[0].path, path);
                assert!(err.errors[0].message.contains(&format!(
                    "deeper than the maximum of {MAX_RULE_DEPTH} objects"
                )));
            }
            // Arrays do not count: MAX_RULE_DEPTH - 1 levels of {"!": [...]} plus the var.
            let arrays = format!(
                "{}{{\"var\":\"x\"}}{}",
                r#"{"!":["#.repeat(MAX_RULE_DEPTH - 1),
                "]}".repeat(MAX_RULE_DEPTH - 1)
            );
            let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(&arrays));
            assert!(validate_flags_config(&config).is_ok());
            // An array inside an array does (#353): `{"cat":[` + arrays + var.
            // The arguments array is free, the others are a level each, so
            // MAX_RULE_DEPTH - 1 brackets are at the limit and one more is over.
            let literals = |brackets: usize| {
                let rule = format!(
                    r#"{{"cat":{}{{"var":"x"}}{}}}"#,
                    "[".repeat(brackets),
                    "]".repeat(brackets)
                );
                format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(&rule))
            };
            assert!(validate_flags_config(&literals(MAX_RULE_DEPTH - 1)).is_ok());
            let err = validate_flags_config(&literals(MAX_RULE_DEPTH)).unwrap_err();
            assert_eq!(err.errors.len(), 1, "{:?}", err.errors);
            assert_eq!(err.errors[0].path, "/flags/f/targeting");
            assert!(err.errors[0].message.contains("deeper than the maximum"));
            // 128 nested arrays (the JSON depth limit) are rejected by the
            // depth limit too, not given to the validator.
            let err = validate_flags_config(&literals(120)).unwrap_err();
            assert_eq!(err.errors.len(), 1, "{:?}", err.errors);
        });
    }

    /// At exactly MAX_JSON_DEPTH the whole document is too deep for
    /// serde_json; the errors found flag by flag are reported instead of
    /// "Invalid JSON" (the depth error names the rule's path).
    #[test]
    fn rule_depth_error_at_the_json_depth_limit() {
        big_stack(|| {
            // {"flags":{"f":{... "targeting": 125 objects}}}: 128 levels.
            let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(&not_chain(125)));
            assert!(crate::limits::check_json_depth(&config).is_ok());
            assert!(validate_document(&config).unwrap_err().errors[0]
                .message
                .starts_with("Invalid JSON"));
            let err = validate_flags_config(&config).unwrap_err();
            assert_eq!(err.errors.len(), 1, "{:?}", err.errors);
            assert_eq!(err.errors[0].path, "/flags/f/targeting");
            assert!(err.errors[0].message.contains("deeper than the maximum"));
        });
    }

    /// The rest of the configuration is still validated next to a rule that
    /// is too deep: its errors are reported too.
    #[test]
    fn rule_depth_keeps_other_errors() {
        big_stack(|| {
            let config = format!(
                r#"{{"flags":{{"deep":{},"bad":{{"state":"ON","defaultVariant":"on","variants":{{"on":true}}}}}}}}"#,
                flag_with(&not_chain(70))
            );
            let err = validate_flags_config(&config).unwrap_err();
            assert!(err
                .errors
                .iter()
                .any(|e| e.path == "/flags/deep/targeting" && e.message.contains("deeper")));
            // The schema's errors for flag `bad` follow.
            assert!(err.errors.len() > 1, "{:?}", err.errors);
            let without_deep = format!(
                r#"{{"flags":{{"deep":{},"bad":{{"state":"ON","defaultVariant":"on","variants":{{"on":true}}}}}}}}"#,
                flag_with("{}")
            );
            let schema_errors = validate_flags_config(&without_deep).unwrap_err().errors;
            assert_eq!(err.errors[1..], schema_errors[..]);
        });
    }

    /// Nested `fractional` and `if` validated in exponential time and memory
    /// (#308): the schema's `oneOf`/`anyOf` between their two forms made boon
    /// validate the nested rule once per form at every level, and boon does
    /// not stop validating array items when a form already failed. The forms
    /// are now told apart with `if`/`then`/`else`. Every shape is validated
    /// at MAX_RULE_DEPTH objects, valid and with an invalid leaf. Even 2^20
    /// steps take longer than the bound, so a regression fails here (on a
    /// thread the test gives up on) instead of passing slowly.
    #[test]
    fn nested_branching_rules_validate_in_polynomial_time() {
        use crate::limits::{check_json_depth, MAX_RULE_DEPTH};
        use std::sync::mpsc;
        use std::time::{Duration, Instant};

        const FRAC: (&str, &str) = (r#"{"fractional":[{"var":"k"},["#, ",1]]}");
        // (name, pre, post, levels per step: objects, and a bucket
        // array inside the arguments array counts as one too, #353)
        let shapes = [
            ("fractional-variant", FRAC.0, FRAC.1, 2),
            (
                "not-fractional-variant",
                r#"{"!":{"fractional":[{"var":"k"},["#,
                ",1]]}}",
                3,
            ),
            (
                "fractional-bucketing",
                r#"{"fractional":["#,
                r#",["a",1]]}"#,
                1,
            ),
            ("fractional-weight", r#"{"fractional":[["a","#, "]]}", 2),
            (
                "fractional-shorthand",
                r#"{"fractional":[["#,
                r#",1],["b",1]]}"#,
                2,
            ),
            ("if-else-chain", r#"{"if":[{"var":"x"},"on","#, "]}", 1),
            ("if-then", r#"{"if":[{"var":"x"},"#, r#","off"]}"#, 1),
            (
                "if-fractional",
                r#"{"if":[{"var":"x"},{"fractional":[{"var":"k"},["#,
                r#",1]]},"off"]}"#,
                3,
            ),
        ];
        // (leaf, valid in a variant/branch position)
        let leaves = [
            (r#"{"var":"x"}"#, true),
            (r#"{"resolve":["on"]}"#, true),
            (r#"{"bogus":1}"#, false),
        ];
        for (name, pre, post, per_step) in shapes {
            for (leaf, valid) in leaves {
                let steps = (MAX_RULE_DEPTH - 1) / per_step;
                let rule = format!("{}{leaf}{}", pre.repeat(steps), post.repeat(steps));
                let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(&rule));
                assert!(check_json_depth(&config).is_ok(), "{name}: too deep");
                // resolve is only valid in terminal positions: not as the
                // bucketing value, a weight or under `!`.
                let consumed = matches!(
                    name,
                    "fractional-bucketing" | "fractional-weight" | "not-fractional-variant"
                );
                let want_ok = valid && !(consumed && leaf.contains("resolve"));
                let (tx, rx) = mpsc::channel();
                std::thread::Builder::new()
                    .stack_size(64 << 20)
                    .spawn(move || {
                        let start = Instant::now();
                        let ok = validate_flags_config(&config).is_ok();
                        let _ = tx.send((ok, start.elapsed()));
                    })
                    .unwrap();
                let (ok, took) = rx
                    .recv_timeout(Duration::from_secs(60))
                    .unwrap_or_else(|_| panic!("{name} {leaf}: validation did not finish in 60 s"));
                assert_eq!(ok, want_ok, "{name} {leaf}: took {took:?}");
            }
        }
    }

    /// The `if`/`then`/`else` forms (#308) on a fixed table of cases, each
    /// with the result the `oneOf`/`anyOf` they replace gave.
    #[test]
    fn fractional_and_if_forms() {
        let cases = [
            // fractional: full form, shorthand, both mixed up
            (r#"{"fractional":[{"var":"k"},["on",1],["off",1]]}"#, true),
            (r#"{"fractional":[["on",1],["off",1]]}"#, true),
            (r#"{"fractional":[["on"]]}"#, true),
            (r#"{"fractional":[{"var":"k"}]}"#, true),
            (r#"{"fractional":["k",["on",1]]}"#, false),
            (r#"{"fractional":[]}"#, false),
            (r#"{"fractional":"on"}"#, false),
            (r#"{"fractional":[["on",1],{"var":"k"}]}"#, false),
            (r#"{"fractional":[{"var":"k"},["on",1,2]]}"#, false),
            (r#"{"fractional":[["on",-1]]}"#, false),
            (r#"{"fractional":[[{"resolve":["on"]},1]]}"#, true),
            (
                r#"{"==":[{"fractional":[[{"resolve":["on"]},1]]},"on"]}"#,
                false,
            ),
            // if: one argument (returned as the result), condition and branches
            (r#"{"if":[{"resolve":["on"]}]}"#, true),
            (r#"{"if":[{"var":"x"},{"resolve":["on"]},"off"]}"#, true),
            (r#"{"if":[{"resolve":["on"]},"on","off"]}"#, false),
            (
                r#"{"if":[{"var":"x"},"on",{"var":"y"},"on",{"resolve":["off"]}]}"#,
                true,
            ),
            (r#"{"if":[{"var":"x"},{"bogus":1}]}"#, false),
            (r#"{"if":[]}"#, false),
            (r#"{"if":{"var":"x"}}"#, false),
        ];
        for (rule, valid) in cases {
            let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(rule));
            assert_eq!(validate_flags_config(&config).is_ok(), valid, "{rule}");
        }
    }

    /// The `if`/`then`/`else` dispatch of `targeting.json` (#342) on a fixed
    /// table of edge cases, each with the result the `anyOf`/`oneOf` it
    /// replaced gave (checked with the schema before #342). Random rules
    /// were compared the same way, hundreds of thousands of them.
    #[test]
    fn dispatch_keeps_the_results() {
        let cases = [
            (r#"{}"#, true),
            (r#"{"==":[{},1]}"#, false),
            (r#"{"==":[1,1],"!=":[1,2]}"#, true),
            (r#"{"==":[1,1],"and":[true]}"#, false),
            (r#"{"==":[{"$ref":5},1]}"#, false),
            (r#"{"==":[{"$ref":"r"},1]}"#, true),
            (r#"{"==":[{"$ref":"r","var":"x"},1]}"#, false),
            (r#"{"var":5}"#, true),
            (r#"{"var":{"var":"x"}}"#, true),
            (r#"{"var":["x",1]}"#, true),
            (r#"{"var":"$flagd.timestamp"}"#, true),
            (r#"{"var":"$flagd.other"}"#, false),
            (r#"{"if":[{"var":"x"},"on","off"],"==":[1,1]}"#, true),
            (
                r#"{"if":[{"var":"x"},{"resolve":["on"]}],"==":[1,1]}"#,
                false,
            ),
            (r#"{"resolve":["on"],"==":[1,1]}"#, false),
            (r#"{"fractional":[["on",1]],"==":[1,1]}"#, false),
            (
                r#"{"==":[{"if":[{"var":"x"},{"resolve":["on"]}]},"on"]}"#,
                false,
            ),
            (r#"{"cat":[null,true,1,"s",[1]]}"#, true),
            (r#"{"cat":[{"a":1}]}"#, false),
            (r#"{"substr":[{"var":"s"},1.5]}"#, false),
            (r#"{"substr":["abc",{"var":"i"},2]}"#, true),
            (r#"{">":[[1],2]}"#, false),
            (r#"{">":[null,2]}"#, true),
            (r#"{"in":["a",{"var":"xs"}]}"#, true),
            (r#"{"some":[{"var":"xs"},true]}"#, true),
            (r#"{"some":[{"var":"xs"},"x"]}"#, false),
            (r#"{"missing_some":[1,["a"]]}"#, true),
            (r#""on""#, false),
            (
                r#"{"if":[{"var":"x"},{"if":[{"var":"y"},{"resolve":["on"]},"off"]},"off"]}"#,
                true,
            ),
            (
                r#"{"fractional":[{"var":"k"},[{"if":[{"var":"x"},{"resolve":["on"]}]},1]]}"#,
                true,
            ),
            (r#"{"resolve":["on","why",[["details","d"]]]}"#, true),
            (r#"{"resolve":["on",null,[["version","1"]]]}"#, false),
            // #316: a rule inside an array is checked, so the shorthand
            // {"!":[x]} judges x like {"!":x} does (it used to be taken as
            // a literal array whenever x failed).
            (r#"{"!":[{}]}"#, false),
            (r#"{"!":[{"bogus":1}]}"#, false),
            (r#"{"!!":[{"bogus":1}]}"#, false),
            (r#"{"if":[{"var":"x"},{"!":[{"bogus":1}]},"off"]}"#, false),
            (r#"{"!":[{"var":"x"}]}"#, true),
            (r#"{"!":[[1,"a",[null]]]}"#, true),
            // #353: a literal array is looked into, as the evaluator
            // evaluates each of its items (it used to be taken as is).
            (r#"{"!":[true,{"bogus":1}]}"#, false),
            (r#"{"cat":[[{"bogus":1}]]}"#, false),
            (r#"{"cat":[[[{"bogus":1}]]]}"#, false),
            (r#"{"cat":["a",[{"var":"x"},[1,null,"s"]]]}"#, true),
            (r#"{"cat":[[{"var":"x"},{}]]}"#, false),
            (r#"{"in":["a",[{"var":"x"},"b"]]}"#, true),
            // The default of var (the items after the first) is an argument.
            (r#"{"var":["x",{"bogus":1}]}"#, false),
            (r#"{"var":["x",[{"bogus":1}]]}"#, false),
            (r#"{"cat":[{"var":["zz",{"bogus":1}]}]}"#, false),
            (r#"{"var":["x",{"var":"y"}]}"#, true),
            (r#"{"var":["x",null]}"#, true),
            (r#"{"var":["x",[1,"a"]]}"#, true),
            (r#"{"in":["a",[{"bogus":1}]]}"#, false),
            (r#"{"==":[[{"bogus":1}],1]}"#, false),
            (r#"{"if":[{"var":"x"},[{"bogus":1}],"off"]}"#, false),
            (r#"{"if":[{"var":"x"},[{"var":"y"},"b"],"off"]}"#, true),
            (r#"{"!":{}}"#, false),
            (r#"{"if":[]}"#, false),
            (r#"{"if":[{"resolve":["on"]}]}"#, true),
            (
                r#"{"if":[{"var":"x"},"on",{"fractional":[["on",1],[{"resolve":["off"]},1]]}]}"#,
                true,
            ),
            (
                r#"{"==":[{"fractional":[[{"resolve":["on"]},1]]},"on"]}"#,
                false,
            ),
            (
                r#"{"starts_with":[{"var":"e"},"a"],"ends_with":[{"var":"e"},"b"]}"#,
                true,
            ),
            (r#"{"sem_ver":[{"var":"v"},"^","1.2.3"]}"#, true),
            (r#"{"sem_ver":["1.2","^","1.2.3"]}"#, false),
            (
                r#"{"reduce":[{"var":"xs"},{"+":[{"var":"current"},{"var":"accumulator"}]},0]}"#,
                true,
            ),
            (r#"{"$ref":"r"}"#, false),
            (r#"{"if":[{"$ref":"r"},"on","off"]}"#, true),
            (r#"{"if":[{}]}"#, true),
            (r#"{"if":[{"var":"x"},{},"off"]}"#, true),
            (r#"{"==":[{"if":[{}]},1]}"#, false),
            (r#"{"fractional":[[{},1]]}"#, true),
        ];
        for (rule, valid) in cases {
            let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(rule));
            assert_eq!(validate_flags_config(&config).is_ok(), valid, "{rule}");
        }
        // Each flag type with a valid and an invalid rule: the variants
        // pick the type, the rule is validated once.
        let variants = [
            (r#"{"a":true}"#, true),
            (r#"{"a":1,"b":2.5}"#, true),
            (r#"{"a":"x"}"#, true),
            (r#"{"a":{"o":1}}"#, true),
            (r#"{"a":1,"b":"x"}"#, false),
        ];
        for (variants, typed) in variants {
            for (rule, valid) in [
                (r#"{"var":"x"}"#, true),
                (r#"{"bogus":1}"#, false),
                (r#"{"if":[{"var":"x"},{"resolve":["a"]},"a"]}"#, true),
            ] {
                let config = format!(
                    r#"{{"flags":{{"f":{{"state":"ENABLED","variants":{variants},"defaultVariant":"a","targeting":{rule}}}}}}}"#
                );
                assert_eq!(
                    validate_flags_config(&config).is_ok(),
                    typed && valid,
                    "{variants} {rule}"
                );
            }
        }
    }

    /// `anyRule` picks its operation by operator key (#342): a dependency
    /// per key. That is the `anyOf` of the operations it replaced only while
    /// every operation is an object without additional properties or
    /// required keys, no two operations share a key, each key's dependency
    /// validates the operation's schema for that key and allows only the
    /// operation's keys, and `propertyNames` lists exactly all keys. A
    /// re-vendored schema that breaks one of these must revisit `anyRule`.
    ///
    /// `anyRule` is also never an array: `fractional`'s forms are told apart
    /// by whether the first item is an array (see the `$comment` on
    /// `fractionalRule.fractional`), as is `args` from the literals by
    /// whether it is an object.
    #[test]
    fn any_rule_dispatch_is_exact() {
        use std::collections::{BTreeMap, BTreeSet};
        let schema: Value = serde_json::from_str(TARGETING_SCHEMA).unwrap();
        let defs = &schema["definitions"];
        let any_rule = &defs["anyRule"];
        assert_eq!(any_rule["type"], "object");
        let deps = any_rule["dependencies"].as_object().unwrap();
        // The operation (a definition) of every key, from the dependencies'
        // `$ref`s, which are `#/definitions/<operation>/properties/<key>`.
        let mut operations: BTreeMap<&str, BTreeSet<&str>> = BTreeMap::new();
        for (key, dep) in deps {
            let props = dep["properties"].as_object().unwrap();
            assert_eq!(props.len(), 1, "{key}");
            let target = props[key.as_str()]["$ref"].as_str().unwrap();
            let name = target
                .strip_prefix("#/definitions/")
                .and_then(|r| r.split('/').next())
                .unwrap();
            let def = &defs[name];
            assert_eq!(def["type"], "object", "{name}");
            assert_eq!(def["additionalProperties"], false, "{name}");
            assert!(def.get("required").is_none(), "{name}");
            assert!(def["properties"].get(key).is_some(), "{name} has no {key}");
            // The `$ref` names this key: its last segment, percent-decoded,
            // is the key as a JSON pointer token.
            let segment = target.rsplit('/').next().unwrap();
            let mut decoded = Vec::new();
            let mut bytes = segment.bytes();
            while let Some(b) = bytes.next() {
                if b == b'%' {
                    let hex: String = bytes.by_ref().take(2).map(char::from).collect();
                    decoded.push(u8::from_str_radix(&hex, 16).unwrap());
                } else {
                    decoded.push(b);
                }
            }
            let token = key.replace('~', "~0").replace('/', "~1");
            assert_eq!(String::from_utf8(decoded).unwrap(), token, "{target}");
            operations.entry(name).or_default().insert(key);
        }
        let mut all = BTreeSet::new();
        for (name, keys) in &operations {
            let props: BTreeSet<&str> = defs[name]["properties"]
                .as_object()
                .unwrap()
                .keys()
                .map(String::as_str)
                .collect();
            assert_eq!(&props, keys, "{name}: every key has a dependency");
            for key in keys {
                assert!(all.insert(*key), "{key} in two operations");
                let dep = &deps[*key];
                if keys.len() == 1 {
                    assert_eq!(dep["maxProperties"], 1, "{key}");
                } else {
                    let names: BTreeSet<&str> = dep["propertyNames"]["enum"]
                        .as_array()
                        .unwrap()
                        .iter()
                        .map(|k| k.as_str().unwrap())
                        .collect();
                    assert_eq!(&names, keys, "{key}");
                }
            }
        }
        assert_eq!(operations.len(), 11);
        let names: BTreeSet<&str> = any_rule["propertyNames"]["enum"]
            .as_array()
            .unwrap()
            .iter()
            .map(|k| k.as_str().unwrap())
            .collect();
        assert_eq!(names, all);
    }

    /// The root and `terminalResultArg` check a lone `if` only as a
    /// `terminalIfRule`, a `fractional` only as a `terminalFractionalRule`
    /// and a `resolve` only as a `resolveRule` (#342), where an `anyOf` also
    /// tried them as `anyRule`/`args`. That is the same only while each
    /// terminal form accepts everything the plain form does. This pins the
    /// shapes that argument rests on:
    /// - `anyRule` checks a lone `if` as `binaryRule.if` = `variadicOp` (an
    ///   array of 1+ `args`), and `terminalIfRule.if` is an array of 1+ items,
    ///   the first `args` and the rest `terminalResultArg`, or a lone
    ///   `terminalResultArg`;
    /// - the terminal fractional definitions are the plain ones with
    ///   `terminalResultArg` for `args` (and the terminal definitions for the
    ///   plain ones), with no `not` that would turn a superset around;
    /// - `terminalResultArg` and the root dispatch as described, ending in
    ///   `args` and `anyRule`, so `terminalResultArg` accepts all of `args`;
    /// - `anyRule` has no `resolve`.
    ///
    /// The shapes are compared exactly, so any edit to these definitions
    /// fails here: after a re-vendor that means re-checking the inclusion
    /// argument above (and the dispatch), not necessarily a bug.
    #[test]
    fn terminal_forms_include_the_plain_ones() {
        use serde_json::json;
        fn strip(v: &Value) -> Value {
            match v {
                Value::Object(o) => Value::Object(
                    o.iter()
                        .filter(|(k, _)| {
                            !matches!(k.as_str(), "title" | "description" | "$comment")
                        })
                        .map(|(k, v)| (k.clone(), strip(v)))
                        .collect(),
                ),
                Value::Array(a) => Value::Array(a.iter().map(strip).collect()),
                v => v.clone(),
            }
        }
        fn has_not(v: &Value) -> bool {
            match v {
                Value::Object(o) => o.contains_key("not") || o.values().any(has_not),
                Value::Array(a) => a.iter().any(has_not),
                _ => false,
            }
        }
        fn to_terminal(v: &Value) -> Value {
            match v {
                Value::Object(o) => Value::Object(
                    o.iter()
                        .map(|(k, v)| {
                            let v = match (k.as_str(), v.as_str()) {
                                ("$ref", Some(r)) => Value::String(match r {
                                    "#/definitions/args" => {
                                        "#/definitions/terminalResultArg".into()
                                    }
                                    _ => r.replace(
                                        "#/definitions/fractional",
                                        "#/definitions/terminalFractional",
                                    ),
                                }),
                                _ => to_terminal(v),
                            };
                            (k.clone(), v)
                        })
                        .collect(),
                ),
                Value::Array(a) => Value::Array(a.iter().map(to_terminal).collect()),
                v => v.clone(),
            }
        }
        let schema: Value = serde_json::from_str(TARGETING_SCHEMA).unwrap();
        let defs = &schema["definitions"];
        let r = |name: &str| json!({ "$ref": format!("#/definitions/{name}") });

        assert_eq!(
            strip(&defs["binaryRule"]["properties"]["if"]),
            r("variadicOp")
        );
        assert_eq!(
            strip(&defs["variadicOp"]),
            json!({"type": "array", "minItems": 1, "items": r("args")})
        );
        assert_eq!(
            strip(&defs["terminalIfRule"]),
            json!({"type": "object", "additionalProperties": false, "properties": {"if": {
                "type": "array", "minItems": 1, "if": {"maxItems": 1},
                "then": {"items": r("terminalResultArg")},
                "else": {"items": [r("args")], "additionalItems": r("terminalResultArg")}
            }}})
        );
        for plain in [
            "fractionalRule",
            "fractionalOp",
            "fractionalShorthandOp",
            "fractionalWeightArg",
        ] {
            let terminal = plain.replacen("fractional", "terminalFractional", 1);
            assert!(!has_not(&defs[plain]), "{plain}");
            assert_eq!(
                strip(&defs[terminal.as_str()]),
                to_terminal(&strip(&defs[plain])),
                "{terminal}"
            );
        }
        let dispatch = |rest: Value| {
            json!({
                "if": {"type": "object", "required": ["resolve"]}, "then": r("resolveRule"),
                "else": {
                    "if": {"type": "object", "required": ["if"], "maxProperties": 1}, "then": r("terminalIfRule"),
                    "else": {
                        "if": {"type": "object", "required": ["fractional"]}, "then": r("terminalFractionalRule"),
                        "else": rest
                    }
                }
            })
        };
        assert_eq!(
            strip(&defs["terminalResultArg"]),
            dispatch(
                json!({"if": {"type": "object", "maxProperties": 0}, "then": true, "else": r("args")})
            )
        );
        let mut root = dispatch(r("anyRule"));
        root["type"] = json!("object");
        let schema_root: serde_json::Map<String, Value> = schema
            .as_object()
            .unwrap()
            .iter()
            .filter(|(k, _)| {
                matches!(
                    k.as_str(),
                    "type" | "if" | "then" | "else" | "anyOf" | "oneOf" | "allOf"
                )
            })
            .map(|(k, v)| (k.clone(), strip(v)))
            .collect();
        assert_eq!(Value::Object(schema_root), root);
        assert!(defs["anyRule"]["dependencies"].get("resolve").is_none());
    }

    /// The reported errors are the top-level error and its direct causes
    /// (see `run_schema`): for an invalid rule they name the part of the
    /// configuration it is in, not the schema's inside, so reshaping the
    /// targeting schema (#342) left them as they were. Pinned for an invalid
    /// rule in a flag and in `$evaluators`. The messages are boon's: a
    /// failure after a boon upgrade or a re-vendor means re-checking what
    /// is reported (and the API's documented errors), not necessarily a bug.
    #[test]
    fn reported_errors_for_an_invalid_rule() {
        let errors = |config: &str| {
            validate_flags_config(config)
                .unwrap_err()
                .errors
                .into_iter()
                .map(|e| (e.path, e.message))
                .collect::<Vec<_>>()
        };
        let schema = "validation failed with http://example.com/schema#/definitions/flagdConfig";
        let config = format!(
            r#"{{"flags":{{"f":{}}}}}"#,
            flag_with(r#"{"if":[{"==":[{"var":"x"},{"bogus":1}]},"on","off"]}"#)
        );
        assert_eq!(
            errors(&config),
            [
                ("".to_string(), schema.to_string()),
                (
                    "/flags".to_string(),
                    "oneOf failed, none matched".to_string()
                ),
            ]
        );
        let config = format!(
            r#"{{"flags":{{"f":{}}},"$evaluators":{{"e":{{"bogus":1}}}}}}"#,
            flag_with(r#"{"var":"x"}"#)
        );
        assert_eq!(
            errors(&config),
            [
                ("".to_string(), schema.to_string()),
                ("".to_string(), "validation failed".to_string()),
            ]
        );
    }

    /// Random configurations for [`schemas_match_a_pinned_ref`]: flags of
    /// every variant type, as a map or an array, with `$evaluators`, whose
    /// rules are random trees of every operation, literals, `$ref`s, `{}`,
    /// unknown and mixed keys, mostly of the right shape so that some are
    /// valid; half the configurations are tame (one key per rule, real
    /// operations only), so more of them are. A xorshift generator: the same
    /// seed, the same configurations.
    struct RandomConfigs(u64, bool);

    impl RandomConfigs {
        const OPS: [&'static str; 40] = [
            "if",
            "==",
            "===",
            "!=",
            "!==",
            ">",
            ">=",
            "<",
            "<=",
            "%",
            "/",
            "map",
            "filter",
            "all",
            "none",
            "some",
            "in",
            "reduce",
            "!",
            "!!",
            "or",
            "and",
            "+",
            "*",
            "-",
            "max",
            "min",
            "merge",
            "cat",
            "substr",
            "var",
            "missing",
            "missing_some",
            "starts_with",
            "ends_with",
            "sem_ver",
            "fractional",
            "resolve",
            "$ref",
            "bogus",
        ];
        const LITERALS: [&'static str; 22] = [
            "null",
            "true",
            "false",
            "0",
            "1",
            "-1",
            "2.5",
            "\"on\"",
            "\"off\"",
            "\"\"",
            "\"$flagd.timestamp\"",
            "\"$flagd.nope\"",
            "\"1.2.3\"",
            "\"=\"",
            "\"^\"",
            "\"x\"",
            "[]",
            "[1]",
            "[\"a\",1]",
            "[\"on\",50]",
            "[[\"on\",1]]",
            "{\"a\":1}",
        ];

        fn next(&mut self) -> u64 {
            self.0 ^= self.0 << 13;
            self.0 ^= self.0 >> 7;
            self.0 ^= self.0 << 17;
            self.0
        }
        fn below(&mut self, n: usize) -> usize {
            (self.next() % n as u64) as usize
        }
        fn chance(&mut self, percent: u64) -> bool {
            self.next() % 100 < percent
        }
        fn pick<'a>(&mut self, items: &[&'a str]) -> &'a str {
            items[self.below(items.len())]
        }

        fn value(&mut self, depth: usize) -> String {
            if depth == 0 || self.chance(35) {
                let literals = if self.1 {
                    &Self::LITERALS[..11]
                } else {
                    &Self::LITERALS[..]
                };
                self.pick(literals).to_string()
            } else if self.chance(15) {
                let n = self.below(4);
                self.array(n, depth - 1)
            } else {
                self.rule(depth)
            }
        }
        fn array(&mut self, n: usize, depth: usize) -> String {
            let items: Vec<String> = (0..n).map(|_| self.value(depth)).collect();
            format!("[{}]", items.join(","))
        }
        fn rule(&mut self, depth: usize) -> String {
            if self.chance(3) {
                return "{}".into();
            }
            let keys = if !self.1 && self.chance(6) { 2 } else { 1 };
            let fields: Vec<String> = (0..keys)
                .map(|_| {
                    let ops = if self.1 {
                        &Self::OPS[..38]
                    } else {
                        &Self::OPS[..]
                    };
                    let op = self.pick(ops);
                    let arg = match op {
                        "var" => self
                            .pick(&[
                                "\"x\"",
                                "\"$flagd.flagKey\"",
                                "\"$flagd.bad\"",
                                "5",
                                "[\"x\",1]",
                                "[\"x\",{\"a\":1}]",
                                "[]",
                                "{\"var\":\"y\"}",
                            ])
                            .to_string(),
                        "$ref" => self.pick(&["\"e\"", "5"]).to_string(),
                        "sem_ver" => format!(
                            "[{},{},{}]",
                            self.pick(&["{\"var\":\"v\"}", "\"1.2.3\"", "\"1.x\"", "3"]),
                            self.pick(&["\"=\"", "\"^\"", "\"~\"", "\"!\"", "1"]),
                            self.pick(&["\"1.0.0\"", "{\"var\":\"w\"}", "\"bad\""])
                        ),
                        "fractional" => {
                            let mut items = Vec::new();
                            if self.chance(50) {
                                items.push(self.value(depth - 1));
                            }
                            for _ in 0..self.below(4) {
                                let variant = self.value(depth - 1);
                                items.push(match self.below(5) {
                                    0 => format!("[{variant}]"),
                                    1 => format!("[{variant},{}]", self.pick(&["0", "-1", "1.5"])),
                                    2 => format!("[{variant},{}]", self.value(depth - 1)),
                                    _ => format!("[{variant},50]"),
                                });
                            }
                            format!("[{}]", items.join(","))
                        }
                        "resolve" => {
                            let mut items = vec![match self.below(4) {
                                0 => "\"on\"".to_string(),
                                1 => "true".to_string(),
                                2 => "3".to_string(),
                                _ => self.value(depth - 1),
                            }];
                            if self.chance(50) {
                                items.push(self.pick(&["\"why\"", "null", "4"]).to_string());
                                if self.chance(50) {
                                    items.push(
                                        self.pick(&[
                                            "[[\"details\",\"x\"]]",
                                            "[[\"version\",\"1\"]]",
                                            "[[{\"var\":\"k\"},1]]",
                                            "[1]",
                                            "{\"var\":\"m\"}",
                                        ])
                                        .to_string(),
                                    );
                                }
                            }
                            format!("[{}]", items.join(","))
                        }
                        "missing" if self.1 => "[\"a\",\"b\"]".to_string(),
                        "missing_some" if self.1 => "[1,[\"a\",\"b\"]]".to_string(),
                        _ if self.1 => {
                            let n = match op {
                                "!" | "!!" => 1,
                                "reduce" => 3,
                                "<" | "<=" => 2 + self.below(2),
                                "or" | "and" | "+" | "*" | "-" | "max" | "min" | "merge"
                                | "cat" | "if" => 1 + self.below(3),
                                _ => 2,
                            };
                            self.array(n, depth - 1)
                        }
                        _ if self.chance(15) => self.value(depth - 1),
                        _ => {
                            let n = 1 + self.below(3);
                            self.array(n, depth - 1)
                        }
                    };
                    format!("{}:{arg}", serde_json::to_string(op).unwrap())
                })
                .collect();
            format!("{{{}}}", fields.join(","))
        }
        fn config(&mut self) -> String {
            self.1 = self.chance(50);
            let variants = [
                r#"{"on":true,"off":false}"#,
                r#"{"a":1,"b":2.5}"#,
                r#"{"a":"x","b":"y"}"#,
                r#"{"a":{"o":1}}"#,
                r#"{"on":true,"off":false}"#,
                r#"{"a":1,"b":2.5}"#,
                r#"{"a":"x","b":"y"}"#,
                r#"{"a":1,"b":"x"}"#,
                "{}",
            ];
            let flags: Vec<(String, String)> = (0..1 + self.below(3))
                .map(|i| {
                    let state = self.pick(&[
                        "ENABLED", "ENABLED", "ENABLED", "ENABLED", "DISABLED", "DISABLED",
                        "DISABLED", "BOGUS",
                    ]);
                    let variants = self.pick(&variants);
                    let targeting = if self.chance(90) {
                        let depth = 1 + self.below(5);
                        format!(r#","targeting":{}"#, self.rule(depth))
                    } else {
                        String::new()
                    };
                    (
                        format!("f{i}"),
                        format!(r#""state":"{state}","variants":{variants},"defaultVariant":"on"{targeting}"#),
                    )
                })
                .collect();
            let flags = if self.chance(15) {
                let items: Vec<String> = flags
                    .iter()
                    .map(|(k, f)| format!(r#"{{"key":"{k}",{f}}}"#))
                    .collect();
                format!("[{}]", items.join(","))
            } else {
                let items: Vec<String> = flags
                    .iter()
                    .map(|(k, f)| format!(r#""{k}":{{{f}}}"#))
                    .collect();
                format!("{{{}}}", items.join(","))
            };
            let evaluators = if self.chance(20) {
                format!(r#","$evaluators":{{"e":{}}}"#, self.rule(3))
            } else {
                String::new()
            };
            format!(r#"{{"flags":{flags}{evaluators}}}"#)
        }
    }

    /// Whether `value` holds a one-item array under `!` or `!!` whose item
    /// is an object that is not a valid operand (checked as `{"!": item}`,
    /// the object form, which was never loose) (#316).
    fn has_invalid_unary_shorthand(value: &Value) -> bool {
        match value {
            Value::Object(map) => map.iter().any(|(key, v)| {
                let shorthand = matches!(key.as_str(), "!" | "!!")
                    && matches!(v, Value::Array(a) if a.len() == 1 && a[0].is_object()
                        && !rule_is_valid(&serde_json::json!({ "!": a[0] })));
                shorthand || has_invalid_unary_shorthand(v)
            }),
            Value::Array(items) => items.iter().any(has_invalid_unary_shorthand),
            _ => false,
        }
    }

    /// Whether `value` holds an array with an object item that is not a
    /// valid argument (checked as `{"cat": [item]}`; `{}` is not) (#353):
    /// the pinned schemas take any array as is, the vendored ones check its
    /// items as `args`. (An item valid only where a `resolve` is allowed
    /// counts too: it only skips the comparison.)
    fn has_invalid_array_item(value: &Value) -> bool {
        match value {
            Value::Object(map) => map.values().any(has_invalid_array_item),
            Value::Array(items) => items.iter().any(|item| {
                (item.is_object() && !rule_is_valid(&serde_json::json!({ "cat": [item] })))
                    || has_invalid_array_item(item)
            }),
            _ => false,
        }
    }

    /// Whether a rule of `doc` (a flag's `targeting`, an `$evaluators` entry:
    /// not the variants or metadata, which the schema leaves open) holds an
    /// unary shorthand or a literal array the vendored schemas tightened.
    fn has_tightened_rule(doc: &Value) -> bool {
        let mut doc = doc.clone();
        let mut hit = false;
        for_each_rule(&mut doc, &mut |_, rule| {
            hit |= has_invalid_unary_shorthand(rule) || has_invalid_array_item(rule);
        });
        hit
    }

    /// Differential check of the vendored schemas against the schemas at a
    /// pinned git ref (default: before #342 reshaped them): random
    /// configurations must get the same verdict and the same reported
    /// errors, through `validate_flags_config` (so flag by flag, with the
    /// rule dedupe) against the pinned schemas on the whole document. Run it
    /// when re-vendoring or editing the schemas (needs the git history):
    ///
    /// ```text
    /// FLAGD_SCHEMA_REF=8b99f4e FLAGD_DIFF_N=200000 cargo test --release --lib schemas_match_a_pinned_ref -- --ignored
    /// ```
    #[test]
    #[ignore = "needs git history; run when changing the vendored schemas"]
    fn schemas_match_a_pinned_ref() {
        let git_ref = std::env::var("FLAGD_SCHEMA_REF").unwrap_or_else(|_| "8b99f4e".into());
        let n: usize = std::env::var("FLAGD_DIFF_N")
            .ok()
            .and_then(|n| n.parse().ok())
            .unwrap_or(20_000);
        let seed: u64 = std::env::var("FLAGD_DIFF_SEED")
            .ok()
            .and_then(|n| n.parse().ok())
            .unwrap_or(342);
        let show = |path: &str| {
            let out = std::process::Command::new("git")
                .args(["show", &format!("{git_ref}:{path}")])
                .current_dir(env!("CARGO_MANIFEST_DIR"))
                .output()
                .expect("git");
            assert!(
                out.status.success(),
                "git show {git_ref}:{path}: {}",
                String::from_utf8_lossy(&out.stderr)
            );
            String::from_utf8(out.stdout).unwrap()
        };
        let pinned =
            compile_schemas(&show("schemas/flags.json"), &show("schemas/targeting.json")).unwrap();
        big_stack(move || {
            let mut configs = RandomConfigs(seed.max(1), false);
            let (mut valid, mut tightened, mut differences) = (0, 0, Vec::new());
            for _ in 0..n {
                let config = configs.config();
                let doc: Value = serde_json::from_str(&config).unwrap();
                let want = pinned
                    .schemas
                    .validate(&doc, pinned.schema_index)
                    .map_err(|e| reported_errors(&e));
                let got = validate_flags_config(&config).map_err(|r| r.errors);
                valid += usize::from(want.is_ok());
                // #316 and #353 tightened the verdict on purpose, only for a
                // one-item array under `!` or `!!`, or a literal array, with an
                // invalid rule as an item: the pinned schemas accept it. A document with one may be
                // rejected now (and list more errors); every other document
                // must get the pinned verdict and the same errors.
                if has_tightened_rule(&doc) {
                    if want.is_ok() && got.is_err() {
                        tightened += 1;
                    }
                    if want.is_ok() || got.is_err() {
                        continue;
                    }
                }
                if got != want && differences.len() < 10 {
                    differences.push(format!("{config}\n  pinned: {want:?}\n  now:    {got:?}"));
                }
            }
            assert!(differences.is_empty(), "{}", differences.join("\n"));
            eprintln!(
                "{valid} of {n} configurations valid under {git_ref}, {tightened} of them now rejected (#316, #353)"
            );
            assert!(
                tightened > 0 && tightened * 20 <= valid * 3,
                "{tightened} of {valid} valid configurations now rejected: want some (the generator \
                 reaches the shorthand) and at most 15%"
            );
            assert!(
                valid * 100 >= n * 10,
                "only {valid} of {n} configurations valid (want 10%): the generator needs more valid ones"
            );
        });
    }

    /// A rule at exactly `depth` levels (the innermost is the var) built from
    /// `parts` in turn, each `(before, after, levels)` wrapping the rule so
    /// far, while its levels still fit: the worst validation shapes measured
    /// (#313, #353).
    fn mixed_chain(parts: &[(&str, &str, usize)], depth: usize) -> String {
        let mut rule = r#"{"var":"x"}"#.to_string();
        let mut left = depth - 1;
        for (before, after, levels) in parts.iter().cycle() {
            if *levels > left {
                break;
            }
            left -= levels;
            rule = format!("{before}{rule}{after}");
        }
        rule
    }

    /// The unary shorthand (object and array, one level) and a fractional
    /// bucket's variant (the object and the bucket array, two levels): the
    /// shape that costs the most stack per level (#313).
    fn shorthand_fractional_chain(depth: usize) -> String {
        mixed_chain(
            &[
                (r#"{"fractional":[{"var":"k"},["#, ",1]]}", 2),
                (r#"{"!":["#, "]}", 1),
            ],
            depth,
        )
    }

    /// Literal arrays (#353): `{"cat":[[...]]}` levels, each an object and an
    /// array inside the arguments array, mixed with the unary shorthand.
    fn literal_array_chain(depth: usize) -> String {
        mixed_chain(&[(r#"{"cat":[["#, "]]}", 2), (r#"{"!":["#, "]}", 1)], depth)
    }

    /// The native stack a rule at MAX_RULE_DEPTH needs, as documented on
    /// `validate_flags_config` (#313): validation fits a 1 MiB thread, for
    /// the object chain, the shorthand chain `{"!":[{"!":[...]}]}`, `if`
    /// levels, the shorthand mixed with fractional variants, and literal
    /// arrays (#353; the worst, the shorthand chain, ~700 KiB measured). Frames are several times larger unoptimized and a
    /// stack overflow aborts the test process, so it only runs in release,
    /// as its own invocation (`just test-rust-stack`, and a CI step).
    #[test]
    #[cfg_attr(
        debug_assertions,
        ignore = "needs optimized frames; run with --release"
    )]
    fn validates_within_one_mib_of_stack() {
        let depth = crate::limits::MAX_RULE_DEPTH;
        let shorthand_chain = format!(
            "{}{{\"var\":\"x\"}}{}",
            r#"{"!":["#.repeat(depth - 1),
            "]}".repeat(depth - 1)
        );
        let if_chain = format!(
            "{}{{\"var\":\"x\"}}{}",
            r#"{"if":[{"var":"x"},"#.repeat(depth - 1),
            r#","off"]}"#.repeat(depth - 1)
        );
        for rule in [
            not_chain(depth),
            shorthand_chain,
            if_chain,
            shorthand_fractional_chain(depth),
            literal_array_chain(depth),
            // The default of var is checked as args: a chain of defaults.
            mixed_chain(&[(r#"{"var":["x","#, "]}", 1)], depth),
            // Arrays only: an array inside an array is a level each.
            format!(
                r#"{{"cat":{}{{"var":"x"}}{}}}"#,
                "[".repeat(depth - 1),
                "]".repeat(depth - 1)
            ),
        ] {
            assert!(!rule_depth_exceeds(
                &serde_json::from_str(&rule).unwrap(),
                depth
            ));
            let config = format!(r#"{{"flags":{{"f":{}}}}}"#, flag_with(&rule));
            std::thread::Builder::new()
                .stack_size(1 << 20)
                .spawn(move || assert!(validate_flags_config(&config).is_ok(), "{rule}"))
                .unwrap()
                .join()
                .unwrap();
        }
    }

    #[test]
    fn flag_by_flag_matches_whole_document() {
        // Deep rules need more than a test thread's default stack unoptimized.
        big_stack(|| {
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
                // Rules at and over MAX_RULE_DEPTH (#303).
                format!(
                    r#"{{"flags":{{"a":{}}}}}"#,
                    flag_with(&not_chain(crate::limits::MAX_RULE_DEPTH))
                ),
                format!(
                    r#"{{"flags":{{"a":{}}}}}"#,
                    flag_with(&not_chain(crate::limits::MAX_RULE_DEPTH + 1))
                ),
                format!(
                    r#"{{"flags":{{"a":{flag}}},"$evaluators":{{"r":{}}}}}"#,
                    not_chain(crate::limits::MAX_RULE_DEPTH + 1)
                ),
                // One rule text in several flags is validated once (#342):
                // valid, invalid, in an invalid flag, formatted differently
                // and as the rule of another flag type.
                format!(
                    r#"{{"flags":{{"a":{},"b":{},"c":{}}}}}"#,
                    flag_with(r#"{"if":[{"var":"x"},"on","off"]}"#),
                    flag_with(r#"{"if":[{"var":"x"},"on","off"]}"#),
                    flag_with(r#"{"if": [{"var": "x"}, "on", "off"]}"#)
                ),
                format!(
                    r#"{{"flags":{{"a":{},"b":{}}}}}"#,
                    flag_with(r#"{"bogus":[1]}"#),
                    flag_with(r#"{"bogus":[1]}"#)
                ),
                format!(
                    r#"{{"flags":{{"a":{},"b":{{"state":"ON","defaultVariant":"on","variants":{{"on":true}},"targeting":{{"var":"x"}}}}}}}}"#,
                    flag_with(r#"{"var":"x"}"#)
                ),
                format!(
                    r#"{{"flags":{{"a":{},"b":{{"state":"ENABLED","defaultVariant":"a","variants":{{"a":1}},"targeting":{{"var":"x"}}}},"c":{{"state":"ENABLED","variants":{{"a":1,"b":"x"}},"targeting":{{"var":"x"}}}}}}}}"#,
                    flag_with(r#"{"var":"x"}"#)
                ),
                format!(
                    r#"{{"flags":{{"a":{},"b":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true}},"targeting":{{"var":"x"}},"targeting":{{"bogus":1}}}}}}}}"#,
                    flag_with(r#"{"var":"x"}"#)
                ),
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
                let by_flag = validate_flag_by_flag(config).is_ok();
                if config.contains("\"flags\":{") || config.contains("\"flags\": {") {
                    assert_eq!(by_flag, whole, "{config}");
                } else {
                    assert!(!by_flag || whole, "{config}");
                }
                assert_eq!(validate_flags_config(config).is_ok(), whole, "{config}");
            }
            // The one difference: a configuration at the depth limit.
        });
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

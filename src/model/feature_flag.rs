//! Feature flag models for flagd JSON schema parsing.
//!
//! This module provides data structures for parsing and working with flagd feature flag
//! configurations as defined in the [flagd specification](https://flagd.dev/reference/flag-definitions/).

use crate::limits::{
    resolve_budget, MAX_FLAG_RESOLVED_BYTES, MAX_REF_DEPTH, MAX_REF_EXPANSION, MAX_RESOLVED_BYTES,
    MAX_RESOLVED_DEPTH,
};
use crate::operators::engine;
use datalogic_rs::Logic;
use serde::{Deserialize, Serialize};
use serde_json::value::RawValue;
use std::collections::HashMap;
use std::sync::Arc;

/// Represents a feature flag according to the flagd specification.
///
/// A feature flag contains the state, variants, default variant, optional targeting rules,
/// and optional metadata.
///
/// # Example
///
/// ```
/// use flagd_evaluator::model::FeatureFlag;
/// use serde_json::json;
/// use std::collections::HashMap;
///
/// let flag_json = json!({
///     "state": "ENABLED",
///     "defaultVariant": "on",
///     "variants": {
///         "on": true,
///         "off": false
///     }
/// });
///
/// let flag: FeatureFlag = serde_json::from_value(flag_json).unwrap();
/// assert_eq!(flag.state, "ENABLED");
/// assert_eq!(flag.default_variant, Some("on".to_string()));
/// ```
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct FeatureFlag {
    /// The key/name of the feature flag
    #[serde(skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,

    /// The state of the feature flag (e.g., "ENABLED", "DISABLED")
    pub state: String,

    /// The default variant to use when no targeting rule matches
    #[serde(skip_serializing_if = "Option::is_none")]
    pub default_variant: Option<String>,

    /// Map of variant names to their values (can be any JSON value)
    pub variants: HashMap<String, serde_json::Value>,

    /// Optional targeting rules (JSON Logic expression), as JSON text.
    ///
    /// Kept as text rather than a `serde_json::Value` tree, which takes ~20x
    /// the memory (#277): evaluation uses [`Self::compiled_targeting`]. Flags
    /// parsed by [`ParsingResult`] hold it compact, with sorted keys, and
    /// `$ref`s resolved, so equal rules have equal text.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub targeting: Option<Box<RawValue>>,

    /// Pre-compiled targeting logic for fast evaluation (skipped during serialization)
    #[serde(skip)]
    pub compiled_targeting: Option<Arc<Logic>>,

    /// Why the targeting rule's `$ref`s were not resolved, when a resource
    /// limit stopped them ([`MAX_RESOLVED_DEPTH`], the resolution budget):
    /// evaluation reports it as the PARSE_ERROR message. Set only by
    /// [`ParsingResult`] (a configuration's own value is ignored); carried in
    /// the compile-cache payload, so both evaluation modes report it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolve_error: Option<Box<str>>,

    /// Optional metadata associated with the flag
    #[serde(default)]
    pub metadata: HashMap<String, serde_json::Value>,
}

impl PartialEq for FeatureFlag {
    fn eq(&self, other: &Self) -> bool {
        // Compare all fields except compiled_targeting (which is derived from targeting)
        self.key == other.key
            && self.state == other.state
            && self.default_variant == other.default_variant
            && self.variants == other.variants
            && self.targeting.as_deref().map(RawValue::get)
                == other.targeting.as_deref().map(RawValue::get)
            && self.metadata == other.metadata
            && self.resolve_error == other.resolve_error
    }
}

impl FeatureFlag {
    /// Returns the targeting rule as a JSON string.
    ///
    /// If no targeting rule is defined, returns an empty JSON object string "{}".
    ///
    /// # Example
    ///
    /// ```
    /// use flagd_evaluator::model::FeatureFlag;
    /// use serde_json::json;
    /// use std::collections::HashMap;
    ///
    /// let mut flag = FeatureFlag {
    ///     key: Some("my_flag".to_string()),
    ///     state: "ENABLED".to_string(),
    ///     default_variant: Option::from("on".to_string()),
    ///     variants: HashMap::new(),
    ///     targeting: serde_json::value::to_raw_value(&json!({"==": [1, 1]})).ok(),
    ///     compiled_targeting: None,
    ///     resolve_error: None,
    ///     metadata: HashMap::new(),
    /// };
    ///
    /// let targeting_str = flag.get_targeting();
    /// assert!(targeting_str.contains("=="));
    /// ```
    pub fn get_targeting(&self) -> String {
        self.targeting
            .as_deref()
            .map(|t| t.get().to_string())
            .unwrap_or_else(|| "{}".to_string())
    }

    /// True when the flag has a targeting rule: present and not an empty
    /// object (`{}` means no rule).
    pub fn has_targeting(&self) -> bool {
        self.targeting.as_deref().is_some_and(|t| {
            let t = t.get().trim();
            !(t.starts_with('{') && t[1..].trim_start().starts_with('}'))
        })
    }

    /// The targeting rule parsed as a JSON value (`None` without one).
    pub fn targeting_value(&self) -> Option<serde_json::Value> {
        self.targeting
            .as_deref()
            .and_then(|t| serde_json::from_str(t.get()).ok())
    }

    /// Checks if this flag is different from another flag.
    ///
    /// Compares all fields of the flag using the derived PartialEq implementation.
    /// This includes state, default variant, variants, targeting rules, and metadata.
    ///
    /// # Arguments
    ///
    /// * `other` - The flag to compare against
    ///
    /// # Example
    ///
    /// ```
    /// use flagd_evaluator::model::FeatureFlag;
    /// use serde_json::json;
    /// use std::collections::HashMap;
    ///
    /// let flag1 = FeatureFlag {
    ///     key: Some("test".to_string()),
    ///     state: "ENABLED".to_string(),
    ///     default_variant: Option::from("on".to_string()),
    ///     variants: HashMap::new(),
    ///     targeting: serde_json::value::to_raw_value(&json!({"==": [1, 1]})).ok(),
    ///     compiled_targeting: None,
    ///     resolve_error: None,
    ///     metadata: HashMap::new(),
    /// };
    ///
    /// let mut flag2 = flag1.clone();
    /// flag2.default_variant = Option::from("off".to_string());
    ///
    /// assert!(flag1.is_different_from(&flag2));
    /// ```
    pub fn is_different_from(&self, other: &FeatureFlag) -> bool {
        self != other
    }
}

/// The compiled targeting rules of one parse, by canonical rule text: flags
/// with equal rules share one compiled [`Logic`] (#309). A rule's compiled
/// form depends on its text only (`$flagd.flagKey` and the context are read
/// when it is evaluated).
///
/// It keeps the name of the first flag of each rule, not the rule: a lookup
/// compares the text with that flag's (already parsed) text and takes its
/// compiled rule. Three allocations however many rules: the names one after
/// another, the entries, and the first entry per text hash (entries with the
/// same hash are chained). Copying each rule's text into a key per rule cost
/// a compile-cache load of 10k distinct flags 51 pages (small holes the
/// load's later large buffers can't reuse), and a reload 20 (the copies
/// overlap the previous state).
#[derive(Default)]
struct Rules {
    names: String,
    entries: Vec<RuleEntry>,
    first: HashMap<u64, u32>,
}

/// A flag whose rule is compiled: its name's range in [`Rules::names`], and
/// the next entry with the same text hash.
struct RuleEntry {
    name: std::ops::Range<usize>,
    next: Option<u32>,
}

/// The hash [`Rules`] and [`TextRules`] chain rule texts by.
fn rule_hash(text: &str) -> u64 {
    use std::hash::{Hash, Hasher};
    let mut hasher = std::hash::DefaultHasher::new();
    text.hash(&mut hasher);
    hasher.finish()
}

/// Where [`ParsingResult::prepare_flag`] finds the compiled rule of an equal
/// canonical rule text, and records the rules it compiles.
trait RuleCache {
    fn get(&self, text: &str) -> Option<Arc<Logic>>;
    fn insert(&mut self, text: &str, name: &str, logic: &Arc<Logic>);
}

/// [`Rules`] over the flags parsed so far (the parse keeps every flag).
struct ByName<'a> {
    rules: &'a mut Rules,
    flags: &'a HashMap<String, FeatureFlag>,
}

impl RuleCache for ByName<'_> {
    fn get(&self, text: &str) -> Option<Arc<Logic>> {
        self.rules.get(text, self.flags)
    }
    fn insert(&mut self, text: &str, name: &str, _logic: &Arc<Logic>) {
        self.rules.insert(text, name);
    }
}

/// The compiled rules of a parse that keeps no flags
/// ([`ParsingResult::visit_flags`]): each distinct rule's text and compiled
/// rule, for the duration of the parse.
#[derive(Default)]
struct TextRules {
    texts: String,
    entries: Vec<TextRule>,
    first: HashMap<u64, u32>,
}

/// A compiled rule: its text's range in [`TextRules::texts`], and the next
/// entry with the same text hash.
struct TextRule {
    text: std::ops::Range<usize>,
    logic: Arc<Logic>,
    next: Option<u32>,
}

impl RuleCache for TextRules {
    fn get(&self, text: &str) -> Option<Arc<Logic>> {
        let mut next = self.first.get(&rule_hash(text)).copied();
        while let Some(index) = next {
            let entry = self.entries.get(index as usize)?;
            if self.texts.get(entry.text.clone()) == Some(text) {
                return Some(Arc::clone(&entry.logic));
            }
            next = entry.next;
        }
        None
    }
    fn insert(&mut self, text: &str, _name: &str, logic: &Arc<Logic>) {
        let Ok(index) = u32::try_from(self.entries.len()) else {
            return; // not shared: compiling it again is still correct
        };
        let next = self.first.insert(rule_hash(text), index);
        let start = self.texts.len();
        self.texts.push_str(text);
        self.entries.push(TextRule {
            text: start..self.texts.len(),
            logic: Arc::clone(logic),
            next,
        });
    }
}

impl Rules {
    /// The compiled rule of a flag in `flags` whose rule text is `text`.
    fn get(&self, text: &str, flags: &HashMap<String, FeatureFlag>) -> Option<Arc<Logic>> {
        let mut next = self.first.get(&rule_hash(text)).copied();
        while let Some(index) = next {
            let entry = self.entries.get(index as usize)?;
            let flag = self
                .names
                .get(entry.name.clone())
                .and_then(|name| flags.get(name));
            if let Some(flag) = flag {
                if flag.targeting.as_deref().map(RawValue::get) == Some(text) {
                    if let Some(logic) = &flag.compiled_targeting {
                        return Some(Arc::clone(logic));
                    }
                }
            }
            next = entry.next;
        }
        None
    }

    /// Records that flag `name` (added to the flags next) has the compiled
    /// rule of `text`.
    fn insert(&mut self, text: &str, name: &str) {
        let Ok(index) = u32::try_from(self.entries.len()) else {
            return; // not shared: compiling it again is still correct
        };
        let next = self.first.insert(rule_hash(text), index);
        let start = self.names.len();
        self.names.push_str(name);
        self.entries.push(RuleEntry {
            name: start..self.names.len(),
            next,
        });
    }
}

/// Result of parsing a flagd configuration file.
///
/// Contains the map of feature flags and optional metadata about the flag set.
///
/// # Example
///
/// ```
/// use flagd_evaluator::model::{FeatureFlag, ParsingResult};
/// use serde_json::json;
/// use std::collections::HashMap;
///
/// let config = json!({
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
/// });
///
/// let result = ParsingResult::parse(&config.to_string()).unwrap();
/// assert_eq!(result.flags.len(), 1);
/// assert!(result.flags.contains_key("myFlag"));
/// ```
#[derive(Debug, Clone)]
pub struct ParsingResult {
    /// Map of flag names to their FeatureFlag definitions
    pub flags: HashMap<String, FeatureFlag>,

    /// Optional metadata about the flag set
    pub flag_set_metadata: HashMap<String, serde_json::Value>,
}

/// Receives the flags of [`ParsingResult::visit_flags`].
pub(crate) trait FlagSink {
    /// A parse of `flags` flags starts (again: drop what came before).
    fn start(&mut self, flags: usize);
    /// The next flag, prepared as [`ParsingResult::parse`] prepares it, with
    /// the configuration's flag-set metadata.
    fn flag(
        &mut self,
        key: &str,
        flag: FeatureFlag,
        flag_set_metadata: &HashMap<String, serde_json::Value>,
    );
}

impl ParsingResult {
    /// Parse a flagd JSON configuration string.
    ///
    /// # Arguments
    ///
    /// * `json_str` - JSON string containing the flagd configuration
    ///
    /// # Returns
    ///
    /// Returns `Ok(ParsingResult)` on success, or an error message on failure.
    ///
    /// # Example
    ///
    /// ```
    /// use flagd_evaluator::model::ParsingResult;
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
    /// let result = ParsingResult::parse(config).unwrap();
    /// assert_eq!(result.flags.len(), 1);
    /// ```
    pub fn parse(json_str: &str) -> Result<Self, String> {
        match Self::parse_streaming(json_str) {
            Some(parsed) => Ok(parsed),
            None => {
                // Slow path, only reached for invalid input: reproduce the errors of
                // the document-based parser.
                let config: serde_json::Value = serde_json::from_str(json_str)
                    .map_err(|e| format!("Failed to parse JSON: {}", e))?;
                Self::from_value_with_budget(config, resolve_scope::budget(json_str.len()))
            }
        }
    }

    /// Parses flag by flag from the source text, so the whole document is never
    /// materialised as a `serde_json::Value` (~20x the size of the JSON text).
    /// `None` on any error: the caller falls back to the document-based parser to
    /// report it with the usual message.
    fn parse_streaming(json_str: &str) -> Option<Self> {
        #[derive(Deserialize)]
        struct RawConfig<'a> {
            #[serde(borrow)]
            flags: Option<&'a serde_json::value::RawValue>,
            #[serde(rename = "$evaluators")]
            evaluators: Option<serde_json::Value>,
            metadata: Option<serde_json::Value>,
        }

        // serde would also accept a JSON array for RawConfig; only objects are configs
        if !json_str.trim_start().starts_with('{') {
            return None;
        }
        let raw: RawConfig = serde_json::from_str(json_str).ok()?;
        // BTreeMap: same (sorted) iteration order as serde_json::Map in from_value
        let raw_flags: std::collections::BTreeMap<String, &serde_json::value::RawValue> =
            serde_json::from_str(raw.flags?.get()).ok()?;

        let evaluators: HashMap<String, serde_json::Value> = match raw.evaluators {
            Some(serde_json::Value::Object(map)) => map.into_iter().collect(),
            _ => HashMap::new(),
        };

        let mut budget = resolve_scope::budget(json_str.len());
        let mut flags = HashMap::with_capacity(raw_flags.len());
        let mut rules = Rules::default();
        for (flag_name, flag_raw) in raw_flags {
            let flag: FeatureFlag = serde_json::from_str(flag_raw.get()).ok()?;
            let mut cache = ByName {
                rules: &mut rules,
                flags: &flags,
            };
            let flag =
                Self::prepare_flag(&flag_name, flag, &evaluators, &mut budget, &mut cache).ok()?;
            flags.insert(flag_name, flag);
        }

        let flag_set_metadata = match raw.metadata {
            Some(serde_json::Value::Object(map)) => map.into_iter().collect(),
            _ => HashMap::new(),
        };

        Some(ParsingResult {
            flags,
            flag_set_metadata,
        })
    }

    /// Parses `json_str` as [`parse`](Self::parse) does, but hands each
    /// prepared flag to `sink` in key order (the flag index order) and keeps
    /// none of them: the WASM load, whose state is the binary plans (#309).
    /// Returns the flag-set metadata.
    ///
    /// `sink.start` comes first with the number of flags. If parsing flag by
    /// flag fails, the document-based parser takes over and `start` is called
    /// again: the sink starts over. An error rejects the configuration with
    /// [`parse`](Self::parse)'s message.
    pub(crate) fn visit_flags(
        json_str: &str,
        sink: &mut impl FlagSink,
    ) -> Result<HashMap<String, serde_json::Value>, String> {
        if let Some(metadata) = Self::visit_streaming(json_str, sink) {
            return Ok(metadata);
        }
        let config: serde_json::Value =
            serde_json::from_str(json_str).map_err(|e| format!("Failed to parse JSON: {}", e))?;
        let mut parsed =
            Self::from_value_with_budget(config, resolve_scope::budget(json_str.len()))?;
        let mut keys: Vec<String> = parsed.flags.keys().cloned().collect();
        keys.sort();
        sink.start(keys.len());
        for key in keys {
            if let Some(flag) = parsed.flags.remove(&key) {
                sink.flag(&key, flag, &parsed.flag_set_metadata);
            }
        }
        Ok(parsed.flag_set_metadata)
    }

    /// [`visit_flags`](Self::visit_flags) flag by flag from the source text,
    /// as [`parse_streaming`](Self::parse_streaming); `None` on any error.
    fn visit_streaming(
        json_str: &str,
        sink: &mut impl FlagSink,
    ) -> Option<HashMap<String, serde_json::Value>> {
        #[derive(Deserialize)]
        struct RawConfig<'a> {
            #[serde(borrow)]
            flags: Option<&'a serde_json::value::RawValue>,
            #[serde(rename = "$evaluators")]
            evaluators: Option<serde_json::Value>,
            metadata: Option<serde_json::Value>,
        }

        if !json_str.trim_start().starts_with('{') {
            return None;
        }
        let raw: RawConfig = serde_json::from_str(json_str).ok()?;
        let raw_flags: std::collections::BTreeMap<String, &serde_json::value::RawValue> =
            serde_json::from_str(raw.flags?.get()).ok()?;
        let evaluators: HashMap<String, serde_json::Value> = match raw.evaluators {
            Some(serde_json::Value::Object(map)) => map.into_iter().collect(),
            _ => HashMap::new(),
        };
        let flag_set_metadata: HashMap<String, serde_json::Value> = match raw.metadata {
            Some(serde_json::Value::Object(map)) => map.into_iter().collect(),
            _ => HashMap::new(),
        };

        sink.start(raw_flags.len());
        let mut budget = resolve_scope::budget(json_str.len());
        let mut rules = TextRules::default();
        for (flag_name, flag_raw) in raw_flags {
            let flag: FeatureFlag = serde_json::from_str(flag_raw.get()).ok()?;
            let flag =
                Self::prepare_flag(&flag_name, flag, &evaluators, &mut budget, &mut rules).ok()?;
            sink.flag(&flag_name, flag, &flag_set_metadata);
        }
        Some(flag_set_metadata)
    }

    /// Sets the flag key, resolves `$ref`s and pre-compiles the targeting
    /// rule, or takes the compiled rule of a flag in `flags` (the parse's
    /// flags so far, see `rules`) whose rule has the same canonical text.
    fn prepare_flag(
        flag_name: &str,
        mut flag: FeatureFlag,
        evaluators: &HashMap<String, serde_json::Value>,
        budget: &mut usize,
        rules: &mut impl RuleCache,
    ) -> Result<FeatureFlag, String> {
        // flag-definitions: a string `defaultVariant` "must match the name of
        // one of the variants". Like flagd/core and the JS provider, an invalid
        // one rejects the whole configuration, in both validation modes (#278).
        // An empty one means "no default variant" (code default), as in flagd/core
        // and the evaluation paths, so it is not checked.
        if let Some(default_variant) = flag.default_variant.as_deref().filter(|d| !d.is_empty()) {
            if !flag.variants.contains_key(default_variant) {
                return Err(format!(
                    "flag '{}': defaultVariant '{}' is not one of its variants",
                    flag_name, default_variant
                ));
            }
        }
        flag.key = Some(flag_name.to_string());
        // Only resolution sets it, never the configuration.
        flag.resolve_error = None;

        // Resolve $ref references in targeting rules if evaluators exist.
        // A $ref that cannot be resolved (unknown evaluator, circular, too
        // many hops) fails only this flag, at evaluation time: its targeting
        // stays unresolved and uncompiled, and the `$ref` operator it still
        // contains is a PARSE_ERROR when the flag is evaluated (as in flagd,
        // whose `$ref` substitution leaves unknown references in place). A
        // resolved rule over a resource limit (MAX_RESOLVED_DEPTH, the
        // resolution budget) fails the same way, with the limit as the
        // PARSE_ERROR message (`resolve_error`).
        let Some(raw) = flag.targeting.take() else {
            return Ok(flag);
        };
        // The rule as a tree only while it is resolved and compiled; the flag
        // keeps it as compact text (see `FeatureFlag::targeting`).
        let mut targeting: serde_json::Value = serde_json::from_str(raw.get())
            .map_err(|e| format!("flag '{}': invalid targeting: {}", flag_name, e))?;
        drop(raw);
        let mut compile = true;
        if !evaluators.is_empty() {
            let mut visited = std::collections::HashSet::new();
            // One flag builds at most MAX_FLAG_RESOLVED_BYTES (its tree is
            // in memory at once), and what it builds is taken from the
            // configuration's shared budget (which bounds the total work).
            let flag_cap = (*budget).min(MAX_FLAG_RESOLVED_BYTES);
            let mut flag_budget = flag_cap;
            let result =
                Self::resolve_refs(&targeting, evaluators, &mut visited, 0, 0, &mut flag_budget);
            *budget -= flag_cap - flag_budget;
            resolve_scope::record(
                flag_name,
                flag_cap - flag_budget,
                matches!(
                    result,
                    Err(ResolveError::TooDeep | ResolveError::OverBudget)
                ),
                // Only the shared budget running out depends on the other
                // flags; a flag over its own cap fails alike in any prepare.
                matches!(result, Err(ResolveError::OverBudget))
                    && flag_cap < MAX_FLAG_RESOLVED_BYTES,
            );
            let message = match result {
                Ok(resolved) => {
                    targeting = resolved;
                    None
                }
                Err(ResolveError::Unresolved(_)) => {
                    compile = false;
                    None
                }
                Err(ResolveError::TooDeep) => Some(format!(
                    "resolved targeting nests deeper than the maximum of {} levels",
                    MAX_RESOLVED_DEPTH
                )),
                Err(ResolveError::OverBudget) if flag_cap == MAX_FLAG_RESOLVED_BYTES => {
                    Some(format!(
                        "resolving $refs builds more than {} KB for this flag; \
                         check for evaluators referenced many times over",
                        MAX_FLAG_RESOLVED_BYTES / 1024
                    ))
                }
                Err(ResolveError::OverBudget) => Some(format!(
                    "resolving $refs builds more than {}x the configuration's size \
                     (at most {} MB) across its flags; check for evaluators referenced \
                     many times over",
                    MAX_REF_EXPANSION,
                    MAX_RESOLVED_BYTES / (1024 * 1024)
                )),
            };
            if let Some(message) = message {
                compile = false;
                flag.resolve_error =
                    Some(format!("Failed to resolve targeting: {}", message).into());
            }
        }

        // serde_json's map is sorted: the text is canonical.
        let text = serde_json::value::to_raw_value(&targeting)
            .map_err(|e| format!("flag '{}': invalid targeting: {}", flag_name, e))?;

        // Pre-compile targeting rules for fast evaluation (non-empty rules only)
        if !compile || targeting.as_object().is_some_and(|o| o.is_empty()) {
            // Not compiled: see above.
        } else if let Some(compiled) = rules.get(text.get()) {
            flag.compiled_targeting = Some(compiled);
        } else {
            match engine().compile_arc(&targeting) {
                Ok(compiled) => {
                    rules.insert(text.get(), flag_name, &compiled);
                    flag.compiled_targeting = Some(compiled);
                }
                Err(e) => {
                    // Log warning but don't fail - fall back to runtime compilation
                    eprintln!(
                        "Warning: Failed to pre-compile targeting for flag '{}': {}",
                        flag_name, e
                    );
                }
            }
        }
        flag.targeting = Some(text);
        Ok(flag)
    }

    /// Parse an already-parsed flagd configuration document. Each flag is moved
    /// out of the document instead of cloned.
    pub fn from_value(config: serde_json::Value) -> Result<Self, String> {
        // The `$ref` budget is relative to the size of the configuration text.
        let len = serde_json::to_string(&config).map_or(0, |text| text.len());
        Self::from_value_with_budget(config, resolve_budget(len))
    }

    /// [`Self::from_value`] with a `$ref` resolution budget (see
    /// [`resolve_budget`]) shared by all flags.
    fn from_value_with_budget(
        mut config: serde_json::Value,
        mut budget: usize,
    ) -> Result<Self, String> {
        let evaluators =
            if let Some(eval_obj) = config.get("$evaluators").and_then(|v| v.as_object()) {
                eval_obj
                    .iter()
                    .map(|(k, v)| (k.clone(), v.clone()))
                    .collect()
            } else {
                HashMap::new()
            };

        // `flags` is an object keyed by flag key, or (flagd's `flagdConfig`
        // schema, ADR "Support for Duplicate Flag Keys") an array of flags that
        // each carry their `key`. One configuration holds one flag per key, so
        // a key repeated in the array rejects the configuration (#278).
        let flag_entries: Vec<(String, serde_json::Value)> = match config.get_mut("flags") {
            None => return Err("Missing 'flags' field in configuration".to_string()),
            Some(serde_json::Value::Object(map)) => std::mem::take(map).into_iter().collect(),
            Some(serde_json::Value::Array(items)) => {
                let mut seen = std::collections::HashSet::with_capacity(items.len());
                let mut entries = Vec::with_capacity(items.len());
                for (i, item) in std::mem::take(items).into_iter().enumerate() {
                    let key = match item.get("key") {
                        Some(serde_json::Value::String(k)) if !k.is_empty() => k.clone(),
                        _ => return Err(format!("flags[{}]: missing or invalid 'key'", i)),
                    };
                    if !seen.insert(key.clone()) {
                        return Err(format!("duplicate flag key '{}' in flags array", key));
                    }
                    entries.push((key, item));
                }
                entries
            }
            Some(_) => return Err("'flags' must be an object or an array".to_string()),
        };

        let mut flags = HashMap::with_capacity(flag_entries.len());
        let mut rules = Rules::default();
        for (flag_name, flag_value) in flag_entries {
            let flag: FeatureFlag = serde_json::from_value(flag_value)
                .map_err(|e| format!("Failed to parse flag '{}': {}", flag_name, e))?;
            let mut cache = ByName {
                rules: &mut rules,
                flags: &flags,
            };
            let flag = Self::prepare_flag(&flag_name, flag, &evaluators, &mut budget, &mut cache)?;
            flags.insert(flag_name, flag);
        }

        // Flatten top-level "metadata" object into flag_set_metadata
        let mut flag_set_metadata = HashMap::new();
        if let Some(serde_json::Value::Object(metadata_obj)) = config.get_mut("metadata") {
            for (key, value) in std::mem::take(metadata_obj) {
                flag_set_metadata.insert(key, value);
            }
        }

        Ok(ParsingResult {
            flags,
            flag_set_metadata,
        })
    }

    /// Create an empty ParsingResult.
    pub fn empty() -> Self {
        ParsingResult {
            flags: HashMap::new(),
            flag_set_metadata: HashMap::new(),
        }
    }

    /// Resolves $ref references in a JSON value by replacing them with evaluators.
    ///
    /// This function recursively traverses the JSON structure and replaces any
    /// `{"$ref": "evaluatorName"}` objects with the corresponding evaluator definition
    /// from the evaluators map.
    ///
    /// # Arguments
    /// * `value` - The JSON value to process (typically a targeting rule)
    /// * `evaluators` - Map of evaluator names to their definitions
    /// * `visited` - Set of evaluator names already being resolved (for circular reference detection)
    /// * `depth` - Number of `$ref` hops taken, bounded by [`MAX_REF_DEPTH`]
    /// * `level` - Structural nesting of `value` in the resolved rule (objects
    ///   and arrays entered), bounded by [`MAX_RESOLVED_DEPTH`]: checked here,
    ///   before the deep tree is built, compiled or evaluated (#297)
    /// * `budget` - What this flag may still build, in bytes of resolved
    ///   JSON (estimated; see [`resolve_budget`] and
    ///   [`MAX_FLAG_RESOLVED_BYTES`])
    ///
    /// # Returns
    /// * `Ok(Value)` - The JSON value with all $refs resolved
    /// * `Err(ResolveError)` - A $ref is unknown, circular or too many hops
    ///   away, or the resolved rule would pass a resource limit
    fn resolve_refs(
        value: &serde_json::Value,
        evaluators: &HashMap<String, serde_json::Value>,
        visited: &mut std::collections::HashSet<String>,
        depth: usize,
        level: usize,
        budget: &mut usize,
    ) -> Result<serde_json::Value, ResolveError> {
        use serde_json::{Map, Value};

        if matches!(value, Value::Object(_) | Value::Array(_)) && level >= MAX_RESOLVED_DEPTH {
            return Err(ResolveError::TooDeep);
        }

        if depth > MAX_REF_DEPTH {
            return Err(ResolveError::Unresolved(format!(
                "$ref resolution depth limit of {} exceeded; check for excessively deep evaluator chains",
                MAX_REF_DEPTH
            )));
        }

        // What `$ref`s copy out of evaluators (depth > 0) is charged its
        // estimated size; the flag's own rule is not, so a flag without `$ref`s
        // never fails on the budget. A `{"$ref"}` costs nothing itself: the
        // evaluator it resolves to is charged instead.
        let is_ref = matches!(value, Value::Object(obj)
            if obj.len() == 1 && matches!(obj.get("$ref"), Some(Value::String(_))));
        if depth > 0 && !is_ref {
            let cost = match value {
                Value::String(text) => text.len() + 2,
                Value::Object(obj) => 2 + obj.keys().map(|k| k.len() + 4).sum::<usize>(),
                _ => 2,
            };
            *budget = budget.checked_sub(cost).ok_or(ResolveError::OverBudget)?;
        }

        match value {
            Value::Object(obj) => {
                // Check if this is a $ref object
                if is_ref {
                    if let Some(Value::String(ref_name)) = obj.get("$ref") {
                        // Check for circular references
                        if visited.contains(ref_name) {
                            return Err(ResolveError::Unresolved(format!(
                                "Circular reference detected in evaluator: {}",
                                ref_name
                            )));
                        }

                        // Look up the evaluator
                        let evaluator = evaluators.get(ref_name).ok_or_else(|| {
                            ResolveError::Unresolved(format!(
                                "Evaluator '{}' not found in $evaluators",
                                ref_name
                            ))
                        })?;

                        // Add to visited set and recurse
                        visited.insert(ref_name.clone());
                        let resolved = Self::resolve_refs(
                            evaluator,
                            evaluators,
                            visited,
                            depth + 1,
                            level,
                            budget,
                        )?;
                        visited.remove(ref_name);

                        return Ok(resolved);
                    }
                }

                // Not a $ref, recursively resolve any nested $refs without incrementing depth.
                // depth only counts $ref hops; level counts the structural nesting.
                let mut resolved_obj = Map::new();
                for (key, val) in obj {
                    resolved_obj.insert(
                        key.clone(),
                        Self::resolve_refs(val, evaluators, visited, depth, level + 1, budget)?,
                    );
                }
                Ok(Value::Object(resolved_obj))
            }
            Value::Array(arr) => {
                // Recursively resolve $refs in array elements without incrementing depth.
                let mut resolved_arr = Vec::with_capacity(arr.len());
                for item in arr {
                    resolved_arr.push(Self::resolve_refs(
                        item,
                        evaluators,
                        visited,
                        depth,
                        level + 1,
                        budget,
                    )?);
                }
                Ok(Value::Array(resolved_arr))
            }
            // Primitives don't contain $refs
            _ => Ok(value.clone()),
        }
    }
}

/// Why [`ParsingResult::resolve_refs`] did not resolve a rule.
enum ResolveError {
    /// A `$ref` is unknown, circular or too many hops away: the rule keeps
    /// it, and evaluating it is a PARSE_ERROR (as in flagd).
    Unresolved(#[allow(dead_code)] String),
    /// The resolved rule nests deeper than [`MAX_RESOLVED_DEPTH`].
    TooDeep,
    /// Resolving spent the budget it was given (the flag's own cap or what
    /// is left of the configuration's): the caller says which.
    OverBudget,
}

/// What an incremental prepare (`compile_cache::prepare_flags_since`) needs
/// from a parse: a `$ref` budget other than the configuration's own (what
/// the flags it does not parse again left over), and what each flag took
/// from it. Off unless [`resolve_scope::scoped`] runs the parse.
pub(crate) mod resolve_scope {
    use crate::limits::resolve_budget;
    use std::cell::RefCell;
    use std::collections::{HashMap, HashSet};

    /// What a scoped parse recorded.
    #[derive(Debug, Default)]
    pub(crate) struct Recorded {
        /// `$ref` budget each flag took (flags without `$ref` resolution are
        /// absent: they took nothing).
        pub costs: HashMap<String, usize>,
        /// Flags whose resolution stopped at a resource limit (depth, budget):
        /// their result depends on what the other flags left, so they are
        /// never reused.
        pub limited: HashSet<String>,
        /// Some flag ran out of the configuration's shared budget (not of its
        /// own `MAX_FLAG_RESOLVED_BYTES` cap).
        pub exhausted: bool,
    }

    struct Scope {
        budget: Option<usize>,
        recorded: Recorded,
    }

    thread_local! {
        static SCOPE: RefCell<Option<Scope>> = const { RefCell::new(None) };
    }

    /// Runs `f` (a parse) with the `$ref` budget `budget` (the configuration's
    /// own when `None`) and returns what it recorded.
    /// A scope inside another one records apart: the outer one is
    /// restored when it ends.
    pub(crate) fn scoped<R>(budget: Option<usize>, f: impl FnOnce() -> R) -> (R, Recorded) {
        let outer = SCOPE.with(|s| {
            s.borrow_mut().replace(Scope {
                budget,
                recorded: Recorded::default(),
            })
        });
        let r = f();
        let scope = SCOPE.with(|s| std::mem::replace(&mut *s.borrow_mut(), outer));
        (r, scope.map(|s| s.recorded).unwrap_or_default())
    }

    /// The `$ref` budget of a configuration of `config_len` bytes.
    pub(super) fn budget(config_len: usize) -> usize {
        SCOPE
            .with(|s| s.borrow().as_ref().and_then(|s| s.budget))
            .unwrap_or_else(|| resolve_budget(config_len))
    }

    /// Records that flag `key` took `cost` of the budget; `limited` when a
    /// limit stopped its resolution, `exhausted` when the shared budget did.
    pub(super) fn record(key: &str, cost: usize, limited: bool, exhausted: bool) {
        SCOPE.with(|s| {
            if let Some(s) = s.borrow_mut().as_mut() {
                let r = &mut s.recorded;
                // A parse that falls back to the document parser prepares
                // the flags again: the later record replaces the earlier.
                r.costs.insert(key.to_string(), cost);
                if limited {
                    r.limited.insert(key.to_string());
                } else {
                    r.limited.remove(key);
                }
                r.exhausted |= exhausted;
            }
        })
    }
}

#[cfg(test)]
mod streaming_parse_tests {
    use super::*;

    /// Flags with equal rules (after `$ref` resolution, in canonical text)
    /// share one compiled rule; different rules don't (#309).
    #[test]
    fn equal_rules_share_one_compiled_rule() {
        let config = r#"{
            "$evaluators": {"premium": {"==": [{"var": "tier"}, "premium"]}},
            "flags": {
                "a": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                      "targeting": {"if": [{"==": [{"var": "tier"}, "premium"]}, "on", "off"]}},
                "b": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                      "targeting": {"if": [{"$ref": "premium"}, "on", "off"]}},
                "c": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                      "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}}
            }
        }"#;
        for parsed in [
            ParsingResult::parse(config).unwrap(),
            ParsingResult::from_value(serde_json::from_str(config).unwrap()).unwrap(),
        ] {
            let rule = |key: &str| parsed.flags[key].compiled_targeting.clone().unwrap();
            assert!(Arc::ptr_eq(&rule("a"), &rule("b")), "equal rules");
            assert!(!Arc::ptr_eq(&rule("a"), &rule("c")), "different rules");
        }
    }

    fn via_value(json: &str) -> Result<ParsingResult, String> {
        let config: serde_json::Value =
            serde_json::from_str(json).map_err(|e| format!("Failed to parse JSON: {}", e))?;
        ParsingResult::from_value(config)
    }

    #[test]
    fn streaming_parse_matches_document_parse() {
        let ok = [
            r#"{"flags":{"a":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}}}"#,
            r#"{"metadata":{"id":"set","version":2},"flags":{"b":{"state":"DISABLED","defaultVariant":"x","variants":{"x":"x"},"metadata":{"m":1}},
               "c":{"state":"ENABLED","defaultVariant":"x","variants":{"x":1,"y":2},"targeting":{"if":[{"$ref":"r"},"y",null]}}},
               "$evaluators":{"r":{"==":[{"var":"k"},"v"]}}}"#,
            r#"{"flags":{"e":{"state":"ENABLED","defaultVariant":"x","variants":{"x":1},"targeting":{}}},"$schema":"s","extra":[1,2]}"#,
            r#"{"flags":{}}"#,
        ];
        for json in ok {
            let a = ParsingResult::parse(json).unwrap();
            let b = via_value(json).unwrap();
            assert_eq!(a.flags, b.flags, "{json}");
            assert_eq!(a.flag_set_metadata, b.flag_set_metadata, "{json}");
        }
        let bad = [
            r#"{"flags":{"a":{"state":"ENABLED"}}}"#,
            r#"{"flags":{"a":{"state":"ENABLED","variants":{},"targeting":{"$ref":"missing"}}},"$evaluators":{"x":true}}"#,
            r#"{"flags":null}"#,
            r#"{"flags":[]}"#,
            r#"{"nope":{}}"#,
            r#"[{"a":{"state":"ENABLED","variants":{}}},null,null]"#,
            r#"{"flags":{"#,
            r#"{"flags":{},"flags":{"a":{"state":"ENABLED","variants":{}}}}"#,
        ];
        for json in bad {
            let a = ParsingResult::parse(json).map(|r| r.flags.len());
            let b = via_value(json).map(|r| r.flags.len());
            assert_eq!(a, b, "{json}");
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// A config whose flag `f` resolves, through `$ref` hops of at most 20
    /// levels each (within every per-text limit), to a rule of exactly
    /// `levels` nested objects (`{"!": ...}`; #297).
    fn resolved_depth_config(levels: usize) -> String {
        // Root `{"!": {"$ref": "e0"}}` (1 level) + evaluators + leaf `{"var": "x"}`.
        let nest =
            |n: usize, leaf: String| format!("{}{}{}", r#"{"!":"#.repeat(n), leaf, "}".repeat(n));
        let mut rest = levels - 2;
        let mut evaluators = Vec::new();
        while rest > 0 {
            let n = rest.min(20);
            rest -= n;
            let h = evaluators.len();
            let leaf = if rest > 0 {
                format!(r#"{{"$ref":"e{}"}}"#, h + 1)
            } else {
                r#"{"var":"x"}"#.to_string()
            };
            evaluators.push(format!(r#""e{}":{}"#, h, nest(n, leaf)));
        }
        format!(
            r#"{{"$evaluators":{{{}}},"flags":{{"f":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{{"!":{{"$ref":"e0"}}}}}}}}}}"#,
            evaluators.join(",")
        )
    }

    #[test]
    fn test_resolved_depth_limit() {
        // Resolving and compiling recurse per level: debug frames need more
        // than a test thread's default stack.
        std::thread::Builder::new()
            .stack_size(64 << 20)
            .spawn(|| {
                // At the limit the rule resolves.
                let at = ParsingResult::parse(&resolved_depth_config(MAX_RESOLVED_DEPTH)).unwrap();
                let f = &at.flags["f"];
                assert!(!f.targeting.as_ref().unwrap().get().contains("$ref"));
                assert!(f.resolve_error.is_none());
                // A shallower rule through the same chain resolves and compiles.
                let ok = ParsingResult::parse(&resolved_depth_config(200)).unwrap();
                assert!(ok.flags["f"].compiled_targeting.is_some());

                // Over it, resolution stops: the source rule is kept unresolved
                // and uncompiled, with the limit as the reason.
                let over =
                    ParsingResult::parse(&resolved_depth_config(MAX_RESOLVED_DEPTH + 1)).unwrap();
                let f = &over.flags["f"];
                assert!(f.compiled_targeting.is_none());
                assert!(f.targeting.as_ref().unwrap().get().contains("$ref"));
                let reason = f.resolve_error.as_deref().unwrap();
                assert!(
                    reason.contains("deeper than the maximum of 256 levels"),
                    "{reason}"
                );
            })
            .unwrap()
            .join()
            .unwrap();
    }

    /// A configuration whose flag `f` refers to an evaluator chain that
    /// refers to the next evaluator twice per hop (2^63 leaves), with flags
    /// `a` and `g` (3 hops, before and after `f`), `z` (no `$ref`, after `f`),
    /// and `pad` bytes of padding in `z`'s variant.
    fn fan_out_config(pad: usize) -> String {
        let hops = 64;
        let evaluators: Vec<String> = (0..hops)
            .map(|h| {
                if h + 1 < hops {
                    format!(
                        r#""e{h}":{{"and":[{{"$ref":"e{n}"}},{{"$ref":"e{n}"}}]}}"#,
                        n = h + 1
                    )
                } else {
                    format!(r#""e{h}":{{"var":"x"}}"#)
                }
            })
            .collect();
        let flag = |name: &str, targeting: &str| {
            format!(
                r#""{name}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":false}},"targeting":{targeting}}}"#
            )
        };
        let short = format!(r#"{{"$ref":"e{}"}}"#, hops - 3);
        format!(
            r#"{{"$evaluators":{{{}}},"flags":{{{},{},{},{},"z":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":true,"off":"{}"}},"targeting":{{"if":[{{"var":"x"}},"on","off"]}}}}}}}}"#,
            evaluators.join(","),
            flag("a", &short),
            flag("f", r#"{"$ref":"e0"}"#),
            flag("g", &short),
            flag("y", r#"{"if":[true,"on","off"]}"#),
            "p".repeat(pad)
        )
    }

    /// Fan-out in a small configuration: the shared budget (16x its size)
    /// stops it in milliseconds and `f` keeps the reason. `a` (resolved
    /// first) is fine; `g` (resolved after `f` spent the budget) fails
    /// because it has `$ref`s; `y` and `z` have none and are not charged.
    #[test]
    fn test_resolve_budget_stops_fan_out() {
        let config = fan_out_config(0);
        let start = std::time::Instant::now();
        let parsed = ParsingResult::parse(&config).unwrap();
        assert!(start.elapsed() < std::time::Duration::from_secs(5));
        let reason = parsed.flags["f"].resolve_error.as_deref().unwrap();
        assert!(reason.contains("16x the configuration's size"), "{reason}");
        assert!(parsed.flags["f"].compiled_targeting.is_none());
        let g = parsed.flags["g"].resolve_error.as_deref().unwrap();
        assert!(g.contains("16x the configuration's size"), "{g}");
        for name in ["a", "y", "z"] {
            assert!(parsed.flags[name].resolve_error.is_none(), "{name}");
            assert!(parsed.flags[name].compiled_targeting.is_some(), "{name}");
        }
        // The budget is relative to the configuration's size.
        assert_eq!(
            resolve_budget(config.len()),
            config.len() * crate::limits::MAX_REF_EXPANSION
        );
    }

    /// Fan-out in a configuration whose budget is over 1 MiB: `f` stops at
    /// its own cap (`MAX_FLAG_RESOLVED_BYTES`), and `g`, resolved after it,
    /// still resolves from what is left of the shared budget.
    #[test]
    fn test_flag_resolve_cap_stops_fan_out() {
        let config = fan_out_config(128 * 1024);
        assert!(resolve_budget(config.len()) > 2 * MAX_FLAG_RESOLVED_BYTES);
        let start = std::time::Instant::now();
        let parsed = ParsingResult::parse(&config).unwrap();
        assert!(start.elapsed() < std::time::Duration::from_secs(10));
        let reason = parsed.flags["f"].resolve_error.as_deref().unwrap();
        assert!(reason.contains("1024 KB for this flag"), "{reason}");
        for name in ["a", "g", "y", "z"] {
            assert!(parsed.flags[name].resolve_error.is_none(), "{name}");
            assert!(parsed.flags[name].compiled_targeting.is_some(), "{name}");
        }
    }

    /// `resolveError` in a configuration does not set the flag's reason.
    #[test]
    fn test_resolve_error_not_read_from_config() {
        let parsed = ParsingResult::parse(
            r#"{"flags":{"f":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true},"resolveError":"x","targeting":{"if":[true,"on",null]}}}}"#,
        )
        .unwrap();
        assert!(parsed.flags["f"].resolve_error.is_none());
        assert!(parsed.flags["f"].compiled_targeting.is_some());
    }

    #[test]
    fn test_basic_flag_parsing() {
        let config = r#"{
            "flags": {
                "myBoolFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "on"
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 1);

        let flag = result.flags.get("myBoolFlag").unwrap();
        assert_eq!(flag.state, "ENABLED");
        assert_eq!(flag.default_variant.clone().unwrap(), "on");
        assert_eq!(flag.variants.len(), 2);
        assert_eq!(flag.variants.get("on"), Some(&json!(true)));
        assert_eq!(flag.variants.get("off"), Some(&json!(false)));
        assert!(flag.targeting.is_none());
    }

    #[test]
    fn test_flag_with_targeting() {
        let config = r#"{
            "flags": {
                "isColorYellow": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {
                                "==": [
                                    {"var": ["color"]},
                                    "yellow"
                                ]
                            },
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        let flag = result.flags.get("isColorYellow").unwrap();

        assert!(flag.targeting.is_some());
        let targeting_str = flag.get_targeting();
        assert!(targeting_str.contains("if"));
        assert!(targeting_str.contains("yellow"));
    }

    #[test]
    fn test_flag_with_metadata() {
        let config = r#"{
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true
                    },
                    "defaultVariant": "on",
                    "metadata": {
                        "description": "A test flag",
                        "version": 1
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        let flag = result.flags.get("myFlag").unwrap();

        assert_eq!(flag.metadata.len(), 2);
        assert_eq!(
            flag.metadata.get("description"),
            Some(&json!("A test flag"))
        );
        assert_eq!(flag.metadata.get("version"), Some(&json!(1)));
    }

    #[test]
    fn test_multiple_flags() {
        let config = r#"{
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                },
                "flag2": {
                    "state": "DISABLED",
                    "variants": {"off": false},
                    "defaultVariant": "off"
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 2);
        assert!(result.flags.contains_key("flag1"));
        assert!(result.flags.contains_key("flag2"));
    }

    #[test]
    fn test_flag_set_metadata() {
        let config = r#"{
            "$schema": "https://flagd.dev/schema/v0/flags.json",
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                }
            },
            "metadata": {
                "environment": "production",
                "version": 2
            },
            "$evaluators": {
                "emailWithFaas": {
                    "in": ["@faas.com", {"var": ["email"]}]
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 1);

        // Check that flag_set_metadata contains only the flattened "metadata" object
        // $schema and $evaluators should NOT be in flag_set_metadata
        assert!(!result.flag_set_metadata.contains_key("$schema"));
        assert!(!result.flag_set_metadata.contains_key("$evaluators"));

        // Metadata fields should be flattened
        assert_eq!(
            result.flag_set_metadata.get("environment"),
            Some(&json!("production"))
        );
        assert_eq!(result.flag_set_metadata.get("version"), Some(&json!(2)));
    }

    #[test]
    fn test_invalid_json() {
        let config = "not valid json";
        let result = ParsingResult::parse(config);
        assert!(result.is_err());
        assert!(result.unwrap_err().contains("Failed to parse JSON"));
    }

    #[test]
    fn test_missing_flags_field() {
        let config = r#"{"other": "data"}"#;
        let result = ParsingResult::parse(config);
        assert!(result.is_err());
        assert!(result.unwrap_err().contains("Missing 'flags' field"));
    }

    #[test]
    fn test_flags_not_object_or_array() {
        let config = r#"{"flags": "not an object"}"#;
        let result = ParsingResult::parse(config);
        assert!(result.is_err());
        assert!(result
            .unwrap_err()
            .contains("'flags' must be an object or an array"));
    }

    #[test]
    fn test_flags_as_array() {
        let config = r#"{"flags": [
            {"key": "a", "state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"},
            {"key": "b", "state": "DISABLED", "variants": {"x": 1}}
        ]}"#;
        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 2);
        assert_eq!(result.flags["a"].key.as_deref(), Some("a"));
        assert_eq!(result.flags["b"].state, "DISABLED");
    }

    #[test]
    fn test_flags_array_rejects_duplicate_and_missing_keys() {
        let dup = r#"{"flags": [
            {"key": "a", "state": "ENABLED", "variants": {"on": true}},
            {"key": "a", "state": "DISABLED", "variants": {"on": true}}
        ]}"#;
        let err = ParsingResult::parse(dup).err().unwrap();
        assert!(err.contains("duplicate flag key 'a'"), "{err}");
        for missing in [
            r#"{"flags": [{"state": "ENABLED", "variants": {"on": true}}]}"#,
            r#"{"flags": [{"key": "", "state": "ENABLED", "variants": {"on": true}}]}"#,
            r#"{"flags": [{"key": 1, "state": "ENABLED", "variants": {"on": true}}]}"#,
            r#"{"flags": ["a"]}"#,
        ] {
            let err = ParsingResult::parse(missing).err().unwrap();
            assert!(err.contains("flags[0]: missing or invalid 'key'"), "{err}");
        }
    }

    #[test]
    fn test_default_variant_not_in_variants_is_rejected() {
        let config = r#"{"flags": {
            "good": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"},
            "bad": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "nope"}
        }}"#;
        let err = ParsingResult::parse(config).err().unwrap();
        assert!(
            err.contains("flag 'bad': defaultVariant 'nope' is not one of its variants"),
            "{err}"
        );
        // Absent, null or empty defaultVariant stays valid ("no default variant").
        let ok = r#"{"flags": {
            "a": {"state": "ENABLED", "variants": {"on": true}},
            "b": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": null},
            "c": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": ""}
        }}"#;
        assert!(ParsingResult::parse(ok).is_ok());
    }

    #[test]
    fn test_invalid_flag_structure() {
        let config = r#"{
            "flags": {
                "badFlag": {
                    "state": "ENABLED"
                }
            }
        }"#;
        let result = ParsingResult::parse(config);
        assert!(result.is_err());
        assert!(result
            .unwrap_err()
            .contains("Failed to parse flag 'badFlag'"));
    }

    #[test]
    fn test_empty_flags() {
        let config = r#"{"flags": {}}"#;
        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 0);
    }

    #[test]
    fn test_get_targeting_with_rule() {
        let flag = FeatureFlag {
            key: Some("test_flag".to_string()),
            state: "ENABLED".to_string(),
            default_variant: Option::from("on".to_string()),
            variants: HashMap::new(),
            targeting: serde_json::value::to_raw_value(&json!({"==": [1, 1]})).ok(),
            compiled_targeting: None,
            resolve_error: None,
            metadata: HashMap::new(),
        };

        let targeting = flag.get_targeting();
        assert!(targeting.contains("=="));
        assert_ne!(targeting, "{}");
    }

    #[test]
    fn test_get_targeting_without_rule() {
        let flag = FeatureFlag {
            key: Some("test_flag".to_string()),
            state: "ENABLED".to_string(),
            default_variant: Option::from("on".to_string()),
            variants: HashMap::new(),
            targeting: None,
            compiled_targeting: None,
            resolve_error: None,
            metadata: HashMap::new(),
        };

        let targeting = flag.get_targeting();
        assert_eq!(targeting, "{}");
    }

    #[test]
    fn test_flag_with_different_variant_types() {
        let config = r#"{
            "flags": {
                "multiTypeFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "string": "value",
                        "number": 42,
                        "float": 3.14,
                        "bool": true,
                        "object": {"key": "val"},
                        "array": [1, 2, 3]
                    },
                    "defaultVariant": "string"
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        let flag = result.flags.get("multiTypeFlag").unwrap();

        assert_eq!(flag.variants.len(), 6);
        assert_eq!(flag.variants.get("string"), Some(&json!("value")));
        assert_eq!(flag.variants.get("number"), Some(&json!(42)));
        assert_eq!(flag.variants.get("bool"), Some(&json!(true)));
    }

    #[test]
    fn test_empty_parsing_result() {
        let result = ParsingResult::empty();
        assert_eq!(result.flags.len(), 0);
        assert_eq!(result.flag_set_metadata.len(), 0);
    }

    #[test]
    fn test_flag_equality() {
        let flag1 = FeatureFlag {
            key: Some("test_flag".to_string()),
            state: "ENABLED".to_string(),
            default_variant: Option::from("on".to_string()),
            variants: HashMap::new(),
            targeting: None,
            compiled_targeting: None,
            resolve_error: None,
            metadata: HashMap::new(),
        };

        let flag2 = FeatureFlag {
            key: Some("test_flag".to_string()),
            state: "ENABLED".to_string(),
            default_variant: Option::from("on".to_string()),
            variants: HashMap::new(),
            targeting: None,
            compiled_targeting: None,
            resolve_error: None,
            metadata: HashMap::new(),
        };

        assert_eq!(flag1, flag2);
    }

    #[test]
    fn test_flag_serialization() {
        let mut variants = HashMap::new();
        variants.insert("on".to_string(), json!(true));
        variants.insert("off".to_string(), json!(false));

        let flag = FeatureFlag {
            key: Some("test_flag".to_string()),
            state: "ENABLED".to_string(),
            default_variant: Option::from("on".to_string()),
            variants,
            targeting: serde_json::value::to_raw_value(&json!({"==": [1, 1]})).ok(),
            compiled_targeting: None,
            resolve_error: None,
            metadata: HashMap::new(),
        };

        let serialized = serde_json::to_string(&flag).unwrap();
        let deserialized: FeatureFlag = serde_json::from_str(&serialized).unwrap();

        assert_eq!(flag, deserialized);
    }

    #[test]
    fn test_flag_deserialization_with_camel_case() {
        let json = r#"{
            "state": "ENABLED",
            "defaultVariant": "on",
            "variants": {"on": true},
            "targeting": {"==": [1, 1]},
            "metadata": {"key": "value"}
        }"#;

        let flag: FeatureFlag = serde_json::from_str(json).unwrap();
        assert_eq!(flag.state, "ENABLED");
        assert_eq!(flag.default_variant.clone().unwrap(), "on");
        assert!(flag.targeting.is_some());
        assert_eq!(flag.metadata.get("key"), Some(&json!("value")));
    }

    #[test]
    fn test_flag_key_set_during_parsing() {
        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                },
                "anotherFlag": {
                    "state": "DISABLED",
                    "variants": {"off": false},
                    "defaultVariant": "off"
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();

        // Verify keys are set correctly
        let test_flag = result.flags.get("testFlag").unwrap();
        assert_eq!(test_flag.key, Some("testFlag".to_string()));

        let another_flag = result.flags.get("anotherFlag").unwrap();
        assert_eq!(another_flag.key, Some("anotherFlag".to_string()));
    }

    #[test]
    fn test_evaluators_with_simple_ref() {
        let config = r#"{
            "$evaluators": {
                "isAdmin": {
                    "in": ["admin@", {"var": "email"}]
                }
            },
            "flags": {
                "adminFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"$ref": "isAdmin"},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 1);

        // Verify evaluators are used for $ref resolution (not stored in flag_set_metadata)
        assert!(!result.flag_set_metadata.contains_key("$evaluators"));

        // Verify the $ref was resolved in the targeting rule
        let flag = result.flags.get("adminFlag").unwrap();
        let targeting = flag.targeting_value().unwrap();

        // The $ref should be replaced with the actual evaluator rule
        let targeting_obj = targeting.as_object().unwrap();
        assert!(targeting_obj.contains_key("if"));

        let if_array = targeting_obj.get("if").unwrap().as_array().unwrap();
        // First element should be the resolved evaluator (not a $ref)
        let first_elem = &if_array[0];
        assert!(first_elem.is_object());
        let first_obj = first_elem.as_object().unwrap();
        assert!(first_obj.contains_key("in"));
        assert!(!first_obj.contains_key("$ref"));
    }

    #[test]
    fn test_evaluators_with_nested_ref() {
        let config = r#"{
            "$evaluators": {
                "isAdmin": {
                    "in": ["admin@", {"var": "email"}]
                },
                "isEnabled": {
                    "and": [
                        {"$ref": "isAdmin"},
                        {"==": [{"var": "enabled"}, true]}
                    ]
                }
            },
            "flags": {
                "featureFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"$ref": "isEnabled"},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        let flag = result.flags.get("featureFlag").unwrap();
        let targeting = flag.targeting_value().unwrap();

        // Verify nested $ref is resolved
        let targeting_str = targeting.to_string();
        assert!(!targeting_str.contains("$ref"));
        assert!(targeting_str.contains("in"));
        assert!(targeting_str.contains("admin@"));
    }

    #[test]
    fn test_evaluators_missing_ref_error() {
        let config = r#"{
            "$evaluators": {
                "isAdmin": {
                    "in": ["admin@", {"var": "email"}]
                }
            },
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"$ref": "nonExistentRule"},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        // Only the flag fails, when it is evaluated: the set still loads,
        // with the unresolved targeting left uncompiled.
        let result = ParsingResult::parse(config).unwrap();
        let flag = &result.flags["testFlag"];
        assert!(flag.compiled_targeting.is_none());
        assert_eq!(
            flag.targeting_value().unwrap()["if"][0],
            serde_json::json!({"$ref": "nonExistentRule"})
        );
    }

    #[test]
    fn test_evaluators_circular_ref_error() {
        let config = r#"{
            "$evaluators": {
                "rule1": {
                    "$ref": "rule2"
                },
                "rule2": {
                    "$ref": "rule1"
                }
            },
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "$ref": "rule1"
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert!(result.flags["testFlag"].compiled_targeting.is_none());
    }

    #[test]
    fn test_evaluators_with_multiple_flags() {
        let config = r#"{
            "$evaluators": {
                "isAdmin": {
                    "in": ["admin@", {"var": "email"}]
                },
                "isPremium": {
                    "==": [{"var": "tier"}, "premium"]
                }
            },
            "flags": {
                "adminFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [{"$ref": "isAdmin"}, "on", "off"]
                    }
                },
                "premiumFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [{"$ref": "isPremium"}, "on", "off"]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 2);

        // Both flags should have resolved $refs
        let admin_flag = result.flags.get("adminFlag").unwrap();
        let admin_targeting = admin_flag.targeting_value().unwrap().to_string();
        assert!(!admin_targeting.contains("$ref"));
        assert!(admin_targeting.contains("in"));

        let premium_flag = result.flags.get("premiumFlag").unwrap();
        let premium_targeting = premium_flag.targeting_value().unwrap().to_string();
        assert!(!premium_targeting.contains("$ref"));
        assert!(premium_targeting.contains("=="));
    }

    #[test]
    fn test_flags_without_evaluators() {
        // Flags should work fine without $evaluators
        let config = r#"{
            "flags": {
                "simpleFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "user"}, "admin"]},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        assert_eq!(result.flags.len(), 1);
        let flag = result.flags.get("simpleFlag").unwrap();
        assert!(flag.targeting.is_some());
    }

    #[test]
    fn test_evaluators_with_complex_nested_structure() {
        let config = r#"{
            "$evaluators": {
                "baseRule": {
                    "==": [{"var": "status"}, "active"]
                },
                "compositeRule": {
                    "and": [
                        {"$ref": "baseRule"},
                        {">=": [{"var": "age"}, 18]}
                    ]
                }
            },
            "flags": {
                "complexFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {
                                "or": [
                                    {"$ref": "compositeRule"},
                                    {"==": [{"var": "override"}, true]}
                                ]
                            },
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let result = ParsingResult::parse(config).unwrap();
        let flag = result.flags.get("complexFlag").unwrap();
        let targeting = flag.targeting_value().unwrap();

        // Verify all $refs are resolved deeply
        let targeting_str = targeting.to_string();
        assert!(!targeting_str.contains("$ref"));
        assert!(targeting_str.contains("status"));
        assert!(targeting_str.contains("active"));
        assert!(targeting_str.contains("age"));
    }
}

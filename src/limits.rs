//! Resource limits for the flagd evaluator.
//!
//! These constants define the maximum sizes and depths accepted by the evaluator
//! to prevent resource exhaustion from adversarial or accidentally oversized inputs.

/// Maximum size of a flag configuration payload passed to `update_state` or
/// `prepare_flags`, and of the flag payload passed to `eval_compile_bin`.
///
/// 100 MB covers ~125,000 complex flags at ~800 bytes each — far more than any
/// real-world deployment. The limit prevents accidental or adversarial OOM.
pub const MAX_CONFIG_BYTES: usize = 100 * 1024 * 1024;

/// Checks a payload length against [`MAX_CONFIG_BYTES`]; `what` names the
/// payload in the error message ("Config", "Flag payload").
///
/// Takes only the length, so an export can reject an oversized payload before
/// it reads any memory.
pub fn check_config_size(what: &str, len: usize) -> Result<(), String> {
    if len > MAX_CONFIG_BYTES {
        return Err(format!(
            "{} size ({} bytes) exceeds the maximum allowed size of {} bytes (100 MB)",
            what, len, MAX_CONFIG_BYTES
        ));
    }
    Ok(())
}

/// Maximum size of an evaluation context payload passed to `evaluate`.
///
/// 1 MB covers ~26,000 context fields at ~40 bytes each — far more than any
/// real evaluation context needs.
pub const MAX_CONTEXT_BYTES: usize = 1024 * 1024;

/// The error message of a context of `len` bytes over [`MAX_CONTEXT_BYTES`].
pub(crate) fn context_too_large_message(len: impl std::fmt::Display) -> String {
    format!(
        "Context size ({} bytes) exceeds the maximum allowed size of {} bytes (1 MB)",
        len, MAX_CONTEXT_BYTES
    )
}

/// Checks a context length (JSON text, in bytes) against [`MAX_CONTEXT_BYTES`].
pub fn check_context_size(len: usize) -> Result<(), String> {
    if len > MAX_CONTEXT_BYTES {
        return Err(context_too_large_message(len));
    }
    Ok(())
}

/// Measures a parsed context object against [`MAX_CONTEXT_BYTES`] and
/// [`MAX_JSON_DEPTH`], entry by entry, while the caller filters it.
///
/// The size is the length of the object's compact JSON serialization, the
/// bytes a WASM host would send: the filtered context **before** the core adds
/// `$flagd`. A `$flagd` entry of the caller is
/// replaced by the core, so it is never counted.
///
/// Filtering touches every kept entry anyway, so the caller passes each one
/// to [`add_entry`](Self::add_entry), which adds a cheap upper bound of its
/// length (no formatting, no allocation). [`finish`](Self::finish) accepts
/// the context when the bound is within the limit, the common case. Only when
/// it is not is the exact length counted, over the filtered map. Both walks
/// stop early and are depth-limited, so a deeply nested value cannot overflow
/// the stack. A context is rejected only when its exact length is over the
/// limit, or it is nested deeper than [`MAX_JSON_DEPTH`].
#[derive(Debug, Clone, Copy)]
pub struct ContextSize {
    bound: usize,
    too_deep: bool,
}

impl Default for ContextSize {
    fn default() -> Self {
        Self::new()
    }
}

impl ContextSize {
    /// An empty object: its braces.
    pub fn new() -> Self {
        Self {
            bound: 2,
            too_deep: false,
        }
    }

    /// Adds an upper bound of the entry `"key":value,` to the bound.
    #[inline]
    pub fn add_entry(&mut self, key: &str, value: &Value) {
        if self.bound > MAX_CONTEXT_BYTES || key == "$flagd" {
            // Past the bound the exact pass decides; `$flagd` is replaced.
            return;
        }
        // Quotes, colon and comma, plus the key at 6 bytes per byte.
        self.bound = self
            .bound
            .saturating_add(4)
            .saturating_add(key.len().saturating_mul(6));
        match scalar_bound(value) {
            Some(n) => self.bound = self.bound.saturating_add(n),
            None => {
                if let Err(Exceeded::Depth) = nested_bound(value, &mut self.bound, 2) {
                    self.too_deep = true;
                }
            }
        }
    }

    /// Accepts or rejects `context`, the map whose entries were added.
    pub fn finish(self, context: &Map<String, Value>) -> Result<(), String> {
        self.finish_entries(|| context.iter().map(|(key, value)| (key.as_str(), value)))
    }

    /// [`Self::finish`] for a context given as its entries: `entries` yields
    /// the entries that were added (it is called again only for the exact
    /// pass, when the bound is over the limit).
    pub fn finish_entries<'v, I>(self, entries: impl FnOnce() -> I) -> Result<(), String>
    where
        I: Iterator<Item = (&'v str, &'v Value)>,
    {
        if self.too_deep {
            return Err(too_deep_message());
        }
        if self.bound <= MAX_CONTEXT_BYTES {
            return Ok(());
        }
        let mut size = 2;
        let mut count = 0usize;
        for (key, value) in entries() {
            count += 1;
            if key == "$flagd" {
                continue;
            }
            size += 1 + exact_string_len(key); // the key and its colon
            exact_len(value, &mut size, 2)?;
            if size > MAX_CONTEXT_BYTES {
                return Err(too_large_message());
            }
        }
        // Commas between the entries.
        size += count.saturating_sub(1);
        if size > MAX_CONTEXT_BYTES {
            return Err(too_large_message());
        }
        Ok(())
    }

    /// Measures a whole context object (all its entries but `$flagd`).
    pub fn check_map(context: &Map<String, Value>) -> Result<(), String> {
        let mut size = Self::new();
        for (key, value) in context {
            size.add_entry(key, value);
        }
        size.finish(context)
    }
}

use serde_json::{Map, Value};

/// Why a walk stopped.
enum Exceeded {
    Size,
    Depth,
}

fn too_large_message() -> String {
    context_too_large_message(format!("more than {}", MAX_CONTEXT_BYTES))
}

/// The INVALID_CONTEXT message of a context nested deeper than [`MAX_JSON_DEPTH`].
pub(crate) fn too_deep_message() -> String {
    format!(
        "Context nesting exceeds the maximum depth of {}",
        MAX_JSON_DEPTH
    )
}

/// An upper bound of a scalar's compact JSON length: a string at most 6 bytes
/// per byte (`\u00XX`) plus its quotes, a number at most 24 bytes (the
/// longest `i64`, `u64` or shortest round-trip `f64`), `null`/`true`/`false`
/// at most 5. `None` for a container.
#[inline(always)]
fn scalar_bound(value: &Value) -> Option<usize> {
    match value {
        Value::Null | Value::Bool(_) => Some(5),
        Value::Number(_) => Some(24),
        Value::String(s) => Some(s.len().saturating_mul(6).saturating_add(2)),
        Value::Array(_) | Value::Object(_) => None,
    }
}

/// Adds an upper bound of a container at nesting level `depth` to `bound`:
/// its brackets plus a comma (and, in objects, a colon) per entry. Scalars are
/// summed inline; only nested containers recurse. Stops once past the limit.
fn nested_bound(value: &Value, bound: &mut usize, depth: usize) -> Result<(), Exceeded> {
    if depth > MAX_JSON_DEPTH {
        return Err(Exceeded::Depth);
    }
    let add = |bound: &mut usize, item: &Value| -> Result<(), Exceeded> {
        match scalar_bound(item) {
            Some(n) => *bound = bound.saturating_add(n),
            None => nested_bound(item, bound, depth + 1)?,
        }
        if *bound > MAX_CONTEXT_BYTES {
            return Err(Exceeded::Size);
        }
        Ok(())
    };
    match value {
        Value::Array(items) => {
            *bound = bound.saturating_add(2 + items.len());
            for item in items {
                add(bound, item)?;
            }
        }
        Value::Object(map) => {
            *bound = bound.saturating_add(2 + 2 * map.len());
            for (key, item) in map {
                *bound = bound.saturating_add(key.len().saturating_mul(6).saturating_add(2));
                add(bound, item)?;
            }
        }
        scalar => *bound = bound.saturating_add(scalar_bound(scalar).unwrap_or(0)),
    }
    Ok(())
}

/// The exact length of a string in compact JSON, escapes and quotes included,
/// as `serde_json` writes it.
fn exact_string_len(s: &str) -> usize {
    2 + s
        .bytes()
        .map(|b| match b {
            b'"' | b'\\' | 0x08 | 0x0c | b'\n' | b'\r' | b'\t' => 2,
            0x00..=0x1f => 6,
            _ => 1,
        })
        .sum::<usize>()
}

/// Adds the exact compact JSON length of `value`, at nesting level `depth`,
/// to `size`. Errors once past the size or depth limit.
fn exact_len(value: &Value, size: &mut usize, depth: usize) -> Result<(), String> {
    match value {
        Value::Null => *size += 4,
        Value::Bool(b) => *size += if *b { 4 } else { 5 },
        Value::Number(n) => *size += n.to_string().len(),
        Value::String(s) => *size += exact_string_len(s),
        Value::Array(_) | Value::Object(_) if depth > MAX_JSON_DEPTH => {
            return Err(too_deep_message());
        }
        Value::Array(items) => {
            *size += 2 + items.len().saturating_sub(1);
            for item in items {
                exact_len(item, size, depth + 1)?;
                if *size > MAX_CONTEXT_BYTES {
                    return Err(too_large_message());
                }
            }
        }
        Value::Object(map) => {
            *size += 2 + map.len().saturating_sub(1);
            for (key, item) in map {
                *size += 1 + exact_string_len(key);
                exact_len(item, size, depth + 1)?;
                if *size > MAX_CONTEXT_BYTES {
                    return Err(too_large_message());
                }
            }
        }
    }
    Ok(())
}

/// Maximum recursion depth for `$ref` resolution in evaluator rules.
///
/// 64 levels is more than any realistic evaluator chain will need.
pub const MAX_REF_DEPTH: usize = 64;

/// Maximum nesting of objects in a targeting rule or a `$evaluators` entry
/// that JSON Schema validation accepts (the rule's own object is level 1; an
/// array directly inside an array counts as a level too, #353; an operator's
/// argument array does not).
///
/// The validator (boon) recurses through the targeting schema's
/// `anyOf`/`oneOf` layers (`args` → `ruleArg` → `anyRule` → the operator's
/// rule and operands), about 28 frames per operation: up to ~20 KB of WASM
/// shadow stack per operation (`fractional` with a rule as a bucket's
/// variant; 14–16.5 KiB for most operators) and about nothing per plain
/// object or array. It is by far the deepest path: every other one, driven
/// to its own limit (parsing at [`MAX_JSON_DEPTH`], resolving and compiling
/// at [`MAX_RESOLVED_DEPTH`], evaluating, deep contexts), uses at most
/// ~250 KB. The limit therefore sets the size of the shadow stack, which
/// every instance holds resident: at 20 operations validation uses at most
/// ~356 KB, 68% of the 512 KiB stack (`.cargo/config.toml`); Go's
/// `TestStackHeadroom` measures every path and keeps it under 85%. 40, the
/// limit before #318, needed the 1 MiB default stack (~810 KB); `{"!": {...}}`
/// trapped there from about 68 levels (#303). Published flag configurations
/// nest at most 6 objects. Validation time is polynomial in the nesting (the
/// targeting schema tells `fractional`'s and terminal `if`'s forms apart
/// with `if`/`then`/`else`, #308), so the bound also bounds the time spent
/// per rule. A deeper rule is not run through the validator: it is a
/// validation error (Strict mode rejects the configuration; Permissive and Off
/// load it, and parsing, compiling and evaluating it stay within the
/// stack).
pub const MAX_RULE_DEPTH: usize = 20;

/// Whether `value` nests objects, and arrays inside arrays, deeper than `max`
/// (the value's own object is level 1). Stops as soon as it knows; recursion
/// is bounded by `max`.
///
/// An array directly inside an array is a level, like an object (a literal
/// array in an operator's arguments, `{"cat":[[...]]}`): the schema descends
/// into it (#353) and it costs ~12 KiB of native stack, a third of an
/// object's, so charging a whole level is safe. An operator's own argument
/// array, the unary shorthand's, is not a level.
pub fn rule_depth_exceeds(value: &Value, max: usize) -> bool {
    depth_exceeds(value, max, false)
}

fn depth_exceeds(value: &Value, max: usize, in_array: bool) -> bool {
    match value {
        Value::Object(map) => max == 0 || map.values().any(|v| depth_exceeds(v, max - 1, false)),
        Value::Array(items) if in_array => {
            max == 0 || items.iter().any(|v| depth_exceeds(v, max - 1, true))
        }
        Value::Array(items) => items.iter().any(|v| depth_exceeds(v, max, true)),
        _ => false,
    }
}

/// Maximum JSON nesting depth accepted by the parser.
///
/// 128 levels covers the deepest realistic targeting rules while preventing
/// stack overflows from malicious inputs.
pub const MAX_JSON_DEPTH: usize = 128;

/// Maximum nesting depth of a targeting rule after its `$ref`s are resolved:
/// at most 256 nested objects and arrays, counting a `{"$ref": ...}` object
/// at the level it is found (it is refused at the limit even when it would
/// resolve to a scalar).
///
/// [`MAX_JSON_DEPTH`] bounds the configuration text and [`MAX_REF_DEPTH`] the
/// number of `$ref` hops, but each hop can add up to [`MAX_JSON_DEPTH`]
/// levels, so a resolved rule could otherwise nest thousands of levels deep.
/// Resolving, serializing, compiling and evaluating a rule each recurse once
/// per level: on the 1 MiB WASM shadow stack of the time, loading such a
/// rule trapped at about 4,500 levels (`{"!": ...}` nesting, ~230 bytes of stack per level;
/// #297).
///
/// 256 is the depth the rest of the pipeline accepts anyway: datalogic
/// compiles at most 256 rule levels (`MAX_COMPILE_DEPTH`), and the
/// compile-cache path, and the stateful fallback that compiles a rule from
/// its text, parse it with datavalue's 256-level cap (`MAX_SUPPORTED_DEPTH`).
/// With the same limit, both evaluation modes accept the same rules. A flag
/// whose rule resolves deeper is left uncompiled and is a `PARSE_ERROR` at
/// evaluation, with this limit in its message; the rest of the configuration
/// loads.
pub const MAX_RESOLVED_DEPTH: usize = 2 * MAX_JSON_DEPTH;

/// How much resolving `$ref`s may build for one configuration, as a multiple
/// of the configuration text's size; see [`resolve_budget`].
pub const MAX_REF_EXPANSION: usize = 16;

/// Upper bound of [`resolve_budget`], in bytes of resolved JSON (estimated):
/// resolving never builds more than the largest configuration accepted as
/// text ([`MAX_CONFIG_BYTES`]) would hold.
pub const MAX_RESOLVED_BYTES: usize = MAX_CONFIG_BYTES;

/// What resolving one flag's `$ref`s may build, in the units of
/// [`resolve_budget`] (1 MiB), taken from the configuration's budget.
///
/// A flag's resolved rule is one tree in memory, and a JSON value tree takes
/// far more memory than its text: measured in the WASM module on the worst
/// shape (fan-out of `{"and": [..]}` objects, ~10 B of text each), about 40 B
/// of linear memory per byte charged. Without this cap, one flag of a 1 MB
/// configuration could spend the whole budget and grow the module's memory to
/// 656 MB; a 6 MB configuration reached 3.9 GB, near the 4 GiB a 32-bit
/// module can address. At 1 MiB a flag peaks around 40 MB and fails in about
/// 0.1 s; realistic rules resolve to a few KB.
pub const MAX_FLAG_RESOLVED_BYTES: usize = 1 << 20;

/// The budget for resolving every flag's `$ref`s in a configuration of
/// `config_len` bytes, in bytes of JSON copied out of evaluators (estimated
/// from the values built: string and key lengths plus a few bytes per value).
///
/// [`MAX_RESOLVED_DEPTH`] bounds depth, not size: an evaluator that refers
/// to the next one twice doubles the resolved rule at every hop, so a ~1 KB
/// configuration resolved to gigabytes (#297 review). The budget counts what
/// `$ref`s copy out of `$evaluators` (a flag's own rule is not charged) and is
/// shared by all flags of the configuration, so many flags cannot each spend
/// it; flags are resolved in key order (array order for a `flags` array).
/// One flag spends at most [`MAX_FLAG_RESOLVED_BYTES`] of it. Over budget,
/// the flag being resolved fails like one over [`MAX_RESOLVED_DEPTH`], and
/// so does every later flag that has `$ref`s; flags without `$ref`s are not
/// affected. The budget bounds the total work: resolving the worst shape
/// costs about 0.12 s per MB charged in the WASM module. For scale, the
/// testbed configurations charge at most 0.11x their size (51 B per flag at
/// most): 16x leaves room for many flags sharing large evaluators.
pub fn resolve_budget(config_len: usize) -> usize {
    config_len
        .saturating_mul(MAX_REF_EXPANSION)
        .min(MAX_RESOLVED_BYTES)
}

/// Validates that a JSON string does not exceed `MAX_JSON_DEPTH` nesting levels.
///
/// Scans raw bytes before serde_json parsing to prevent stack overflows from
/// deeply nested JSON objects or arrays.
///
/// # Returns
/// `Ok(())` if the depth is within limits, `Err(String)` with a descriptive message otherwise.
pub fn check_json_depth(input: &str) -> Result<(), String> {
    let mut depth: usize = 0;
    let mut in_string = false;
    let mut escape = false;

    for byte in input.bytes() {
        if escape {
            escape = false;
            continue;
        }
        if in_string {
            match byte {
                b'\\' => escape = true,
                b'"' => in_string = false,
                _ => {}
            }
            continue;
        }
        match byte {
            b'"' => in_string = true,
            b'{' | b'[' => {
                depth += 1;
                if depth > MAX_JSON_DEPTH {
                    return Err(format!(
                        "JSON nesting depth exceeds the maximum allowed depth of {} levels",
                        MAX_JSON_DEPTH
                    ));
                }
            }
            b'}' | b']' => {
                depth = depth.saturating_sub(1);
            }
            _ => {}
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn map(value: serde_json::Value) -> Map<String, Value> {
        value.as_object().unwrap().clone()
    }

    /// The exact pass agrees with `serde_json` byte for byte.
    #[test]
    fn context_exact_len_matches_serde_json() {
        use serde_json::json;
        let samples = [
            json!({}),
            json!({"a": 1}),
            json!({"s": "quote \" back \\ nl \n tab \t bell \u{7} del \u{7f} é 😀"}),
            json!({"n": [0, -1, 1.5, 1e300, -2.2250738585072014e-308, 18446744073709551615u64,
                         i64::MIN, 0.1, 100.0]}),
            json!({"o": {"x": null, "y": [true, false, [], {}], "\n": "k"}}),
        ];
        for sample in samples {
            let mut size = 2;
            let m = map(sample.clone());
            for (k, v) in &m {
                size += 1 + exact_string_len(k);
                exact_len(v, &mut size, 2).unwrap();
            }
            size += m.len().saturating_sub(1);
            assert_eq!(size, serde_json::to_vec(&sample).unwrap().len(), "{sample}");
        }
    }

    #[test]
    fn context_size_is_exact_at_the_limit() {
        use serde_json::json;
        // {"k":"…"} is 8 bytes plus the string.
        let at_limit = map(json!({"k": "a".repeat(MAX_CONTEXT_BYTES - 8)}));
        assert_eq!(
            serde_json::to_vec(&at_limit).unwrap().len(),
            MAX_CONTEXT_BYTES
        );
        assert!(ContextSize::check_map(&at_limit).is_ok());
        let over = map(json!({"k": "a".repeat(MAX_CONTEXT_BYTES - 7)}));
        assert!(ContextSize::check_map(&over).is_err());
        // Over only after escaping, and under although the bound is over.
        let escaped = map(json!({"k": "\n".repeat(MAX_CONTEXT_BYTES / 2)}));
        assert!(ContextSize::check_map(&escaped).is_err());
        let near = map(json!({"k": "\n".repeat(MAX_CONTEXT_BYTES / 4)}));
        assert!(ContextSize::check_map(&near).is_ok());
        let nested = map(json!({"a": [[{"b": "a".repeat(MAX_CONTEXT_BYTES)}]]}));
        assert!(ContextSize::check_map(&nested).is_err());
        assert!(ContextSize::check_map(&map(json!({"a": [1, 2.5, null, true, {}]}))).is_ok());
    }

    /// `$flagd` is replaced by the core, so it does not count.
    #[test]
    fn context_size_skips_flagd() {
        use serde_json::json;
        let context = map(json!({"$flagd": "a".repeat(MAX_CONTEXT_BYTES), "k": 1}));
        assert!(ContextSize::check_map(&context).is_ok());
    }

    /// Nesting past `MAX_JSON_DEPTH` is rejected by both passes, without
    /// recursing past the limit.
    #[test]
    fn context_size_rejects_deep_nesting() {
        fn nest(levels: usize, leaf: Value) -> Value {
            (0..levels).fold(leaf, |v, _| Value::Array(vec![v]))
        }
        // The top-level object is level 1, so its value may nest MAX - 1 levels.
        let ok = map(serde_json::json!({"a": nest(MAX_JSON_DEPTH - 1, Value::Null)}));
        assert!(ContextSize::check_map(&ok).is_ok());
        let deep = map(serde_json::json!({"a": nest(MAX_JSON_DEPTH, Value::Null)}));
        assert!(ContextSize::check_map(&deep).unwrap_err().contains("depth"));
        // Over the size bound first, so the exact pass meets the nesting.
        let deep_large = map(serde_json::json!({
            "a": "\n".repeat(MAX_CONTEXT_BYTES / 4),
            "b": nest(1_000, Value::Null),
        }));
        assert!(ContextSize::check_map(&deep_large).is_err());
    }

    #[test]
    fn context_text_size() {
        assert!(check_context_size(MAX_CONTEXT_BYTES).is_ok());
        assert!(check_context_size(MAX_CONTEXT_BYTES + 1).is_err());
    }

    #[test]
    fn test_depth_check_accepts_shallow() {
        assert!(check_json_depth(r#"{"a": {"b": 1}}"#).is_ok());
    }

    #[test]
    fn test_depth_check_accepts_at_limit() {
        let nested = "[".repeat(MAX_JSON_DEPTH) + &"]".repeat(MAX_JSON_DEPTH);
        assert!(check_json_depth(&nested).is_ok());
    }

    #[test]
    fn test_depth_check_rejects_over_limit() {
        let nested = "[".repeat(MAX_JSON_DEPTH + 1) + &"]".repeat(MAX_JSON_DEPTH + 1);
        assert!(check_json_depth(&nested).is_err());
    }

    #[test]
    fn test_depth_check_ignores_brackets_in_strings() {
        let input = r#"{"key": "value with [[[ nested ]]] brackets"}"#;
        assert!(check_json_depth(input).is_ok());
    }
}

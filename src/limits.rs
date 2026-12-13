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
        if self.too_deep {
            return Err(too_deep_message());
        }
        if self.bound <= MAX_CONTEXT_BYTES {
            return Ok(());
        }
        let mut size = 2;
        for (key, value) in context {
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
        size += context.len().saturating_sub(1);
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

fn too_deep_message() -> String {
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

/// Maximum JSON nesting depth accepted by the parser.
///
/// 128 levels covers the deepest realistic targeting rules while preventing
/// stack overflows from malicious inputs.
pub const MAX_JSON_DEPTH: usize = 128;

/// Maximum nesting depth of a targeting rule after its `$ref`s are resolved.
///
/// [`MAX_JSON_DEPTH`] bounds the configuration text and [`MAX_REF_DEPTH`] the
/// number of `$ref` hops, but each hop can add up to [`MAX_JSON_DEPTH`]
/// levels, so a resolved rule could otherwise nest thousands of levels deep.
/// Resolving, compiling and evaluating a rule each recurse once per level: on
/// the 1 MiB WASM shadow stack, loading such a rule trapped at about 4,500
/// levels (`{"!": ...}` nesting, ~230 bytes of stack per level; #297). 512
/// levels keep a margin of about 9x, and are twice datalogic's own compile
/// depth cap (256 rule levels; an operator with an argument array is two JSON
/// levels), so the rules it cuts off could rarely compile anyway. Bounding
/// the compile alone is not enough: resolving, serializing and dropping the
/// tree recurse before it. A flag whose rule resolves deeper is
/// left uncompiled and is a `PARSE_ERROR` at evaluation, like an unknown or
/// circular `$ref`; the rest of the configuration loads.
pub const MAX_RESOLVED_DEPTH: usize = 4 * MAX_JSON_DEPTH;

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

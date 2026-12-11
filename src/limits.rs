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

/// Checks the size of a parsed context against [`MAX_CONTEXT_BYTES`]: the
/// length of its compact JSON serialization, the bytes a WASM host would send.
///
/// This runs on every targeting evaluation of the Rust API, so it works in
/// two steps. First a cheap upper bound of the serialized length (no
/// formatting, no allocation, stops once past the limit): a typical context
/// is far below the limit and is accepted here. Only when the bound passes
/// the limit is the exact length counted, by serializing into a counter that
/// also stops once past the limit. A context is rejected only when its exact
/// length is over the limit.
pub fn check_context_value_size(context: &serde_json::Value) -> Result<(), String> {
    let mut size = 0;
    if within_upper_bound(context, &mut size) {
        return Ok(());
    }
    check_context_value_size_exact(context)
}

/// Adds an upper bound of `value`'s compact JSON length to `size`; false as
/// soon as the total passes [`MAX_CONTEXT_BYTES`].
///
/// Bounds: a string takes at most 6 bytes per byte (`\u00XX`) plus its
/// quotes, a number at most 24 bytes (the longest `i64`, `u64` or shortest
/// round-trip `f64`), `null`/`true`/`false` at most 5, and containers their
/// brackets plus a comma (and, in objects, a colon) per entry. Scalars are
/// summed inline; only nested containers recurse.
fn within_upper_bound(value: &serde_json::Value, size: &mut usize) -> bool {
    use serde_json::Value;
    #[inline(always)]
    fn scalar_bound(value: &Value) -> Option<usize> {
        match value {
            Value::Null | Value::Bool(_) => Some(5),
            Value::Number(_) => Some(24),
            Value::String(s) => Some(s.len().saturating_mul(6).saturating_add(2)),
            Value::Array(_) | Value::Object(_) => None,
        }
    }
    match value {
        Value::Array(items) => {
            *size = size.saturating_add(2 + items.len());
            for item in items {
                match scalar_bound(item) {
                    Some(n) => *size = size.saturating_add(n),
                    None => {
                        if !within_upper_bound(item, size) {
                            return false;
                        }
                    }
                }
                if *size > MAX_CONTEXT_BYTES {
                    return false;
                }
            }
        }
        Value::Object(map) => {
            *size = size.saturating_add(2 + 2 * map.len());
            for (key, item) in map {
                *size = size.saturating_add(key.len().saturating_mul(6).saturating_add(2));
                match scalar_bound(item) {
                    Some(n) => *size = size.saturating_add(n),
                    None => {
                        if !within_upper_bound(item, size) {
                            return false;
                        }
                    }
                }
                if *size > MAX_CONTEXT_BYTES {
                    return false;
                }
            }
        }
        scalar => *size = size.saturating_add(scalar_bound(scalar).unwrap_or(0)),
    }
    *size <= MAX_CONTEXT_BYTES
}

/// [`check_context_value_size`] by the exact length: the value is serialized
/// into a counter, not a buffer, and the count stops once past the limit.
fn check_context_value_size_exact(context: &serde_json::Value) -> Result<(), String> {
    /// Counts written bytes; fails once past the limit to stop serializing.
    struct Counter(usize);
    impl std::io::Write for Counter {
        fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
            self.0 += buf.len();
            if self.0 > MAX_CONTEXT_BYTES {
                return Err(std::io::Error::other("context too large"));
            }
            Ok(buf.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }
    let mut counter = Counter(0);
    match serde_json::to_writer(&mut counter, context) {
        Ok(()) => Ok(()),
        Err(_) => Err(context_too_large_message(format!(
            "more than {}",
            MAX_CONTEXT_BYTES
        ))),
    }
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

    #[test]
    fn context_value_size_is_exact_at_the_limit() {
        use serde_json::json;
        // {"k":"…"} is 8 bytes plus the string.
        let at_limit = json!({"k": "a".repeat(MAX_CONTEXT_BYTES - 8)});
        assert_eq!(
            serde_json::to_vec(&at_limit).unwrap().len(),
            MAX_CONTEXT_BYTES
        );
        assert!(check_context_value_size(&at_limit).is_ok());
        let over = json!({"k": "a".repeat(MAX_CONTEXT_BYTES - 7)});
        assert!(check_context_value_size(&over).is_err());
        let nested = json!({"a": [[{"b": "a".repeat(MAX_CONTEXT_BYTES)}]]});
        assert!(check_context_value_size(&nested).is_err());
        assert!(check_context_value_size(&json!({"a": [1, 2.5, null, true, {}]})).is_ok());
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

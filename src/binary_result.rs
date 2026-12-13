//! Binary evaluation result: an evaluation outcome packed into one `u32`.
//!
//! The `evaluate_by_index_bin` WASM export (and `eval_cached_bin` /
//! `eval_compile_bin` for the compile cache) returns this code instead of a
//! JSON [`EvaluationResult`]. The host rebuilds the result from the code and a
//! variant table it holds per flag (see [`VariantTableEntry`]). No result
//! memory is allocated and nothing has to be freed. An error message, or the
//! reason and metadata of a `resolve` targeting result, the parts the code
//! cannot carry, are read with the `binary_result_message` export.
//!
//! # Bit layout
//!
//! ```text
//!  31  30  29   27 26   24 23                           0
//! +---+---+-------+-------+------------------------------+
//! | 0 | M | error | reason|        variant index         |
//! +---+---+-------+-------+------------------------------+
//! ```
//!
//! - bits 0–23: index of the variant in the flag's variant table, or
//!   [`NO_VARIANT`] (`0xFFFFFF`) when the result has no variant and no value.
//! - bits 24–26: the reason ([`reason_code`]): 0 STATIC, 1 DEFAULT,
//!   2 TARGETING_MATCH, 3 DISABLED, 4 ERROR, 5 FALLBACK. 6 is unassigned;
//!   7 is not a reason: [`CACHE_MISS`] uses it.
//! - bits 27–29: the error code ([`error_code`]): 0 none, 1 FLAG_NOT_FOUND,
//!   2 PARSE_ERROR, 3 TYPE_MISMATCH, 4 GENERAL, 5 INVALID_CONTEXT. 6 and 7
//!   are unassigned.
//! - bit 30 ([`HAS_MESSAGE`]): the result has a message; read it with
//!   `binary_result_message` before the next evaluation call. With an error
//!   code, it is the error message. Without one, the result came from a
//!   `resolve` with a reason and/or metadata, and the message is the
//!   **extras** JSON: `{"reason":"ALLOWLIST","metadata":{"details":"x"}}`,
//!   both members optional, at least one present.
//! - bit 31: always 0, so the code is a non-negative `i32` everywhere.
//!
//! The result's `flagMetadata` is the table entry's metadata when the reason
//! is STATIC, DEFAULT, TARGETING_MATCH, DISABLED or FALLBACK, and absent
//! otherwise.
//!
//! With extras, the reason field keeps the **base** reason (TARGETING_MATCH
//! for a variant; DEFAULT or FALLBACK for a `null` variant) and decides the
//! table metadata as above. The extras' `reason`, if present, then replaces
//! the reported reason as is (a host's FALLBACK→DEFAULT mapping applies to
//! the base reason only), and the extras' `metadata`, if present, is merged
//! over a copy of the table entry's metadata.
//!
//! 24 bits of variant index cover every flag a WASM host can load: 2^24
//! distinct variant names take more than the 100 MB configuration limit.

use crate::types::{ErrorCode, EvaluationResult, ResolutionReason};
use serde::Serialize;
use serde_json::Value;
use std::collections::HashMap;

/// Mask of the variant index (bits 0–23).
pub const VARIANT_MASK: u32 = 0x00FF_FFFF;
/// Variant index meaning "no variant": the result has no variant and no value.
pub const NO_VARIANT: u32 = VARIANT_MASK;
/// Shift of the reason code (bits 24–26).
pub const REASON_SHIFT: u32 = 24;
/// Shift of the error code (bits 27–29).
pub const ERROR_SHIFT: u32 = 27;
/// Mask of the reason and error code fields after shifting.
pub const FIELD_MASK: u32 = 0x7;
/// The result has an error message (bit 30).
pub const HAS_MESSAGE: u32 = 1 << 30;
/// Reason field value of [`CACHE_MISS`]; not a reason.
pub const CACHE_MISS_REASON: u32 = 7;
/// Returned by `eval_cached_bin` when the flag is not cached in the instance.
pub const CACHE_MISS: u32 = (CACHE_MISS_REASON << REASON_SHIFT) | NO_VARIANT;

/// The reason's code in bits 24–26.
///
/// A custom reason has no code: it travels in the extras, with its base
/// reason in the code (see the module documentation), so it never gets here.
/// It is given TARGETING_MATCH's code.
pub fn reason_code(reason: &ResolutionReason) -> u32 {
    match reason {
        ResolutionReason::Static => 0,
        ResolutionReason::Default => 1,
        ResolutionReason::TargetingMatch => 2,
        ResolutionReason::Disabled => 3,
        ResolutionReason::Error => 4,
        ResolutionReason::Fallback => 5,
        ResolutionReason::Custom(_) => {
            debug_assert!(false, "a custom reason has no binary reason code");
            2
        }
    }
}

/// The reason for a code in bits 24–26, or `None` for 6 (unassigned) and 7
/// (not a reason).
pub fn reason_from_code(code: u32) -> Option<ResolutionReason> {
    Some(match code {
        0 => ResolutionReason::Static,
        1 => ResolutionReason::Default,
        2 => ResolutionReason::TargetingMatch,
        3 => ResolutionReason::Disabled,
        4 => ResolutionReason::Error,
        5 => ResolutionReason::Fallback,
        _ => return None,
    })
}

/// The error code's code in bits 27–29 (0 is "no error").
pub fn error_code(code: Option<&ErrorCode>) -> u32 {
    match code {
        None => 0,
        Some(ErrorCode::FlagNotFound) => 1,
        Some(ErrorCode::ParseError) => 2,
        Some(ErrorCode::TypeMismatch) => 3,
        Some(ErrorCode::General) => 4,
        Some(ErrorCode::InvalidContext) => 5,
    }
}

/// The error code for a code in bits 27–29: `Ok(None)` for 0, `Err` for an
/// unassigned code.
pub fn error_from_code(code: u32) -> Result<Option<ErrorCode>, u32> {
    Ok(Some(match code {
        0 => return Ok(None),
        1 => ErrorCode::FlagNotFound,
        2 => ErrorCode::ParseError,
        3 => ErrorCode::TypeMismatch,
        4 => ErrorCode::General,
        5 => ErrorCode::InvalidContext,
        other => return Err(other),
    }))
}

/// True when results with this reason carry the flag's table metadata.
pub fn reason_has_metadata(reason: &ResolutionReason) -> bool {
    matches!(
        reason,
        ResolutionReason::Static
            | ResolutionReason::Default
            | ResolutionReason::TargetingMatch
            | ResolutionReason::Disabled
            | ResolutionReason::Fallback
            | ResolutionReason::Custom(_)
    )
}

/// A binary result: the code, plus the message (an error message, or the
/// extras of a `resolve` result) the host reads with `binary_result_message`
/// when [`HAS_MESSAGE`] is set.
#[derive(Debug, Clone, PartialEq)]
pub struct BinaryResult {
    /// The packed code.
    pub code: u32,
    /// The message, if any.
    pub message: Option<String>,
}

impl BinaryResult {
    /// A result with a variant (`Some(index)`, below [`NO_VARIANT`]) or none.
    pub fn variant(reason: &ResolutionReason, index: Option<u32>) -> Self {
        let index = index.unwrap_or(NO_VARIANT);
        debug_assert!(index <= NO_VARIANT);
        Self {
            code: (index & VARIANT_MASK) | (reason_code(reason) << REASON_SHIFT),
            message: None,
        }
    }

    /// A result without an error that carries `resolve` extras (see the
    /// module documentation): `reason` is the base reason.
    pub fn variant_with_extras(
        reason: &ResolutionReason,
        index: Option<u32>,
        extras_json: String,
    ) -> Self {
        let mut result = Self::variant(reason, index);
        result.code |= HAS_MESSAGE;
        result.message = Some(extras_json);
        result
    }

    /// An error result with a message and no variant.
    pub fn error(reason: &ResolutionReason, error: &ErrorCode, message: String) -> Self {
        Self {
            code: NO_VARIANT
                | (reason_code(reason) << REASON_SHIFT)
                | (error_code(Some(error)) << ERROR_SHIFT)
                | HAS_MESSAGE,
            message: Some(message),
        }
    }

    /// The binary form of an [`EvaluationResult`] without a variant: an error
    /// (with its message) or a result without a variant.
    pub fn from_variantless(result: EvaluationResult) -> Self {
        debug_assert!(result.variant.is_none());
        let code = NO_VARIANT
            | (reason_code(&result.reason) << REASON_SHIFT)
            | (error_code(result.error_code.as_ref()) << ERROR_SHIFT)
            | if result.error_message.is_some() {
                HAS_MESSAGE
            } else {
                0
            };
        Self {
            code,
            message: result.error_message,
        }
    }
}

/// Position of `name` in sorted `variant_names`.
pub fn variant_index(variant_names: &[String], name: &str) -> Option<usize> {
    variant_names
        .binary_search_by(|n| n.as_str().cmp(name))
        .ok()
}

/// Batch output status: the context was read and parsed.
pub const BATCH_OK: u32 = 0;
/// Batch output status: the context could not be read or parsed. Each item
/// holds what its single evaluation gives with that context; a host that
/// sends a context filtered per flag retries per flag instead.
pub const BATCH_CONTEXT_REJECTED: u32 = 1;

/// The status word of a batch output ([`BATCH_OK`] or
/// [`BATCH_CONTEXT_REJECTED`]); `None` when the output is too short.
pub fn batch_status(out: &[u8]) -> Option<u32> {
    out.get(..4)
        .and_then(|b| b.try_into().ok())
        .map(u32::from_le_bytes)
}

/// Splits a batch output (see the `eval_cached_batch_bin` export) of `n`
/// items into its binary results. A truncated output gives the missing
/// items the GENERAL error, never a panic.
pub fn decode_batch(out: &[u8], n: usize) -> Vec<BinaryResult> {
    let codes = out.get(4..).unwrap_or(&[]);
    let mut messages = codes.get(4 * n..).unwrap_or(&[]);
    (0..n)
        .map(|i| {
            let code = codes
                .get(4 * i..4 * i + 4)
                .and_then(|b| b.try_into().ok())
                .map(u32::from_le_bytes)
                .unwrap_or(
                    NO_VARIANT
                        | (reason_code(&ResolutionReason::Error) << REASON_SHIFT)
                        | (error_code(Some(&ErrorCode::General)) << ERROR_SHIFT),
                );
            let message = (code & HAS_MESSAGE != 0).then(|| {
                let len = messages
                    .get(..4)
                    .and_then(|b| b.try_into().ok())
                    .map(u32::from_le_bytes)
                    .unwrap_or(0) as usize;
                let text = messages.get(4..4 + len).unwrap_or(&[]);
                messages = messages.get(4 + len..).unwrap_or(&[]);
                String::from_utf8_lossy(text).into_owned()
            });
            BinaryResult { code, message }
        })
        .collect()
}

/// Rebuilds the [`EvaluationResult`] a code stands for, from the flag's
/// variant table entry and the message (read when [`HAS_MESSAGE`] is set):
/// the steps every host follows. Returns `None` for [`CACHE_MISS`], a code
/// with bits outside the layout, an index past the entry, or extras that
/// aren't the documented JSON.
pub fn decode(
    code: u32,
    message: Option<&str>,
    entry: &VariantTableEntry<'_>,
) -> Option<EvaluationResult> {
    if code >> 31 != 0 {
        return None;
    }
    let reason = reason_from_code((code >> REASON_SHIFT) & FIELD_MASK)?;
    let error_code = error_from_code((code >> ERROR_SHIFT) & FIELD_MASK).ok()?;
    let index = code & VARIANT_MASK;
    let (value, variant) = if index == NO_VARIANT {
        (Value::Null, None)
    } else {
        let (name, value) = entry.variants.get(index as usize)?;
        ((*value).clone(), Some((*name).to_string()))
    };
    let has_message = code & HAS_MESSAGE != 0;
    let error_message = if has_message && error_code.is_some() {
        Some(message?.to_string())
    } else {
        None
    };
    let mut flag_metadata = if reason_has_metadata(&reason) {
        entry.flag_metadata.clone()
    } else {
        None
    };
    let mut reason = reason;
    if has_message && error_code.is_none() {
        let extras: Extras = serde_json::from_str(message?).ok()?;
        if let Some(custom) = extras.reason {
            reason = ResolutionReason::Custom(custom);
        }
        if let Some(rule) = extras.metadata {
            flag_metadata.get_or_insert_with(HashMap::new).extend(rule);
        }
    }
    Some(EvaluationResult {
        value,
        variant,
        reason,
        error_code,
        error_message,
        flag_metadata,
    })
}

/// The extras of a `resolve` result (see the module documentation).
#[derive(serde::Deserialize)]
#[serde(deny_unknown_fields)]
struct Extras {
    reason: Option<String>,
    metadata: Option<HashMap<String, Value>>,
}

/// One flag of a variant table. The `variant_table` export returns a JSON
/// array of these, one per flag index (see `flagIndices` in the
/// `update_state` response):
///
/// ```json
/// [{"key": "my-flag", "variants": [["off", false], ["on", true]], "flagMetadata": {"team": "a"}}]
/// ```
///
/// - `variants`: `[name, value]` pairs sorted by name (byte-wise over UTF-8),
///   so variant index `i` in a binary result is `variants[i]`. Hosts use the
///   order as given and never re-sort (their string order may differ).
/// - `flagMetadata`: the merged flag-set and flag metadata; absent when empty.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct VariantTableEntry<'a> {
    /// The flag key.
    pub key: &'a str,
    /// `(name, value)` pairs sorted by name.
    pub variants: Vec<(&'a str, &'a Value)>,
    /// The flag metadata of results with a metadata-carrying reason.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub flag_metadata: Option<HashMap<String, Value>>,
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    const REASONS: [ResolutionReason; 6] = [
        ResolutionReason::Static,
        ResolutionReason::Default,
        ResolutionReason::TargetingMatch,
        ResolutionReason::Disabled,
        ResolutionReason::Error,
        ResolutionReason::Fallback,
    ];

    const ERRORS: [ErrorCode; 5] = [
        ErrorCode::FlagNotFound,
        ErrorCode::ParseError,
        ErrorCode::TypeMismatch,
        ErrorCode::General,
        ErrorCode::InvalidContext,
    ];

    #[test]
    fn layout_matches_the_documentation() {
        let r = BinaryResult::variant(&ResolutionReason::TargetingMatch, Some(0x12_3456));
        assert_eq!(r.code, 0x12_3456 | (2 << 24));
        assert_eq!(r.message, None);
        let e = BinaryResult::error(&ResolutionReason::Error, &ErrorCode::General, "boom".into());
        assert_eq!(e.code, 0xFF_FFFF | (4 << 24) | (4 << 27) | (1 << 30));
        assert_eq!(e.message.as_deref(), Some("boom"));
        assert_eq!(
            BinaryResult::variant(&ResolutionReason::Static, Some(0)).code,
            0,
            "STATIC, variant 0, no error is all zeros"
        );
        assert_eq!(CACHE_MISS, 0x07FF_FFFF);
    }

    #[test]
    fn reason_codes_round_trip() {
        for (i, reason) in REASONS.iter().enumerate() {
            assert_eq!(reason_code(reason), i as u32);
            assert_eq!(reason_from_code(i as u32).as_ref(), Some(reason));
            let code = BinaryResult::variant(reason, Some(3)).code;
            assert_eq!((code >> REASON_SHIFT) & FIELD_MASK, i as u32);
        }
        assert_eq!(reason_from_code(6), None);
        assert_eq!(reason_from_code(CACHE_MISS_REASON), None);
    }

    #[test]
    fn error_codes_round_trip() {
        assert_eq!(error_code(None), 0);
        assert_eq!(error_from_code(0), Ok(None));
        for (i, error) in ERRORS.iter().enumerate() {
            let n = i as u32 + 1;
            assert_eq!(error_code(Some(error)), n);
            assert_eq!(error_from_code(n), Ok(Some(error.clone())));
            let code = BinaryResult::error(&ResolutionReason::Error, error, String::new()).code;
            assert_eq!((code >> ERROR_SHIFT) & FIELD_MASK, n);
        }
        assert_eq!(error_from_code(6), Err(6));
        assert_eq!(error_from_code(7), Err(7));
    }

    #[test]
    fn code_is_a_non_negative_i32() {
        for reason in &REASONS {
            for index in [None, Some(0), Some(NO_VARIANT - 1)] {
                assert!((BinaryResult::variant(reason, index).code as i32) >= 0);
            }
            for error in &ERRORS {
                let code = BinaryResult::error(reason, error, String::new()).code;
                assert!((code as i32) >= 0, "{code:#x}");
            }
        }
        assert!((CACHE_MISS as i32) >= 0);
    }

    #[test]
    fn no_variant_uses_the_sentinel() {
        let code = BinaryResult::variant(&ResolutionReason::Fallback, None).code;
        assert_eq!(code & VARIANT_MASK, NO_VARIANT);
        assert_eq!(code & HAS_MESSAGE, 0);
        assert_eq!(code >> ERROR_SHIFT, 0);
    }

    #[test]
    fn from_variantless_keeps_reason_code_and_message() {
        let r = BinaryResult::from_variantless(EvaluationResult::error(
            ErrorCode::ParseError,
            "bad context",
        ));
        assert_eq!(
            r.code,
            NO_VARIANT | (4 << REASON_SHIFT) | (2 << ERROR_SHIFT) | HAS_MESSAGE
        );
        assert_eq!(r.message.as_deref(), Some("bad context"));
        let none = BinaryResult::from_variantless(EvaluationResult::no_variant());
        assert_eq!(none.code, NO_VARIANT | (5 << REASON_SHIFT));
        assert_eq!(none.message, None);
    }

    #[test]
    fn variant_index_is_the_sorted_position() {
        let names = vec!["a".to_string(), "b".to_string(), "c".to_string()];
        assert_eq!(variant_index(&names, "c"), Some(2));
        assert_eq!(variant_index(&names, "zzz"), None);
    }

    #[test]
    fn decode_rebuilds_the_result() {
        let on = json!({"color": "red"});
        let off = json!(false);
        let mut metadata = HashMap::new();
        metadata.insert("team".to_string(), json!("a"));
        let entry = VariantTableEntry {
            key: "f",
            variants: vec![("off", &off), ("on", &on)],
            flag_metadata: Some(metadata.clone()),
        };
        let code = BinaryResult::variant(&ResolutionReason::TargetingMatch, Some(1)).code;
        let r = decode(code, None, &entry).unwrap();
        assert_eq!(r.value, on);
        assert_eq!(r.variant.as_deref(), Some("on"));
        assert_eq!(r.reason, ResolutionReason::TargetingMatch);
        assert_eq!(r.flag_metadata, Some(metadata.clone()));

        let code = BinaryResult::variant(&ResolutionReason::Fallback, None).code;
        let none = decode(code, None, &entry).unwrap();
        assert_eq!(none.reason, ResolutionReason::Fallback);
        assert_eq!(none.value, Value::Null);
        assert_eq!(none.variant, None);
        assert_eq!(none.flag_metadata, Some(metadata.clone()));

        // A disabled flag: no variant, no value, no error, its metadata.
        let disabled = BinaryResult::variant(&ResolutionReason::Disabled, None);
        assert!(disabled.message.is_none());
        let r = decode(disabled.code, None, &entry).unwrap();
        assert_eq!(r.reason, ResolutionReason::Disabled);
        assert_eq!(r.value, Value::Null);
        assert_eq!(r.variant, None);
        assert_eq!(r.error_code, None);
        assert_eq!(r.error_message, None);
        assert_eq!(r.flag_metadata, Some(metadata), "DISABLED keeps metadata");

        let err = BinaryResult::error(&ResolutionReason::Error, &ErrorCode::General, "x".into());
        let r = decode(err.code, Some("x"), &entry).unwrap();
        assert_eq!(r.flag_metadata, None, "errors have no metadata");
        assert!(decode(err.code, None, &entry).is_none(), "message missing");

        assert!(decode(CACHE_MISS, None, &entry).is_none());
        assert!(decode(5, None, &entry).is_none(), "index past the table");
        assert!(decode(1 << 31, None, &entry).is_none());
    }

    #[test]
    fn extras_set_the_message_bit_without_an_error() {
        let plain = BinaryResult::variant(&ResolutionReason::TargetingMatch, Some(1));
        let r = BinaryResult::variant_with_extras(
            &ResolutionReason::TargetingMatch,
            Some(1),
            r#"{"reason":"ALLOWLIST"}"#.into(),
        );
        assert_eq!(r.code, plain.code | HAS_MESSAGE);
        assert_eq!((r.code >> ERROR_SHIFT) & FIELD_MASK, 0);
        assert_eq!((r.code >> REASON_SHIFT) & FIELD_MASK, 2, "base reason kept");
        assert!((r.code as i32) >= 0);
    }

    #[test]
    fn decode_applies_the_extras() {
        let on = json!("on");
        let off = json!("off");
        let mut metadata = HashMap::new();
        metadata.insert("team".to_string(), json!("a"));
        metadata.insert("details".to_string(), json!("flag"));
        let entry = VariantTableEntry {
            key: "f",
            variants: vec![("off", &off), ("on", &on)],
            flag_metadata: Some(metadata.clone()),
        };
        let r = BinaryResult::variant_with_extras(
            &ResolutionReason::TargetingMatch,
            Some(1),
            r#"{"reason":"FALLBACK","metadata":{"details":"rule","n":0.25}}"#.into(),
        );
        let d = decode(r.code, r.message.as_deref(), &entry).unwrap();
        assert_eq!(d.value, on);
        assert_eq!(d.reason, ResolutionReason::Custom("FALLBACK".into()));
        assert_eq!(d.error_code, None);
        assert_eq!(d.error_message, None);
        let md = d.flag_metadata.unwrap();
        assert_eq!(md["details"], json!("rule"), "rule metadata wins");
        assert_eq!(md["team"], json!("a"));
        assert_eq!(md["n"], json!(0.25));
        assert_eq!(
            entry.flag_metadata,
            Some(metadata),
            "the table is unchanged"
        );

        // A null variant without a default: base FALLBACK, custom reason.
        let r = BinaryResult::variant_with_extras(
            &ResolutionReason::Fallback,
            None,
            r#"{"reason":"OFF_BY_POLICY"}"#.into(),
        );
        let d = decode(r.code, r.message.as_deref(), &entry).unwrap();
        assert_eq!(d.variant, None);
        assert_eq!(d.reason, ResolutionReason::Custom("OFF_BY_POLICY".into()));

        // Metadata only: the base reason stays.
        let r = BinaryResult::variant_with_extras(
            &ResolutionReason::TargetingMatch,
            Some(0),
            r#"{"metadata":{"details":"x"}}"#.into(),
        );
        let d = decode(r.code, r.message.as_deref(), &entry).unwrap();
        assert_eq!(d.reason, ResolutionReason::TargetingMatch);
        assert_eq!(d.flag_metadata.unwrap()["details"], json!("x"));

        let bare = VariantTableEntry {
            key: "f",
            variants: vec![("off", &off), ("on", &on)],
            flag_metadata: None,
        };
        let d = decode(r.code, r.message.as_deref(), &bare).unwrap();
        assert_eq!(d.flag_metadata.unwrap().len(), 1);

        assert!(decode(r.code, None, &entry).is_none(), "extras missing");
        assert!(decode(r.code, Some("not json"), &entry).is_none());
    }

    #[test]
    fn table_entry_serializes_as_documented() {
        let off = json!(false);
        let on = json!(true);
        let entry = VariantTableEntry {
            key: "f",
            variants: vec![("off", &off), ("on", &on)],
            flag_metadata: None,
        };
        assert_eq!(
            serde_json::to_string(&entry).unwrap(),
            r#"{"key":"f","variants":[["off",false],["on",true]]}"#
        );
    }
}

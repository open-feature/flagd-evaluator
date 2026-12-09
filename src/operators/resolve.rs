//! The `resolve` operator: a terminal targeting result with a variant, and
//! optionally a reason and metadata for the branch that fired.
//!
//! ```json
//! {"resolve": [variant, reason?, metadata?]}
//! ```
//!
//! Every argument may be computed (arguments arrive evaluated, as with every
//! custom operator):
//!
//! - `variant`: a string selects that variant, as a plain string result does.
//!   A boolean becomes `"true"` / `"false"` and a finite number is coerced
//!   like a plain targeting result. `null` falls back like a plain `null`.
//! - `reason`: a string replaces the reason the equivalent plain result would
//!   report. `null`, an empty string or an omitted reason keeps it. Reasons are
//!   free-form: a standard name such as `DISABLED` never changes the outcome.
//! - `metadata`: `null`, or a list of `[key, value]` pairs: a string key and a
//!   string, boolean or finite number value. Pairs apply in order (the last
//!   value of a duplicate key wins). The reserved keys `flagSetId` and
//!   `version` are skipped, after every pair is validated.
//!
//! Anything else (a bad argument count, an object, array or non-finite
//! variant, a non-string reason, malformed metadata) is malformed: the
//! operator returns `null`, like the other custom operators, and the flag
//! falls back to its default variant.
//!
//! The result is an arena object that context data can't forge: its only key
//! is a string private to this module, recognised by its **address**
//! ([`resolve_payload`]), not its text. `if` and `fractional` return the
//! result of a terminal branch or bucket by reference, so the marker survives
//! every terminal position. A `resolve` result anywhere else is just an
//! object: a malformed argument of the enclosing operator, or a targeting
//! result that names no variant.

use datalogic_rs::bumpalo::Bump;
use datalogic_rs::datavalue::NumberValue;
use datalogic_rs::operator::EvalContext;
use datalogic_rs::{ArenaExt, CustomOperator, CustomOperatorInfo, DataValue};
use serde_json::Value as JsonValue;
use std::fmt::Write;

/// The marker key's bytes. A `static` has a unique address, which no string
/// of the context or the rule can share.
static TAG_BYTES: [u8; 14] = *b"$flagd.resolve";

/// The marker key: the text of [`TAG_BYTES`], at its address.
fn tag() -> &'static str {
    // `TAG_BYTES` is ASCII, so this never takes the `Err` branch.
    std::str::from_utf8(&TAG_BYTES).unwrap_or("")
}

/// Whether `key` is the marker key itself (not merely the same text).
fn is_tag(key: &str) -> bool {
    std::ptr::eq(key.as_ptr(), TAG_BYTES.as_ptr()) && key.len() == TAG_BYTES.len()
}

/// Metadata keys that only the flag set and the flag supply.
const RESERVED_METADATA_KEYS: [&str; 2] = ["flagSetId", "version"];

/// `{"resolve": [variant, reason?, metadata?]}`
pub struct ResolveOperator;

impl CustomOperator for ResolveOperator {
    fn evaluate<'a>(
        &self,
        args: &[&'a DataValue<'a>],
        _context: &mut EvalContext<'_, 'a>,
        arena: &'a Bump,
    ) -> datalogic_rs::Result<&'a DataValue<'a>> {
        Ok(resolve(args, arena).unwrap_or_else(|| arena.null()))
    }

    /// Reads no context, but must not be declared deterministic: datalogic
    /// folds a deterministic call with literal arguments at compile time into
    /// an owned value, whose marker key then no longer has the marker's
    /// address. No argument count is declared either: datalogic would report
    /// a bad count as an error, where a malformed `resolve` returns `null`.
    fn info(&self) -> CustomOperatorInfo {
        let mut info = CustomOperatorInfo::pure();
        info.deterministic = false;
        info
    }
}

/// The marked result in normal form, or `None` when the call is malformed.
fn resolve<'a>(args: &[&'a DataValue<'a>], arena: &'a Bump) -> Option<&'a DataValue<'a>> {
    if args.is_empty() || args.len() > 3 {
        return None;
    }
    let variant = match args[0] {
        DataValue::Null => DataValue::Null,
        DataValue::String(s) => DataValue::String(s),
        DataValue::Bool(true) => DataValue::String("true"),
        DataValue::Bool(false) => DataValue::String("false"),
        // Coerced as a plain targeting result is (see `selected_of`).
        number @ DataValue::Number(n) if n.as_f64().is_finite() => {
            *arena.string(number.to_string().trim_matches('"'))
        }
        _ => return None,
    };
    let reason = match args.get(1) {
        None | Some(DataValue::Null) => DataValue::Null,
        Some(DataValue::String("")) => DataValue::Null,
        Some(DataValue::String(s)) => DataValue::String(s),
        Some(_) => return None,
    };
    let metadata = match args.get(2) {
        None | Some(DataValue::Null) => DataValue::Array(&[]),
        Some(DataValue::Array(pairs)) => metadata(pairs, arena)?,
        Some(_) => return None,
    };
    let payload = arena.array(&[variant, reason, metadata]);
    Some(arena.object(&[(tag(), *payload)]))
}

/// The metadata pairs in normal form: every pair valid, reserved keys
/// skipped and each key once, with its last value.
fn metadata<'a>(pairs: &'a [DataValue<'a>], arena: &'a Bump) -> Option<DataValue<'a>> {
    let mut normal = true;
    for (i, pair) in pairs.iter().enumerate() {
        let key = metadata_key(pair)?;
        if RESERVED_METADATA_KEYS.contains(&key)
            || pairs[i + 1..]
                .iter()
                .any(|later| metadata_key(later) == Some(key))
        {
            normal = false;
        }
    }
    if normal {
        // The common case: the list is used as it is.
        return Some(DataValue::Array(pairs));
    }
    let kept: Vec<DataValue<'a>> = pairs
        .iter()
        .enumerate()
        .filter(|(i, pair)| {
            let key = metadata_key(pair).unwrap_or_default();
            !RESERVED_METADATA_KEYS.contains(&key)
                && !pairs[i + 1..]
                    .iter()
                    .any(|later| metadata_key(later) == Some(key))
        })
        .map(|(_, pair)| *pair)
        .collect();
    Some(*arena.array(&kept))
}

/// The key of a valid metadata pair: `[string, string | boolean | finite number]`.
fn metadata_key<'a>(pair: &DataValue<'a>) -> Option<&'a str> {
    match pair {
        DataValue::Array([DataValue::String(key), value]) if is_metadata_value(value) => Some(key),
        _ => None,
    }
}

fn is_metadata_value(value: &DataValue<'_>) -> bool {
    match value {
        DataValue::String(_) | DataValue::Bool(_) => true,
        DataValue::Number(n) => n.as_f64().is_finite(),
        _ => false,
    }
}

/// A `resolve` result, read back from the targeting result.
#[derive(Debug, Clone, Copy)]
pub(crate) struct ResolvePayload<'a> {
    /// The variant name; `None` falls back like a plain `null`.
    pub(crate) variant: Option<&'a str>,
    /// The rule's reason; `None` keeps the plain result's reason.
    pub(crate) reason: Option<&'a str>,
    /// `[key, value]` pairs, validated, reserved keys skipped, keys unique.
    metadata: &'a [DataValue<'a>],
}

/// The payload of a targeting result that `resolve` returned, or `None` for
/// any other value, including context data that looks like one.
pub(crate) fn resolve_payload<'a>(value: &DataValue<'a>) -> Option<ResolvePayload<'a>> {
    let DataValue::Object([(key, DataValue::Array([variant, reason, metadata]))]) = value else {
        return None;
    };
    if !is_tag(key) {
        return None;
    }
    let DataValue::Array(metadata) = metadata else {
        return None;
    };
    Some(ResolvePayload {
        variant: variant.as_str(),
        reason: reason.as_str(),
        metadata,
    })
}

impl<'a> ResolvePayload<'a> {
    /// Whether the rule supplied a reason or metadata.
    pub(crate) fn has_extras(&self) -> bool {
        self.reason.is_some() || !self.metadata.is_empty()
    }

    /// The rule's metadata pairs.
    fn pairs(&self) -> impl Iterator<Item = (&'a str, &'a DataValue<'a>)> + 'a {
        self.metadata.iter().filter_map(|pair| match pair {
            DataValue::Array([DataValue::String(key), value]) => Some((*key, value)),
            _ => None,
        })
    }

    /// The reason and metadata as owned values, `None` without either.
    pub(crate) fn extras(&self) -> Option<Box<ResolveExtras>> {
        self.has_extras().then(|| {
            Box::new(ResolveExtras {
                reason: self.reason.map(str::to_string),
                metadata: self
                    .pairs()
                    .map(|(key, value)| (key.to_string(), metadata_json(value)))
                    .collect(),
            })
        })
    }

    /// Writes the extras of a binary result (see [`crate::binary_result`]):
    /// `{"reason":…,"metadata":{…}}`, each member only when present.
    pub(crate) fn write_extras(&self, out: &mut String) {
        out.push('{');
        if let Some(reason) = self.reason {
            out.push_str("\"reason\":");
            write_json_string(out, reason);
        }
        if !self.metadata.is_empty() {
            if self.reason.is_some() {
                out.push(',');
            }
            out.push_str("\"metadata\":{");
            for (i, (key, value)) in self.pairs().enumerate() {
                if i > 0 {
                    out.push(',');
                }
                write_json_string(out, key);
                out.push(':');
                match value {
                    DataValue::String(s) => write_json_string(out, s),
                    _ => {
                        let _ = write!(out, "{}", metadata_json(value));
                    }
                }
            }
            out.push('}');
        }
        out.push('}');
    }
}

/// A metadata value (string, boolean or finite number) as JSON.
fn metadata_json(value: &DataValue<'_>) -> JsonValue {
    match value {
        DataValue::String(s) => JsonValue::String((*s).to_string()),
        DataValue::Bool(b) => JsonValue::Bool(*b),
        DataValue::Number(NumberValue::Integer(i)) => JsonValue::from(*i),
        DataValue::Number(NumberValue::Float(f)) => serde_json::Number::from_f64(*f)
            .map(JsonValue::Number)
            .unwrap_or(JsonValue::Null),
        _ => JsonValue::Null,
    }
}

/// Writes `s` as a JSON string.
fn write_json_string(out: &mut String, s: &str) {
    let _ = write!(out, "{}", DataValue::String(s));
}

/// The reason and metadata a `resolve` adds to its result, owned.
#[derive(Debug, Clone, PartialEq)]
pub(crate) struct ResolveExtras {
    /// Replaces the result's reason.
    pub(crate) reason: Option<String>,
    /// Merged over the flag set and flag metadata.
    pub(crate) metadata: Vec<(String, JsonValue)>,
}

impl ResolveExtras {
    /// The extras as the JSON a binary result carries (see
    /// [`ResolvePayload::write_extras`]).
    pub(crate) fn to_json(&self) -> String {
        let mut out = String::from("{");
        if let Some(reason) = &self.reason {
            out.push_str("\"reason\":");
            out.push_str(&JsonValue::String(reason.clone()).to_string());
        }
        if !self.metadata.is_empty() {
            if self.reason.is_some() {
                out.push(',');
            }
            let metadata: serde_json::Map<String, JsonValue> =
                self.metadata.iter().cloned().collect();
            out.push_str("\"metadata\":");
            out.push_str(&JsonValue::Object(metadata).to_string());
        }
        out.push('}');
        out
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::operators::engine;
    use serde_json::json;

    /// Evaluates `rule` against `data` and reads the result as a resolve
    /// payload: `Some((variant, reason, extras JSON))`, or `None` when the
    /// result isn't one.
    #[allow(clippy::type_complexity)]
    fn run(rule: JsonValue, data: JsonValue) -> Option<(Option<String>, Option<String>, String)> {
        let engine = engine();
        let logic = engine.compile(&rule).unwrap();
        let arena = Bump::new();
        let result = engine.evaluate(&logic, &data, &arena).unwrap();
        resolve_payload(result).map(|p| {
            let mut extras = String::new();
            p.write_extras(&mut extras);
            (
                p.variant.map(str::to_string),
                p.reason.map(str::to_string),
                extras,
            )
        })
    }

    /// The plain result of `rule` (not a resolve payload) as JSON.
    fn plain(rule: JsonValue, data: JsonValue) -> JsonValue {
        let engine = engine();
        let logic = engine.compile(&rule).unwrap();
        let arena = Bump::new();
        let result = engine.evaluate(&logic, &data, &arena).unwrap();
        assert!(resolve_payload(result).is_none(), "{rule}");
        serde_json::from_str(&result.to_string()).unwrap()
    }

    fn variant(rule: JsonValue) -> Option<String> {
        run(rule.clone(), json!({}))
            .unwrap_or_else(|| panic!("{rule}: not a resolve result"))
            .0
    }

    fn extras(rule: JsonValue, data: JsonValue) -> JsonValue {
        let (_, _, extras) = run(rule.clone(), data).unwrap_or_else(|| panic!("{rule}"));
        serde_json::from_str(&extras).unwrap()
    }

    #[test]
    fn argument_count() {
        assert_eq!(plain(json!({"resolve": []}), json!({})), JsonValue::Null);
        assert_eq!(
            plain(json!({"resolve": ["on", "R", [], "extra"]}), json!({})),
            JsonValue::Null
        );
        assert!(run(json!({"resolve": ["on"]}), json!({})).is_some());
        assert!(run(json!({"resolve": ["on", "R"]}), json!({})).is_some());
        assert!(run(json!({"resolve": ["on", "R", []]}), json!({})).is_some());
    }

    #[test]
    fn variant_forms() {
        assert_eq!(variant(json!({"resolve": ["on"]})).as_deref(), Some("on"));
        assert_eq!(variant(json!({"resolve": [""]})).as_deref(), Some(""));
        assert_eq!(variant(json!({"resolve": [true]})).as_deref(), Some("true"));
        assert_eq!(
            variant(json!({"resolve": [false]})).as_deref(),
            Some("false")
        );
        assert_eq!(variant(json!({"resolve": [7]})).as_deref(), Some("7"));
        assert_eq!(variant(json!({"resolve": [2.5]})).as_deref(), Some("2.5"));
        assert_eq!(variant(json!({"resolve": [null]})), None);
        // Malformed: objects and arrays.
        for bad in [json!({"a": 1}), json!(["on"])] {
            let rule = json!({"resolve": [{"var": "v"}]});
            assert_eq!(plain(rule, json!({"v": bad})), JsonValue::Null);
        }
    }

    #[test]
    fn reason_forms() {
        let reason = |r: JsonValue| run(json!({"resolve": ["on", r]}), json!({}));
        assert_eq!(
            reason(json!("ALLOWLIST")).unwrap().1.as_deref(),
            Some("ALLOWLIST")
        );
        assert_eq!(reason(json!(null)).unwrap().1, None);
        assert_eq!(
            reason(json!("")).unwrap().1,
            None,
            "an empty reason is none"
        );
        let computed = json!({"resolve": ["on", {"var": "r"}]});
        assert_eq!(plain(computed.clone(), json!({"r": 1})), JsonValue::Null);
        assert_eq!(plain(computed.clone(), json!({"r": true})), JsonValue::Null);
        assert_eq!(plain(computed, json!({"r": {"x": 1}})), JsonValue::Null);
    }

    #[test]
    fn metadata_forms() {
        let rule = |m: JsonValue| json!({"resolve": ["on", null, m]});
        assert_eq!(extras(rule(json!(null)), json!({})), json!({}));
        assert_eq!(extras(rule(json!([])), json!({})), json!({}));
        assert_eq!(
            extras(
                rule(json!([["a", "x"], ["b", true], ["c", 1], ["d", 0.25]])),
                json!({})
            ),
            json!({"metadata": {"a": "x", "b": true, "c": 1, "d": 0.25}})
        );
        // Malformed lists, pairs, keys and values.
        let computed = rule(json!({"var": "m"}));
        for bad in [
            json!("details"),
            json!({"details": "x"}),
            json!([["details"]]),
            json!([["details", "x", "y"]]),
            json!([[1, "x"]]),
            json!([["details", null]]),
            json!([["details", {"a": 1}]]),
            json!([["details", [1]]]),
            json!(["details", "x"]),
        ] {
            assert_eq!(
                plain(computed.clone(), json!({"m": bad.clone()})),
                JsonValue::Null,
                "{bad}"
            );
        }
    }

    #[test]
    fn non_finite_metadata_values_are_malformed() {
        // Integer division by zero is an error in datalogic and float division
        // saturates, so the non-finite values come from `ln`-free arithmetic
        // on huge floats: 1e308 * 10 overflows to +Inf.
        let inf = json!({"*": [1e308, 10]});
        let rule = json!({"resolve": ["on", null, [["share", inf]]]});
        assert_eq!(plain(rule, json!({})), JsonValue::Null);
        let neg = json!({"*": [-1e308, 10]});
        let rule = json!({"resolve": ["on", null, [["share", neg]]]});
        assert_eq!(plain(rule, json!({})), JsonValue::Null);
        // Validated before reserved keys are skipped.
        let rule = json!({"resolve": ["on", null, [["version", {"*": [1e308, 10]}], ["a", "x"]]]});
        assert_eq!(plain(rule, json!({})), JsonValue::Null);
        // A non-finite variant.
        let rule = json!({"resolve": [{"*": [1e308, 10]}]});
        assert_eq!(plain(rule, json!({})), JsonValue::Null);
    }

    #[test]
    fn reserved_keys_are_skipped() {
        let literal =
            json!({"resolve": ["on", null, [["flagSetId", "x"], ["version", 2], ["a", "kept"]]]});
        assert_eq!(
            extras(literal, json!({})),
            json!({"metadata": {"a": "kept"}})
        );
        let computed = json!({"resolve": ["on", null, [[{"var": "k"}, "x"], ["a", "kept"]]]});
        assert_eq!(
            extras(computed, json!({"k": "flagSetId"})),
            json!({"metadata": {"a": "kept"}})
        );
        let only = json!({"resolve": ["on", null, [["version", "x"]]]});
        assert_eq!(extras(only, json!({})), json!({}));
    }

    #[test]
    fn duplicate_keys_keep_the_last_value() {
        let rule = json!({"resolve": ["on", null, [["a", "1"], ["b", "x"], ["a", "2"]]]});
        let (_, _, text) = run(rule, json!({})).unwrap();
        assert_eq!(text, r#"{"metadata":{"b":"x","a":"2"}}"#);
    }

    #[test]
    fn extras_json_is_escaped() {
        let rule = json!({"resolve": ["on", "r\u{e9}\"\\\n\u{1}", [["k\"\u{1F600}", "v\t"]]]});
        let (_, reason, text) = run(rule, json!({})).unwrap();
        assert_eq!(reason.as_deref(), Some("r\u{e9}\"\\\n\u{1}"));
        let parsed: JsonValue = serde_json::from_str(&text).unwrap();
        assert_eq!(
            parsed,
            json!({"reason": "r\u{e9}\"\\\n\u{1}", "metadata": {"k\"\u{1F600}": "v\t"}})
        );
    }

    #[test]
    fn owned_extras_match_the_written_extras() {
        let rule =
            json!({"resolve": ["on", "R", [["a", "x"], ["n", 1], ["f", 0.5], ["b", false]]]});
        let engine = engine();
        let logic = engine.compile(&rule).unwrap();
        let arena = Bump::new();
        let data = json!({});
        let result = engine.evaluate(&logic, &data, &arena).unwrap();
        let payload = resolve_payload(result).unwrap();
        let mut written = String::new();
        payload.write_extras(&mut written);
        let owned = payload.extras().unwrap().to_json();
        assert_eq!(
            serde_json::from_str::<JsonValue>(&written).unwrap(),
            serde_json::from_str::<JsonValue>(&owned).unwrap()
        );
        assert!(resolve_payload(result).unwrap().has_extras());
        let bare = engine.compile(&json!({"resolve": ["on"]})).unwrap();
        let result = engine.evaluate(&bare, &data, &arena).unwrap();
        assert!(!resolve_payload(result).unwrap().has_extras());
        assert!(resolve_payload(result).unwrap().extras().is_none());
    }

    /// A literal-only call is not folded at compile time: folding would give
    /// an owned copy without the marker's address. Declaring the operator
    /// `pure()` (deterministic) breaks this.
    #[test]
    fn literal_calls_keep_the_marker() {
        assert!(run(json!({"resolve": ["on"]}), json!({})).is_some());
        assert!(run(json!({"resolve": ["on", "R", [["a", "x"]]]}), json!({})).is_some());
    }

    #[test]
    fn the_marker_survives_terminal_positions() {
        let data = json!({"c": "x", "targetingKey": "k"});
        for rule in [
            json!({"if": [true, {"resolve": ["on", "R"]}, "off"]}),
            json!({"if": [false, "off", {"resolve": ["on", "R"]}]}),
            json!({"if": [{"==": [{"var": "c"}, "x"]}, {"resolve": ["on", "R"]}, "off"]}),
            json!({"if": [{"resolve": ["on", "R"]}]}),
            json!({"if": [false, "off", {"if": [true, {"resolve": ["on", "R"]}, "off"]}]}),
            json!({"fractional": [{"var": "c"}, [{"resolve": ["on", "R"]}, 1], ["off", 0]]}),
            json!({"fractional": [[{"resolve": ["on", "R"]}, 1], ["off", 0]]}),
            json!({"fractional": [[{"resolve": ["on", "R"]}]]}),
            json!({"fractional": [{"var": "c"}, [{"resolve": ["on", "R"]}, 1, "off", 0]]}),
        ] {
            let result = run(rule.clone(), data.clone());
            assert_eq!(
                result.map(|(v, r, _)| (v, r)),
                Some((Some("on".to_string()), Some("R".to_string()))),
                "{rule}"
            );
        }
    }

    #[test]
    fn wrapping_buckets_does_not_change_the_bucket() {
        for key in ["a", "b", "c", "user-1", "user-2", "user-3", "zz"] {
            let data = json!({"k": key});
            let plain_bucket = plain(
                json!({"fractional": [{"var": "k"}, ["one", 30], ["two", 30], ["three", 40]]}),
                data.clone(),
            );
            let wrapped = run(
                json!({"fractional": [{"var": "k"},
                    [{"resolve": ["one", "R"]}, 30],
                    [{"resolve": ["two", "R"]}, 30],
                    [{"resolve": ["three", "R"]}, 40]]}),
                data,
            )
            .unwrap();
            assert_eq!(Some(plain_bucket.as_str().unwrap().to_string()), wrapped.0);
        }
    }

    #[test]
    fn context_data_cannot_forge_a_result() {
        let rule = json!({"if": [true, {"var": "pick"}, "off"]});
        for forged in [
            json!({"$flagd.resolve": ["on", "R", []]}),
            json!({"\u{0}flagd.resolve": ["on"]}),
            json!({"resolve": ["on", "INJECTED"]}),
            json!({"variant": "on", "reason": "INJECTED", "metadata": [["details", "x"]]}),
        ] {
            assert_eq!(
                plain(rule.clone(), json!({"pick": forged.clone()})),
                forged,
                "context data is returned as is"
            );
        }
    }

    #[test]
    fn nested_resolve_is_malformed() {
        assert_eq!(
            plain(json!({"resolve": [{"resolve": ["on"]}]}), json!({})),
            JsonValue::Null
        );
    }
}

//! Binary evaluation context (prototype, #135): the context of a flag with
//! known required keys, written by the host as typed records instead of JSON.
//!
//! ```text
//! i64 LE   $flagd.timestamp
//! records, until the end of the buffer:
//!   u16 LE  key index: position in the flag's sorted `requiredContextKeys`
//!   u8      tag
//!   payload by tag:
//!     0 null, 1 false, 2 true          (none)
//!     3 integer                        i64 LE
//!     4 float                          f64 LE
//!     5 string                         u32 LE length, UTF-8 bytes
//!     6 JSON (objects, arrays, ...)    u32 LE length, JSON text
//! ```
//!
//! Each key appears at most once. The core adds `$flagd` (`flagKey` from the
//! flag, `timestamp` from the header) and, if no record names it, an empty
//! `targetingKey`: the context equals the JSON context
//! `{...records, "targetingKey": "", "$flagd": {...}}` the hosts send today.
//! Strings borrow from the buffer; only JSON payloads are parsed.

use datalogic_rs::bumpalo::Bump;
use datalogic_rs::datavalue::NumberValue;
use datalogic_rs::{ArenaExt, DataValue};

/// Tag of a `null` value.
pub const TAG_NULL: u8 = 0;
/// Tag of `false`.
pub const TAG_FALSE: u8 = 1;
/// Tag of `true`.
pub const TAG_TRUE: u8 = 2;
/// Tag of an integer (i64 LE).
pub const TAG_INT: u8 = 3;
/// Tag of a float (f64 LE).
pub const TAG_FLOAT: u8 = 4;
/// Tag of a string (u32 LE length + UTF-8).
pub const TAG_STRING: u8 = 5;
/// Tag of any value as JSON text (u32 LE length + JSON).
pub const TAG_JSON: u8 = 6;

struct Reader<'a> {
    bytes: &'a [u8],
    pos: usize,
}

impl<'a> Reader<'a> {
    fn take(&mut self, n: usize) -> Result<&'a [u8], String> {
        let end = self
            .pos
            .checked_add(n)
            .filter(|&end| end <= self.bytes.len())
            .ok_or_else(|| format!("truncated at byte {}", self.pos))?;
        let out = &self.bytes[self.pos..end];
        self.pos = end;
        Ok(out)
    }

    fn array<const N: usize>(&mut self) -> Result<[u8; N], String> {
        let mut out = [0; N];
        out.copy_from_slice(self.take(N)?);
        Ok(out)
    }

    fn sized(&mut self) -> Result<&'a [u8], String> {
        let len = u32::from_le_bytes(self.array()?) as usize;
        self.take(len)
    }
}

/// Decodes a binary context for the flag `flag_key` whose sorted required
/// keys are `keys`, into the arena, enriched with `$flagd` and `targetingKey`.
pub fn decode<'a>(
    bytes: &'a [u8],
    keys: &'a [String],
    flag_key: &'a str,
    arena: &'a Bump,
) -> Result<&'a DataValue<'a>, String> {
    let mut r = Reader { bytes, pos: 0 };
    let timestamp = i64::from_le_bytes(r.array()?);
    let mut out: Vec<(&'a str, DataValue<'a>)> = Vec::with_capacity(keys.len() + 2);
    let mut has_targeting_key = false;
    while r.pos < bytes.len() {
        let index = u16::from_le_bytes(r.array()?) as usize;
        let key = keys
            .get(index)
            .ok_or_else(|| format!("key index {} out of range", index))?
            .as_str();
        let [tag] = r.array()?;
        let value = match tag {
            TAG_NULL => DataValue::Null,
            TAG_FALSE => DataValue::Bool(false),
            TAG_TRUE => DataValue::Bool(true),
            TAG_INT => DataValue::Number(NumberValue::Integer(i64::from_le_bytes(r.array()?))),
            TAG_FLOAT => DataValue::Number(NumberValue::Float(f64::from_le_bytes(r.array()?))),
            TAG_STRING => DataValue::String(
                std::str::from_utf8(r.sized()?).map_err(|e| format!("key '{}': {}", key, e))?,
            ),
            TAG_JSON => {
                let text =
                    std::str::from_utf8(r.sized()?).map_err(|e| format!("key '{}': {}", key, e))?;
                DataValue::from_str(text, arena).map_err(|e| format!("key '{}': {}", key, e))?
            }
            other => return Err(format!("unknown tag {}", other)),
        };
        has_targeting_key |= key == "targetingKey";
        out.push((key, value));
    }
    if !has_targeting_key {
        out.push(("targetingKey", DataValue::String("")));
    }
    let flagd = arena.object(&[
        ("flagKey", DataValue::String(flag_key)),
        (
            "timestamp",
            DataValue::Number(NumberValue::Integer(timestamp)),
        ),
    ]);
    out.push(("$flagd", *flagd));
    Ok(arena.object(&out))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn keys(list: &[&str]) -> Vec<String> {
        list.iter().map(|s| s.to_string()).collect()
    }

    fn record(buf: &mut Vec<u8>, index: u16, tag: u8, payload: &[u8]) {
        buf.extend_from_slice(&index.to_le_bytes());
        buf.push(tag);
        buf.extend_from_slice(payload);
    }

    fn sized(bytes: &[u8]) -> Vec<u8> {
        let mut out = (bytes.len() as u32).to_le_bytes().to_vec();
        out.extend_from_slice(bytes);
        out
    }

    #[test]
    fn decodes_to_the_json_context() {
        let keys = keys(&["n", "obj", "role", "score", "targetingKey", "x"]);
        let mut buf = 1765000000i64.to_le_bytes().to_vec();
        record(&mut buf, 2, TAG_STRING, &sized(b"admin"));
        record(&mut buf, 3, TAG_INT, &85i64.to_le_bytes());
        record(&mut buf, 5, TAG_FLOAT, &1.5f64.to_le_bytes());
        record(&mut buf, 0, TAG_NULL, &[]);
        record(&mut buf, 1, TAG_JSON, &sized(br#"{"a":[1,true]}"#));
        let arena = Bump::new();
        let data = decode(&buf, &keys, "f", &arena).unwrap();
        let json = r#"{"role":"admin","score":85,"x":1.5,"n":null,"obj":{"a":[1,true]},"targetingKey":"","$flagd":{"flagKey":"f","timestamp":1765000000}}"#;
        let expected = DataValue::from_str(json, &arena).unwrap();
        assert_eq!(data.to_string(), expected.to_string());
    }

    #[test]
    fn keeps_a_given_targeting_key() {
        let keys = keys(&["targetingKey"]);
        let mut buf = 7i64.to_le_bytes().to_vec();
        record(&mut buf, 0, TAG_STRING, &sized(b"user-1"));
        let arena = Bump::new();
        let data = decode(&buf, &keys, "f", &arena).unwrap();
        assert_eq!(
            data.to_string(),
            r#"{"targetingKey":"user-1","$flagd":{"flagKey":"f","timestamp":7}}"#
        );
    }

    #[test]
    fn rejects_malformed_input() {
        let keys = keys(&["a"]);
        let arena = Bump::new();
        assert!(decode(&[1, 2], &keys, "f", &arena).is_err(), "short header");
        let mut buf = 0i64.to_le_bytes().to_vec();
        record(&mut buf, 1, TAG_NULL, &[]);
        assert!(
            decode(&buf, &keys, "f", &arena).is_err(),
            "index out of range"
        );
        let mut buf = 0i64.to_le_bytes().to_vec();
        record(&mut buf, 0, 9, &[]);
        assert!(decode(&buf, &keys, "f", &arena).is_err(), "unknown tag");
        let mut buf = 0i64.to_le_bytes().to_vec();
        record(&mut buf, 0, TAG_STRING, &[200, 0, 0, 0, b'x']);
        assert!(
            decode(&buf, &keys, "f", &arena).is_err(),
            "truncated string"
        );
        let mut buf = 0i64.to_le_bytes().to_vec();
        record(&mut buf, 0, TAG_STRING, &sized(&[0xff]));
        assert!(decode(&buf, &keys, "f", &arena).is_err(), "bad UTF-8");
    }
}

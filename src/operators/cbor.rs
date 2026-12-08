//! Deterministic CBOR encoding of fractional bucketing inputs.
//!
//! flagd hashes a CBOR encoding of the bucketing input rather than its raw
//! string bytes, so that every provider (Go, Java, JS, Python, .NET, this
//! evaluator) produces the same bytes, and therefore the same bucket, for the
//! same logical value. See the flagd ADR
//! [fractional-non-string-rand-units](https://github.com/open-feature/flagd/blob/main/docs/architecture-decisions/fractional-non-string-rand-units.md)
//! and open-feature/flagd#2011.
//!
//! The encoder is a minimal, dependency-free implementation of RFC 8949
//! Section 4.2.1 "Core Deterministic Encoding" for the JSON data model,
//! matching flagd's reference (`fxamacker/cbor` with `CoreDetEncOptions`):
//!
//! | JSON value | CBOR encoding |
//! |------------|---------------|
//! | `null` | simple value `0xf6` |
//! | `false` / `true` | simple values `0xf4` / `0xf5` |
//! | string | text string (major type 3), UTF-8 |
//! | whole number in `[-2^63, 2^64-1]` | unsigned (major type 0) or negative (major type 1) integer |
//! | any other number | the shortest float (16, 32 or 64 bit) that holds the value exactly |
//! | array | definite-length array (major type 4) |
//! | object | definite-length map (major type 5), keys sorted bytewise by their encoding |
//!
//! Arguments and lengths always use the shortest form (preferred
//! serialization). Number normalization follows the ADR: a number without a
//! fractional part becomes an integer if it fits in `[-2^63, 2^64-1]` (so
//! `1.0` and `1` hash identically, and `-0.0` becomes `0`); anything else is
//! encoded as a float.

use datalogic_rs::datavalue::NumberValue;
use datalogic_rs::DataValue;
use serde_json::{Map, Number, Value};

const MAJOR_UNSIGNED: u8 = 0;
const MAJOR_NEGATIVE: u8 = 1;
const MAJOR_TEXT: u8 = 3;
const MAJOR_ARRAY: u8 = 4;
const MAJOR_MAP: u8 = 5;

const SIMPLE_FALSE: u8 = 0xf4;
const SIMPLE_TRUE: u8 = 0xf5;
const SIMPLE_NULL: u8 = 0xf6;
const FLOAT16: u8 = 0xf9;
const FLOAT32: u8 = 0xfa;
const FLOAT64: u8 = 0xfb;

/// `2^63` and `2^64` are exactly representable as `f64`.
const TWO_POW_63: f64 = 9_223_372_036_854_775_808.0;
const TWO_POW_64: f64 = 18_446_744_073_709_551_616.0;

/// Encodes a JSON value as deterministic CBOR (RFC 8949 Section 4.2.1).
pub fn encode(value: &Value) -> Vec<u8> {
    let mut out = Vec::with_capacity(32);
    encode_into(value, &mut out);
    out
}

/// Computes the fractional bucketing hash of a value: MurmurHash3 x86 32-bit
/// (seed 0) over its deterministic CBOR encoding.
pub fn bucketing_hash(value: &Value) -> u32 {
    murmurhash3::murmurhash3_x86_32(&encode(value), 0)
}

/// Computes the bucketing hash of the implicit input `[flagKey, targetingKey]`,
/// used by the fractional shorthand, without building an intermediate `Value`.
pub fn implicit_bucketing_hash(flag_key: &str, targeting_key: &str) -> u32 {
    let mut out = Vec::with_capacity(flag_key.len() + targeting_key.len() + 8);
    write_head(MAJOR_ARRAY, 2, &mut out);
    encode_text(flag_key, &mut out);
    encode_text(targeting_key, &mut out);
    murmurhash3::murmurhash3_x86_32(&out, 0)
}

fn encode_into(value: &Value, out: &mut Vec<u8>) {
    match value {
        Value::Null => out.push(SIMPLE_NULL),
        Value::Bool(false) => out.push(SIMPLE_FALSE),
        Value::Bool(true) => out.push(SIMPLE_TRUE),
        Value::String(s) => encode_text(s, out),
        Value::Number(n) => encode_number(n, out),
        Value::Array(items) => {
            write_head(MAJOR_ARRAY, items.len() as u64, out);
            for item in items {
                encode_into(item, out);
            }
        }
        Value::Object(map) => encode_map(map, out),
    }
}

fn encode_text(s: &str, out: &mut Vec<u8>) {
    write_head(MAJOR_TEXT, s.len() as u64, out);
    out.extend_from_slice(s.as_bytes());
}

fn encode_map(map: &Map<String, Value>, out: &mut Vec<u8>) {
    // Core deterministic encoding sorts keys bytewise by their encoded form.
    // For text-string keys the head encodes the length monotonically, so this
    // is: shorter UTF-8 byte length first, then bytewise comparison.
    let mut entries: Vec<(&String, &Value)> = map.iter().collect();
    entries.sort_unstable_by(|(a, _), (b, _)| {
        a.len()
            .cmp(&b.len())
            .then_with(|| a.as_bytes().cmp(b.as_bytes()))
    });
    write_head(MAJOR_MAP, entries.len() as u64, out);
    for (key, item) in entries {
        encode_text(key, out);
        encode_into(item, out);
    }
}

fn encode_number(n: &Number, out: &mut Vec<u8>) {
    if let Some(u) = n.as_u64() {
        write_head(MAJOR_UNSIGNED, u, out);
    } else if let Some(i) = n.as_i64() {
        encode_signed(i, out);
    } else if let Some(f) = n.as_f64() {
        encode_f64(f, out);
    }
}

fn encode_signed(i: i64, out: &mut Vec<u8>) {
    if i >= 0 {
        write_head(MAJOR_UNSIGNED, i as u64, out);
    } else {
        // Negative integer n is encoded with argument -1 - n, i.e. !n.
        write_head(MAJOR_NEGATIVE, !(i as u64), out);
    }
}

/// Encodes a float after ADR number normalization.
fn encode_f64(f: f64, out: &mut Vec<u8>) {
    if f.is_finite() && f.trunc() == f {
        // `-0.0 >= 0.0` holds, so negative zero becomes unsigned 0.
        if (0.0..TWO_POW_64).contains(&f) {
            write_head(MAJOR_UNSIGNED, f as u64, out);
            return;
        }
        if (-TWO_POW_63..0.0).contains(&f) {
            encode_signed(f as i64, out);
            return;
        }
    }
    encode_shortest_float(f, out);
}

/// Writes the shortest IEEE 754 float (half, single, double) that represents
/// `f` exactly. NaN is written as the canonical half `0x7e00`.
fn encode_shortest_float(f: f64, out: &mut Vec<u8>) {
    if f.is_nan() {
        out.push(FLOAT16);
        out.extend_from_slice(&0x7e00u16.to_be_bytes());
        return;
    }
    let single = f as f32;
    if f64::from(single) != f {
        out.push(FLOAT64);
        out.extend_from_slice(&f.to_bits().to_be_bytes());
        return;
    }
    if let Some(half) = f32_to_f16_exact(single) {
        out.push(FLOAT16);
        out.extend_from_slice(&half.to_be_bytes());
    } else {
        out.push(FLOAT32);
        out.extend_from_slice(&single.to_bits().to_be_bytes());
    }
}

/// Returns the IEEE 754 half-precision bits of `f` if `f` converts to half
/// precision without loss (including subnormal halves and infinities).
fn f32_to_f16_exact(f: f32) -> Option<u16> {
    let bits = f.to_bits();
    let sign = ((bits >> 16) & 0x8000) as u16;
    let exponent = ((bits >> 23) & 0xff) as i32;
    let mantissa = bits & 0x007f_ffff;

    if exponent == 0 {
        // Zero is exact; single-precision subnormals are far below half range.
        return (mantissa == 0).then_some(sign);
    }
    if exponent == 0xff {
        // Infinity (NaN is handled by the caller).
        return (mantissa == 0).then_some(sign | 0x7c00);
    }

    let power = exponent - 127;
    if (-14..=15).contains(&power) {
        // Normal half: the 13 low mantissa bits must be zero.
        if mantissa & 0x1fff != 0 {
            return None;
        }
        return Some(sign | (((power + 15) as u16) << 10) | (mantissa >> 13) as u16);
    }
    if (-24..-14).contains(&power) {
        // Subnormal half: value = m * 2^-24 with m in 1..=1023.
        let significand = mantissa | 0x0080_0000;
        let shift = (-(power + 1)) as u32;
        if significand & ((1u32 << shift) - 1) != 0 {
            return None;
        }
        return Some(sign | (significand >> shift) as u16);
    }
    None
}

/// Computes the fractional bucketing hash of an arena value (datalogic 5
/// operator arguments), byte-identical to [`bucketing_hash`] on the
/// equivalent `serde_json::Value`.
pub fn bucketing_hash_data(value: &DataValue<'_>) -> u32 {
    let mut out = Vec::with_capacity(32);
    encode_data_into(value, &mut out);
    murmurhash3::murmurhash3_x86_32(&out, 0)
}

/// Encodes an arena value as deterministic CBOR; see [`encode`].
pub fn encode_data(value: &DataValue<'_>) -> Vec<u8> {
    let mut out = Vec::with_capacity(32);
    encode_data_into(value, &mut out);
    out
}

fn encode_data_into(value: &DataValue<'_>, out: &mut Vec<u8>) {
    match value {
        DataValue::Null => out.push(SIMPLE_NULL),
        DataValue::Bool(false) => out.push(SIMPLE_FALSE),
        DataValue::Bool(true) => out.push(SIMPLE_TRUE),
        DataValue::String(s) => encode_text(s, out),
        DataValue::Number(NumberValue::Integer(i)) => encode_signed(*i, out),
        DataValue::Number(NumberValue::Float(f)) => encode_f64(*f, out),
        DataValue::Array(items) => {
            write_head(MAJOR_ARRAY, items.len() as u64, out);
            for item in items.iter() {
                encode_data_into(item, out);
            }
        }
        DataValue::Object(entries) => {
            // An arena object can carry duplicate keys (serde_json keeps the
            // last one): sort stably, then keep the last of each run.
            let mut sorted: Vec<&(&str, DataValue<'_>)> = entries.iter().collect();
            sorted.sort_by(|(a, _), (b, _)| {
                a.len()
                    .cmp(&b.len())
                    .then_with(|| a.as_bytes().cmp(b.as_bytes()))
            });
            let mut deduped: Vec<&(&str, DataValue<'_>)> = Vec::with_capacity(sorted.len());
            for entry in sorted {
                match deduped.last_mut() {
                    Some(last) if last.0 == entry.0 => *last = entry,
                    _ => deduped.push(entry),
                }
            }
            write_head(MAJOR_MAP, deduped.len() as u64, out);
            for (key, item) in deduped {
                encode_text(key, out);
                encode_data_into(item, out);
            }
        }
        // Not produced by JSON parsing; hash a stable placeholder.
        #[allow(unreachable_patterns)]
        _ => out.push(SIMPLE_NULL),
    }
}

/// Writes a CBOR head: major type plus argument in its shortest form.
fn write_head(major: u8, argument: u64, out: &mut Vec<u8>) {
    let major = major << 5;
    if argument < 24 {
        out.push(major | argument as u8);
    } else if argument <= u64::from(u8::MAX) {
        out.push(major | 24);
        out.push(argument as u8);
    } else if argument <= u64::from(u16::MAX) {
        out.push(major | 25);
        out.extend_from_slice(&(argument as u16).to_be_bytes());
    } else if argument <= u64::from(u32::MAX) {
        out.push(major | 26);
        out.extend_from_slice(&(argument as u32).to_be_bytes());
    } else {
        out.push(major | 27);
        out.extend_from_slice(&argument.to_be_bytes());
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn hex(bytes: &[u8]) -> String {
        bytes.iter().map(|b| format!("{:02x}", b)).collect()
    }

    fn f(v: f64) -> Value {
        Value::Number(Number::from_f64(v).unwrap())
    }

    /// Vectors from js-sdk-contrib flagd-core `cbor.spec.ts`
    /// (Python cbor2 canonical + ADR normalization).
    #[test]
    #[allow(clippy::approx_constant)] // 3.14 is a test vector, not PI
    fn js_flagd_core_vectors() {
        let vectors: Vec<(&str, Value, &str)> = vec![
            ("true", json!(true), "f5"),
            ("false", json!(false), "f4"),
            ("string hello", json!("hello"), "6568656c6c6f"),
            ("string \"null\"", json!("null"), "646e756c6c"),
            ("empty string", json!(""), "60"),
            ("int 0", json!(0), "00"),
            ("int 1", json!(1), "01"),
            ("float 1.0 -> int", f(1.0), "01"),
            ("-0.0 -> int 0", f(-0.0), "00"),
            ("int -2", json!(-2), "21"),
            ("float -2.0 -> int", f(-2.0), "21"),
            ("int 23", json!(23), "17"),
            ("int 24 (uint8)", json!(24), "1818"),
            ("int 255 (uint8 max)", json!(255), "18ff"),
            ("int 256 (uint16)", json!(256), "190100"),
            ("int 65535 (uint16 max)", json!(65535), "19ffff"),
            ("int 65536 (uint32)", json!(65536), "1a00010000"),
            (
                "int 4294967295 (uint32 max)",
                json!(4294967295u64),
                "1affffffff",
            ),
            (
                "int 4294967296 (uint64)",
                json!(4294967296u64),
                "1b0000000100000000",
            ),
            (
                "int max safe",
                json!(9007199254740991u64),
                "1b001fffffffffffff",
            ),
            ("float 1.25 (float16)", f(1.25), "f93d00"),
            ("float 3.14 (float64)", f(3.14), "fb40091eb851eb851f"),
            ("float 0.1 (float64)", f(0.1), "fb3fb999999999999a"),
            ("float 65504.0 -> int (uint16)", f(65504.0), "19ffe0"),
            ("float 65505.0 -> int (uint16)", f(65505.0), "19ffe1"),
            ("float32 max", f(3.4028234663852886e38), "fa7f7fffff"),
            ("float64 3.5e38", f(3.5e38), "fb47f074f8c4d3cd7b"),
            (
                "object {a:1,b:2}",
                json!({"a": 1, "b": 2}),
                "a2616101616202",
            ),
            (
                "object {b:2,a:1}",
                json!({"b": 2, "a": 1}),
                "a2616101616202",
            ),
            (
                "nested object (sorted keys)",
                json!({"user": {"id": 7, "admin": true}, "tags": ["x", "y"]}),
                "a2647461677382617861796475736572a2626964076561646d696ef5",
            ),
            (
                "array [flagKey, targetingKey]",
                json!(["my-flag", "user-123"]),
                "82676d792d666c616768757365722d313233",
            ),
        ];
        for (name, input, expected) in vectors {
            assert_eq!(hex(&encode(&input)), expected, "{}", name);
        }
    }

    /// Vectors from flagd `core/pkg/evaluator/fractional_test.go`
    /// (`TestEncodeDeterministicCBORInt64Boundaries`).
    #[test]
    fn go_flagd_int64_boundary_vectors() {
        let vectors: Vec<(&str, f64, &str)> = vec![
            ("-2^63", -TWO_POW_63, "3b7fffffffffffffff"),
            (
                "largest float64 < 2^63",
                TWO_POW_63 - 1024.0,
                "1b7ffffffffffffc00",
            ),
            ("2^63", TWO_POW_63, "1b8000000000000000"),
            ("1e19", 1e19, "1b8ac7230489e80000"),
            (
                "largest float64 < 2^64",
                TWO_POW_64 - 2048.0,
                "1bfffffffffffff800",
            ),
            ("2^64 stays float", TWO_POW_64, "fa5f800000"),
        ];
        for (name, input, expected) in vectors {
            assert_eq!(hex(&encode(&f(input))), expected, "{}", name);
        }
    }

    #[test]
    fn shortest_float_selection() {
        // Smallest positive subnormal half (2^-24) and smallest normal half (2^-14).
        assert_eq!(hex(&encode(&f(5.960464477539063e-8))), "f90001");
        assert_eq!(hex(&encode(&f(6.103515625e-5))), "f90400");
        // Largest subnormal half: 1023 * 2^-24.
        assert_eq!(hex(&encode(&f(1023.0 / 16_777_216.0))), "f903ff");
        // Half of the smallest subnormal half is only representable as float32.
        assert_eq!(hex(&encode(&f(2.9802322387695312e-8))), "fa33000000");
        assert_eq!(hex(&encode(&f(-1.5))), "f9be00");
        assert_eq!(hex(&encode(&f(0.5))), "f93800");
        // Smallest normal float32, and float64 extremes.
        assert_eq!(hex(&encode(&f(1.1754943508222875e-38))), "fa00800000");
        assert_eq!(
            hex(&encode(&f(f64::MAX))),
            "fb7fefffffffffffff",
            "f64::MAX is whole but beyond 2^64 and stays a float"
        );
        assert_eq!(hex(&encode(&f(5e-324))), "fb0000000000000001");
    }

    #[test]
    fn non_finite_floats_use_half_precision() {
        let mut out = Vec::new();
        encode_shortest_float(f64::NAN, &mut out);
        encode_shortest_float(f64::INFINITY, &mut out);
        encode_shortest_float(f64::NEG_INFINITY, &mut out);
        assert_eq!(hex(&out), "f97e00f97c00f9fc00");
    }

    #[test]
    fn integer_boundaries() {
        assert_eq!(hex(&encode(&json!(-1))), "20");
        assert_eq!(hex(&encode(&json!(-24))), "37");
        assert_eq!(hex(&encode(&json!(-25))), "3818");
        assert_eq!(hex(&encode(&json!(i64::MIN))), "3b7fffffffffffffff");
        assert_eq!(hex(&encode(&json!(u64::MAX))), "1bffffffffffffffff");
    }

    #[test]
    fn map_keys_sort_by_length_then_bytes() {
        // "z" (1 byte) sorts before "aa" (2 bytes); "ÿ" is 2 UTF-8 bytes (c3 bf).
        assert_eq!(hex(&encode(&json!({"aa": 2, "z": 1}))), "a2617a0162616102");
        assert_eq!(
            hex(&encode(&json!({"aaa": 1, "ÿ": 2}))),
            "a262c3bf026361616101"
        );
        assert_eq!(hex(&encode(&json!({}))), "a0");
        assert_eq!(hex(&encode(&json!([]))), "80");
        assert_eq!(hex(&encode(&json!(null))), "f6");
    }

    #[test]
    fn long_strings_use_extended_length_heads() {
        let s23 = "a".repeat(23);
        let s24 = "a".repeat(24);
        let s256 = "a".repeat(256);
        assert_eq!(&hex(&encode(&json!(s23)))[..2], "77");
        assert_eq!(&hex(&encode(&json!(s24)))[..4], "7818");
        assert_eq!(&hex(&encode(&json!(s256)))[..6], "790100");
        let s65536 = "a".repeat(65536);
        assert_eq!(&hex(&encode(&json!(s65536)))[..10], "7a00010000");
    }

    #[test]
    fn implicit_hash_matches_array_encoding() {
        assert_eq!(
            implicit_bucketing_hash("my-flag", "user-123"),
            bucketing_hash(&json!(["my-flag", "user-123"]))
        );
    }
}

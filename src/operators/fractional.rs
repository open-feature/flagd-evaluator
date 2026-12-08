//! Fractional operator for percentage-based bucket assignment.
//!
//! The fractional operator uses consistent hashing to assign users to buckets
//! for A/B testing scenarios. The bucketing input is encoded as deterministic
//! CBOR (see [`super::cbor`]) and hashed with MurmurHash3, as specified by
//! flagd (open-feature/flagd#2011).
//!
//! datalogic-rs 5 evaluates custom operator arguments before the call, so the
//! operator works on arena values (`&DataValue`) and returns the selected
//! bucket name without copying it.

use super::cbor::{bucketing_hash, bucketing_hash_data, implicit_bucketing_hash};
use datalogic_rs::bumpalo::Bump;
use datalogic_rs::operator::EvalContext;
use datalogic_rs::{ArenaExt, CustomOperator, CustomOperatorInfo, DataValue, Error};
use serde_json::Value;

/// Custom operator for fractional/percentage-based bucket assignment.
///
/// The fractional operator uses consistent hashing to assign users to buckets
/// for A/B testing scenarios.
pub struct FractionalOperator;

impl CustomOperator for FractionalOperator {
    fn evaluate<'a>(
        &self,
        args: &[&'a DataValue<'a>],
        context: &mut EvalContext<'_, 'a>,
        arena: &'a Bump,
    ) -> datalogic_rs::Result<&'a DataValue<'a>> {
        let Some(first) = args.first() else {
            return Err(Error::invalid_arguments(
                "fractional operator requires at least one bucket definition",
            ));
        };

        // Bucketing input (flagd ADR "fractional-non-string-rand-units"):
        // - null: rejected; the operator returns null so the default variant is used
        // - array: no explicit input; bucket on [flagKey, targetingKey], which
        //   requires a non-empty string targetingKey (otherwise null)
        // - anything else (string, number, boolean, object): explicit input
        let (hash, start_index) = match first {
            DataValue::Null => return Ok(arena.null()),
            DataValue::Array(_) => {
                let data = context.root_input();
                let targeting_key = match data.get("targetingKey") {
                    Some(DataValue::String(s)) if !s.is_empty() => *s,
                    _ => return Ok(arena.null()),
                };
                let flag_key = data
                    .get("$flagd")
                    .and_then(|v| v.get("flagKey"))
                    .and_then(|v| v.as_str())
                    .unwrap_or("");
                (implicit_bucketing_hash(flag_key, targeting_key), 0)
            }
            explicit => (bucketing_hash_data(explicit), 1),
        };

        // Flat list of [name, weight, name, weight, ...]
        let mut bucket_values: Vec<&'a DataValue<'a>> = Vec::with_capacity(8);
        if start_index == 1 && args.len() == 2 {
            // Single array format: ["key", ["bucket1", 50, "bucket2", 50]]
            match args[1] {
                DataValue::Array(items) => bucket_values.extend(items.iter()),
                _ => {
                    return Err(Error::invalid_arguments(
                        "Second argument must be an array of bucket definitions",
                    ))
                }
            }
        } else {
            // Multiple array format: ["key", ["bucket1", 50], ["bucket2", 50]]
            // or shorthand: [["bucket1"], ["bucket2", weight]]
            for arg in &args[start_index..] {
                match arg {
                    DataValue::Array(def) if def.len() >= 2 => {
                        bucket_values.push(&def[0]);
                        bucket_values.push(&def[1]);
                    }
                    // Shorthand: [name] implies weight of 1
                    DataValue::Array(def) if def.len() == 1 => {
                        bucket_values.push(&def[0]);
                        bucket_values.push(arena.i64(1));
                    }
                    DataValue::Array(_) => {}
                    other => {
                        return Err(Error::invalid_arguments(format!(
                            "Bucket definition must be an array, got: {:?}",
                            other
                        )))
                    }
                }
            }
        }

        match distribute(hash, &bucket_values) {
            Ok(index) => Ok(bucket_values[index]),
            Err(e) => Err(Error::custom_message(e)),
        }
    }

    fn info(&self) -> CustomOperatorInfo {
        // Reads targetingKey and $flagd.flagKey from the root for the
        // shorthand form, so the context must not be projected away.
        CustomOperatorInfo::opaque()
    }
}

/// A bucket-definition element, as a JSON value or an arena value.
trait BucketValue {
    fn bucket_name(&self) -> Option<&str>;
    /// `Ok(weight)`, `Err(true)` for a number that is not a non-negative
    /// integer, `Err(false)` for a non-number.
    fn bucket_weight(&self) -> Result<u64, bool>;
}

impl BucketValue for Value {
    fn bucket_name(&self) -> Option<&str> {
        self.as_str()
    }
    fn bucket_weight(&self) -> Result<u64, bool> {
        match self {
            Value::Number(n) => n.as_u64().ok_or(true),
            _ => Err(false),
        }
    }
}

impl BucketValue for DataValue<'_> {
    fn bucket_name(&self) -> Option<&str> {
        self.as_str()
    }
    fn bucket_weight(&self) -> Result<u64, bool> {
        match self {
            DataValue::Number(n) => n.as_u64().ok_or(true),
            _ => Err(false),
        }
    }
}

/// Evaluates the fractional operator for consistent bucket assignment.
///
/// The fractional operator takes a bucket key (typically a user ID) and
/// a list of bucket definitions with integer weights. It uses consistent hashing
/// to always assign the same bucket key to the same bucket.
///
/// # Algorithm
///
/// Uses high-resolution integer arithmetic instead of float-based percentage
/// bucketing. The MurmurHash3 value is mapped uniformly into `[0, totalWeight)`
/// using a single multiply-and-shift:
///
/// ```text
/// bucket = (u64(hash) * u64(totalWeight)) >> 32
/// ```
///
/// Weights must be non-negative integers summing to at most `i32::MAX`
/// (2,147,483,647).
///
/// # Arguments
/// * `hash_input` - The bucketing input (e.g. a user ID); any JSON value,
///   hashed via its deterministic CBOR encoding
/// * `buckets` - Array of [name, weight, name, weight, ...] values
///
/// # Returns
/// The name of the selected bucket, or an error if the input is invalid
///
/// # Example
/// ```json
/// {"fractional": ["user123", ["control", 50, "treatment", 50]]}
/// ```
/// This will consistently assign "user123" to either "control" or "treatment"
/// based on its hash value.
pub fn fractional(hash_input: &Value, buckets: &[Value]) -> Result<String, String> {
    let refs: Vec<&Value> = buckets.iter().collect();
    let index = distribute(bucketing_hash(hash_input), &refs)?;
    Ok(buckets[index].as_str().unwrap_or_default().to_string())
}

/// Selects a bucket for a precomputed bucketing hash. Returns the index (into
/// `buckets`) of the selected bucket's name.
fn distribute<T: BucketValue + ?Sized>(hash: u32, buckets: &[&T]) -> Result<usize, String> {
    if buckets.is_empty() {
        return Err("Fractional operator requires at least one bucket".to_string());
    }

    // Parse bucket definitions: [name1, weight1, name2, weight2, ...]
    let mut bucket_defs: Vec<(usize, u64)> = Vec::with_capacity(buckets.len() / 2);
    let mut total_weight: u64 = 0;

    let mut i = 0;
    while i < buckets.len() {
        let name_index = i;
        let name = match buckets[i].bucket_name() {
            Some(s) => s,
            None => return Err(format!("Bucket name at index {} must be a string", i)),
        };

        i += 1;

        if i >= buckets.len() {
            return Err(format!("Missing weight for bucket '{}'", name));
        }

        let weight = match buckets[i].bucket_weight() {
            Ok(w) => w,
            Err(true) => {
                return Err(format!(
                    "Weight for bucket '{}' must be a positive integer",
                    name
                ))
            }
            Err(false) => return Err(format!("Weight for bucket '{}' must be a number", name)),
        };

        total_weight = total_weight
            .checked_add(weight)
            .ok_or_else(|| "Total weight overflow".to_string())?;

        bucket_defs.push((name_index, weight));
        i += 1;
    }

    if bucket_defs.is_empty() {
        return Err("No valid bucket definitions found".to_string());
    }

    if total_weight == 0 {
        return Err("Total weight must be greater than zero".to_string());
    }

    // Weights must not exceed MaxInt32 to ensure safe integer arithmetic
    if total_weight > i32::MAX as u64 {
        return Err(format!(
            "Total weight {} exceeds maximum allowed value of {}",
            total_weight,
            i32::MAX
        ));
    }

    // `hash` is MurmurHash3 x86_32 (seed 0) over the deterministic CBOR
    // encoding of the bucketing input (see `cbor::bucketing_hash`).
    // Map the 32-bit hash uniformly into [0, totalWeight).
    let bucket_value: u64 = (hash as u64 * total_weight) >> 32;

    let mut cumulative_weight: u64 = 0;
    for (name_index, weight) in &bucket_defs {
        cumulative_weight += weight;
        if bucket_value < cumulative_weight {
            return Ok(*name_index);
        }
    }

    // Unreachable for valid inputs: bucket_value < total_weight always holds.
    Ok(bucket_defs.last().unwrap().0)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    /// Buckets on an explicit string input, as `{"fractional": ["<key>", ...]}` does.
    fn fractional(key: &str, buckets: &[Value]) -> Result<String, String> {
        super::fractional(&Value::from(key), buckets)
    }

    #[test]
    fn test_fractional_50_50_consistent() {
        let buckets = vec![json!("control"), json!(50), json!("treatment"), json!(50)];

        // Same key must always yield the same bucket
        let result1 = fractional("user-123", &buckets).unwrap();
        let result2 = fractional("user-123", &buckets).unwrap();
        assert_eq!(result1, result2);
    }

    #[test]
    fn test_fractional_50_50_both_reachable() {
        let buckets = vec![json!("control"), json!(50), json!("treatment"), json!(50)];

        let mut seen_control = false;
        let mut seen_treatment = false;
        for i in 0..100 {
            match fractional(&format!("user-{}", i), &buckets)
                .unwrap()
                .as_str()
            {
                "control" => seen_control = true,
                "treatment" => seen_treatment = true,
                other => panic!("Unexpected bucket: {}", other),
            }
        }
        assert!(seen_control, "control bucket must be reachable");
        assert!(seen_treatment, "treatment bucket must be reachable");
    }

    #[test]
    fn test_fractional_unequal_weights() {
        let buckets = vec![json!("small"), json!(10), json!("large"), json!(90)];

        let mut small_count = 0u32;
        let mut large_count = 0u32;
        for i in 0..1000 {
            match fractional(&format!("user-{}", i), &buckets)
                .unwrap()
                .as_str()
            {
                "small" => small_count += 1,
                "large" => large_count += 1,
                other => panic!("Unexpected bucket: {}", other),
            }
        }
        // 90/10 split — large should dominate
        assert!(
            large_count > small_count * 3,
            "large ({}) should dominate small ({})",
            large_count,
            small_count
        );
    }

    #[test]
    fn test_fractional_high_resolution_weights() {
        // Weights well above 100 — impossible with old float/percentage approach
        let buckets = vec![
            json!("a"),
            json!(1000),
            json!("b"),
            json!(1000),
            json!("c"),
            json!(1000),
        ];
        let mut counts = std::collections::HashMap::new();
        for i in 0..3000 {
            let r = fractional(&format!("u-{}", i), &buckets).unwrap();
            *counts.entry(r).or_insert(0u32) += 1;
        }
        for bucket in ["a", "b", "c"] {
            let c = counts.get(bucket).copied().unwrap_or(0);
            // Each should get roughly 1/3; allow generous tolerance
            assert!(
                c > 500 && c < 1500,
                "bucket '{}' got {} assignments (expected ~1000)",
                bucket,
                c
            );
        }
    }

    #[test]
    fn test_fractional_max_int32_total_weight() {
        // Total weight exactly at the MaxInt32 boundary must succeed
        let half = i32::MAX as u64 / 2;
        let remainder = i32::MAX as u64 - half * 2;
        let buckets = vec![
            json!("a"),
            Value::Number(serde_json::Number::from(half)),
            json!("b"),
            Value::Number(serde_json::Number::from(half + remainder)),
        ];
        let result = fractional("any-key", &buckets);
        assert!(result.is_ok(), "MaxInt32 total weight must be accepted");
    }

    #[test]
    fn test_fractional_exceeds_max_int32_rejected() {
        let over: u64 = i32::MAX as u64 + 1;
        let buckets = vec![json!("a"), Value::Number(serde_json::Number::from(over))];
        let result = fractional("any-key", &buckets);
        assert!(result.is_err(), "Total weight > MaxInt32 must be rejected");
        assert!(
            result.unwrap_err().contains("exceeds maximum"),
            "Error message should mention maximum"
        );
    }

    #[test]
    fn test_fractional_empty_buckets() {
        assert!(fractional("user-123", &[]).is_err());
    }

    #[test]
    fn test_fractional_missing_weight() {
        let buckets = vec![json!("only-name")];
        assert!(fractional("user-123", &buckets).is_err());
    }

    #[test]
    fn test_fractional_invalid_name_type() {
        let buckets = vec![json!(123), json!(50)];
        assert!(fractional("user-123", &buckets).is_err());
    }

    #[test]
    fn test_fractional_invalid_weight_type() {
        let buckets = vec![json!("bucket"), json!("not-a-number")];
        assert!(fractional("user-123", &buckets).is_err());
    }

    #[test]
    fn test_fractional_single_bucket() {
        let buckets = vec![json!("only"), json!(100)];
        assert_eq!(fractional("any-key", &buckets).unwrap(), "only");
        assert_eq!(fractional("another-key", &buckets).unwrap(), "only");
    }

    #[test]
    fn test_fractional_integer_arithmetic_matches_spec() {
        // Verify the formula: bucket_value = (hash as u64 * totalWeight) >> 32
        // for a known hash, so the algorithm is pinned against regression.
        let key = "test-key";
        let hash = bucketing_hash(&json!(key));
        let total_weight: u64 = 100;
        let expected_bucket_value = (hash as u64 * total_weight) >> 32;

        let buckets = vec![json!("low"), json!(50u64), json!("high"), json!(50u64)];
        let result = fractional(key, &buckets).unwrap();

        let expected = if expected_bucket_value < 50 {
            "low"
        } else {
            "high"
        };
        assert_eq!(
            result, expected,
            "bucket assignment must match the spec formula"
        );
    }
}

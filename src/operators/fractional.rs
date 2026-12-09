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
use datalogic_rs::{ArenaExt, CustomOperator, CustomOperatorInfo, DataValue};
use serde_json::Value;

/// Custom operator for fractional/percentage-based bucket assignment.
///
/// The fractional operator uses consistent hashing to assign users to buckets
/// for A/B testing scenarios.
pub struct FractionalOperator;

impl CustomOperator for FractionalOperator {
    /// Returns the selected bucket's name, or `null` (the flag falls back to
    /// its default variant) for invalid input, a missing bucketing value or
    /// weights that sum to zero, as specified by the flagd fractional
    /// operation spec and implemented by flagd (`core/pkg/evaluator/fractional.go`).
    fn evaluate<'a>(
        &self,
        args: &[&'a DataValue<'a>],
        context: &mut EvalContext<'_, 'a>,
        arena: &'a Bump,
    ) -> datalogic_rs::Result<&'a DataValue<'a>> {
        let Some(first) = args.first() else {
            return Ok(arena.null());
        };

        // Bucketing input (flagd ADR "fractional-non-string-rand-units"):
        // - null: an error; the operator returns null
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

        // (name, weight) per bucket; a missing weight is `None`.
        let mut buckets: Vec<(&'a DataValue<'a>, Option<&'a DataValue<'a>>)> =
            Vec::with_capacity(8);
        if start_index == 1 && args.len() == 2 {
            // Single array format: ["key", ["bucket1", 50, "bucket2", 50]]
            let DataValue::Array(items) = args[1] else {
                return Ok(arena.null());
            };
            let mut items = items.iter();
            while let Some(name) = items.next() {
                match items.next() {
                    Some(weight) => buckets.push((name, Some(weight))),
                    // A name without a weight is malformed in this format.
                    None => return Ok(arena.null()),
                }
            }
        } else {
            // Multiple array format: ["key", ["bucket1", 50], ["bucket2", 50]]
            // or shorthand: [["bucket1"], ["bucket2", weight]]
            for arg in &args[start_index..] {
                match arg {
                    DataValue::Array([name]) => buckets.push((name, None)),
                    DataValue::Array([name, weight, ..]) => buckets.push((name, Some(weight))),
                    // Not an array, or an empty one.
                    _ => return Ok(arena.null()),
                }
            }
        }

        Ok(distribute(hash, &buckets)
            .map(|index| buckets[index].0)
            .unwrap_or_else(|_| arena.null()))
    }

    fn info(&self) -> CustomOperatorInfo {
        // Reads targetingKey and $flagd.flagKey from the root for the
        // shorthand form, so the context must not be projected away.
        CustomOperatorInfo::opaque()
    }
}

/// A bucket-definition element, as a JSON value or an arena value.
trait BucketValue {
    /// Whether the value can name a bucket: a string, boolean, number or
    /// null (the targeting result then selects a variant like any other
    /// targeting result does), or a `resolve` result. Names are never
    /// hashed, so wrapping one in `resolve` doesn't change the bucket.
    fn is_bucket_name(&self) -> bool;
    /// `None` for null; otherwise a number, or `Err` for any other value.
    fn bucket_weight(&self) -> Result<Option<f64>, ()>;
}

impl BucketValue for Value {
    fn is_bucket_name(&self) -> bool {
        !matches!(self, Value::Array(_) | Value::Object(_))
    }
    fn bucket_weight(&self) -> Result<Option<f64>, ()> {
        match self {
            Value::Null => Ok(None),
            Value::Number(n) => n.as_f64().map(Some).ok_or(()),
            _ => Err(()),
        }
    }
}

impl BucketValue for DataValue<'_> {
    fn is_bucket_name(&self) -> bool {
        matches!(
            self,
            DataValue::Null | DataValue::Bool(_) | DataValue::Number(_) | DataValue::String(_)
        ) || super::resolve::resolve_payload(self).is_some()
    }
    fn bucket_weight(&self) -> Result<Option<f64>, ()> {
        match self {
            DataValue::Null => Ok(None),
            DataValue::Number(n) => Ok(Some(n.as_f64())),
            _ => Err(()),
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
/// Weights must be integers; negative weights count as zero, and the sum
/// must not exceed `i32::MAX` (2,147,483,647).
///
/// # Arguments
/// * `hash_input` - The bucketing input (e.g. a user ID); any JSON value,
///   hashed via its deterministic CBOR encoding
/// * `buckets` - Array of [name, weight, name, weight, ...] values
///
/// # Returns
/// The name of the selected bucket, or an error if the input is invalid or
/// all weights are zero (the operator then returns `null`)
///
/// # Example
/// ```json
/// {"fractional": ["user123", ["control", 50, "treatment", 50]]}
/// ```
/// This will consistently assign "user123" to either "control" or "treatment"
/// based on its hash value.
pub fn fractional(hash_input: &Value, buckets: &[Value]) -> Result<String, String> {
    if !buckets.len().is_multiple_of(2) {
        return Err("Every bucket needs a name and a weight".to_string());
    }
    let pairs: Vec<(&Value, Option<&Value>)> = buckets
        .chunks(2)
        .map(|pair| (&pair[0], Some(&pair[1])))
        .collect();
    let index = distribute(bucketing_hash(hash_input), &pairs)?;
    Ok(match pairs[index].0 {
        Value::String(name) => name.clone(),
        other => other.to_string(),
    })
}

/// Selects a bucket for a precomputed bucketing hash. Returns the index (into
/// `buckets`) of the selected bucket.
///
/// A missing or null weight is 1; a negative weight is 0. Errors for a name
/// that is not a string, boolean, number or null, a weight that is not an
/// integer, a sum of weights above `i32::MAX`, and a sum of zero.
fn distribute<T: BucketValue + ?Sized>(
    hash: u32,
    buckets: &[(&T, Option<&T>)],
) -> Result<usize, String> {
    if buckets.is_empty() {
        return Err("Fractional operator requires at least one bucket".to_string());
    }

    let mut weights: Vec<u64> = Vec::with_capacity(buckets.len());
    let mut total_weight: u64 = 0;
    for (i, (name, weight)) in buckets.iter().enumerate() {
        if !name.is_bucket_name() {
            return Err(format!(
                "Bucket name at index {} must be a string, boolean, number or null",
                i
            ));
        }
        let weight = match weight.map(|w| w.bucket_weight()) {
            None | Some(Ok(None)) => 1.0,
            Some(Ok(Some(w))) => w,
            Some(Err(())) => return Err(format!("Weight of bucket {} must be a number", i)),
        };
        if weight.fract() != 0.0 || !weight.is_finite() {
            return Err(format!("Weight of bucket {} must be an integer", i));
        }
        if weight > i32::MAX as f64 {
            return Err(format!(
                "Weight of bucket {} exceeds maximum allowed value of {}",
                i,
                i32::MAX
            ));
        }
        // Negative weights (e.g. from rollout arithmetic) count as zero.
        let weight = weight.max(0.0) as u64;
        total_weight += weight;
        weights.push(weight);
    }

    // Weights must not exceed MaxInt32 to ensure safe integer arithmetic
    if total_weight > i32::MAX as u64 {
        return Err(format!(
            "Total weight {} exceeds maximum allowed value of {}",
            total_weight,
            i32::MAX
        ));
    }
    if total_weight == 0 {
        return Err("Total weight must be greater than zero".to_string());
    }

    // `hash` is MurmurHash3 x86_32 (seed 0) over the deterministic CBOR
    // encoding of the bucketing input (see `cbor::bucketing_hash`).
    // Map the 32-bit hash uniformly into [0, totalWeight).
    let bucket_value: u64 = (hash as u64 * total_weight) >> 32;

    let mut cumulative_weight: u64 = 0;
    for (index, weight) in weights.iter().enumerate() {
        cumulative_weight += weight;
        if bucket_value < cumulative_weight {
            return Ok(index);
        }
    }

    // Unreachable for valid inputs: bucket_value < total_weight always holds.
    Ok(weights.len() - 1)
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
        let buckets = vec![json!({"a": 1}), json!(50)];
        assert!(fractional("user-123", &buckets).is_err());
        let buckets = vec![json!(["a"]), json!(50)];
        assert!(fractional("user-123", &buckets).is_err());
    }

    #[test]
    fn test_fractional_non_string_names() {
        // Booleans, numbers and null name buckets too (flagd spec).
        assert_eq!(fractional("k", &[json!(true), json!(1)]).unwrap(), "true");
        assert_eq!(fractional("k", &[json!(7), json!(1)]).unwrap(), "7");
        assert_eq!(fractional("k", &[json!(null), json!(1)]).unwrap(), "null");
    }

    #[test]
    fn test_fractional_negative_weight_is_zero() {
        let buckets = vec![json!("one"), json!(-50), json!("two"), json!(100)];
        for i in 0..100 {
            assert_eq!(fractional(&format!("u-{}", i), &buckets).unwrap(), "two");
        }
    }

    #[test]
    fn test_fractional_zero_total_weight() {
        let buckets = vec![json!("one"), json!(0), json!("two"), json!(-1)];
        assert!(fractional("k", &buckets).is_err());
    }

    #[test]
    fn test_fractional_weights_must_be_integers() {
        assert!(fractional("k", &[json!("a"), json!(1.5)]).is_err());
        // An integral float is an integer weight.
        assert_eq!(fractional("k", &[json!("a"), json!(2.0)]).unwrap(), "a");
        // A null weight is the default weight 1.
        assert_eq!(fractional("k", &[json!("a"), json!(null)]).unwrap(), "a");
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

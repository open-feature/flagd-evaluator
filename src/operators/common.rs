//! String prefix/suffix operators.
//!
//! datalogic-rs 4 shipped `starts_with` / `ends_with` built in; in 5.x they
//! live in the `ext-string` family, which coerces non-string arguments to
//! their string form (`starts_with(123, "1")` is `true`). This crate leaves
//! `ext-string` out and registers these operators with the flagd semantics
//! (flagd starts-with/ends-with operation spec): exactly two string
//! arguments, otherwise the result is `null`, so the flag falls back to its
//! default variant.

use datalogic_rs::bumpalo::Bump;
use datalogic_rs::operator::EvalContext;
use datalogic_rs::{ArenaExt, CustomOperator, CustomOperatorInfo, DataValue};

fn string_op<'a>(
    args: &[&'a DataValue<'a>],
    arena: &'a Bump,
    op: impl Fn(&str, &str) -> bool,
) -> datalogic_rs::Result<&'a DataValue<'a>> {
    let [text, pattern] = args else {
        return Ok(arena.null());
    };
    Ok(match (text.as_str(), pattern.as_str()) {
        (Some(text), Some(pattern)) => arena.bool(op(text, pattern)),
        _ => arena.null(),
    })
}

/// `{"starts_with": [text, prefix]}`
pub struct StartsWithOperator;

impl CustomOperator for StartsWithOperator {
    fn evaluate<'a>(
        &self,
        args: &[&'a DataValue<'a>],
        _context: &mut EvalContext<'_, 'a>,
        arena: &'a Bump,
    ) -> datalogic_rs::Result<&'a DataValue<'a>> {
        string_op(args, arena, |t, p| t.starts_with(p))
    }

    fn info(&self) -> CustomOperatorInfo {
        CustomOperatorInfo::pure()
    }
}

/// `{"ends_with": [text, suffix]}`
pub struct EndsWithOperator;

impl CustomOperator for EndsWithOperator {
    fn evaluate<'a>(
        &self,
        args: &[&'a DataValue<'a>],
        _context: &mut EvalContext<'_, 'a>,
        arena: &'a Bump,
    ) -> datalogic_rs::Result<&'a DataValue<'a>> {
        string_op(args, arena, |t, s| t.ends_with(s))
    }

    fn info(&self) -> CustomOperatorInfo {
        CustomOperatorInfo::pure()
    }
}

#[cfg(test)]
mod tests {
    use crate::operators::create_evaluator;
    use serde_json::{json, Value};

    fn eval(rule: Value, data: Value) -> Value {
        create_evaluator()
            .evaluate_json(&rule.to_string(), &data.to_string())
            .unwrap()
    }

    #[test]
    fn matches_strings() {
        let data = json!({"id": "abcxyz"});
        assert_eq!(
            eval(json!({"starts_with": [{"var": "id"}, "abc"]}), data.clone()),
            json!(true)
        );
        assert_eq!(
            eval(json!({"ends_with": [{"var": "id"}, "xyz"]}), data.clone()),
            json!(true)
        );
        assert_eq!(
            eval(json!({"ends_with": [{"var": "id"}, "abc"]}), data),
            json!(false)
        );
    }

    #[test]
    fn non_string_arguments_are_null() {
        let data = json!({"id": "abc", "num": 123});
        assert_eq!(
            eval(json!({"starts_with": [{"var": "num"}, "1"]}), data.clone()),
            Value::Null
        );
        assert_eq!(
            eval(json!({"ends_with": [{"var": "id"}, 3]}), data.clone()),
            Value::Null
        );
        assert_eq!(
            eval(json!({"starts_with": [{"var": "missing"}, "a"]}), data),
            Value::Null
        );
    }

    #[test]
    fn wrong_argument_count_is_null() {
        assert_eq!(
            eval(json!({"starts_with": ["abc"]}), json!({})),
            Value::Null
        );
        assert_eq!(
            eval(json!({"ends_with": ["abc", "c", "c"]}), json!({})),
            Value::Null
        );
    }
}

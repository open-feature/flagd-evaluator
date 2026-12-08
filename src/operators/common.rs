//! String prefix/suffix operators.
//!
//! datalogic-rs 4 shipped `starts_with` / `ends_with` built in; in 5.x they
//! live in the `ext-string` family, which coerces non-string arguments to
//! their string form (`starts_with(123, "1")` is `true`). flagd treats a
//! non-string argument as no match, so this crate leaves `ext-string` out and
//! registers these operators with the 4.x semantics: a non-string argument
//! reads as the empty string, and fewer than two arguments is an error.

use datalogic_rs::bumpalo::Bump;
use datalogic_rs::operator::EvalContext;
use datalogic_rs::{ArenaExt, CustomOperator, CustomOperatorInfo, DataValue, Error};

fn string_op<'a>(
    args: &[&'a DataValue<'a>],
    arena: &'a Bump,
    op: impl Fn(&str, &str) -> bool,
) -> datalogic_rs::Result<&'a DataValue<'a>> {
    let [text, pattern, ..] = args else {
        return Err(Error::invalid_arguments("Invalid Arguments"));
    };
    let text = text.as_str().unwrap_or("");
    let pattern = pattern.as_str().unwrap_or("");
    Ok(arena.bool(op(text, pattern)))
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

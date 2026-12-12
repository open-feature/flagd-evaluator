"""The typed methods of both evaluators against the typed-evaluation golden
fixture (``tests/fixtures/typed-golden.jsonl``, generated from the Rust core by
``tests/typed_golden_tests.rs``; see "Typed-evaluation golden fixture" in
ARCHITECTURE.md).

Every line is ``{"flag", "type", "default", "expected"}``: the details the typed
method for ``type`` returns for ``flag`` with ``default`` and no context. An
absent ``variant`` or ``errorCode`` means None, an absent ``flagMetadata`` means
``{}``; ``errorMessage`` is not compared.
"""

import json
import math

import pytest

from golden import ROOT

_HEADER, *_LINES = (ROOT / "tests" / "fixtures" / "typed-golden.jsonl").read_text().splitlines()
HEADER = json.loads(_HEADER)
CASES = [json.loads(line) for line in _LINES]
METHODS = {
    "boolean": "evaluate_boolean",
    "string": "evaluate_string",
    "integer": "evaluate_integer",
    "float": "evaluate_float",
    "object": "evaluate_object",
}


def _same_json(got, want) -> bool:
    """Deep equality, numbers compared numerically (1 equals 1.0), but a bool
    is never a number."""
    if isinstance(want, bool) or isinstance(got, bool):
        return type(got) is type(want) and got == want
    if isinstance(want, (int, float)):
        return isinstance(got, (int, float)) and got == want
    if isinstance(want, dict):
        return (
            isinstance(got, dict)
            and got.keys() == want.keys()
            and all(_same_json(got[k], want[k]) for k in want)
        )
    if isinstance(want, list):
        return (
            isinstance(got, list)
            and len(got) == len(want)
            and all(_same_json(g, w) for g, w in zip(got, want))
        )
    return type(got) is type(want) and got == want


def _same_value(kind: str, got, want) -> bool:
    if kind == "integer":
        # The exact integer and the int type: bool is an int in Python.
        return type(got) is int and type(want) is int and got == want
    if kind == "float":
        return type(got) is float and isinstance(want, (int, float)) and (
            got == float(want) or (math.isnan(got) and math.isnan(want))
        )
    return _same_json(got, want)


@pytest.fixture
def typed_evaluator(make_evaluator):
    # Permissive: the array variant is not valid flagd schema.
    evaluator = make_evaluator(permissive=True)
    result = evaluator.update_state((ROOT / HEADER["path"]).read_text())
    assert result["success"], result
    return evaluator


def test_fixture_covers_every_flag_and_type():
    flags = json.loads((ROOT / HEADER["path"]).read_text())["flags"]
    seen = {(case["flag"], case["type"]) for case in CASES}
    assert seen == {(flag, kind) for flag in [*flags, HEADER["missingFlag"]] for kind in METHODS}
    # The default is the header's for every line of its type.
    assert all(case["default"] == HEADER["defaults"][case["type"]] for case in CASES)


def test_matches_the_typed_golden_results(typed_evaluator):
    wrong = []
    for case in CASES:
        kind, default, expected = case["type"], case["default"], case["expected"]
        details = getattr(typed_evaluator, METHODS[kind])(case["flag"], {}, default)
        want_value = expected["value"]
        if want_value == default and expected.get("errorCode") is not None:
            # On an error the caller's own default comes back.
            value_ok = _same_json(details["value"], default)
        else:
            value_ok = _same_value(kind, details["value"], want_value)
        mismatched = [
            field
            for field, ok in (
                ("value", value_ok),
                ("variant", details["variant"] == expected.get("variant")),
                ("reason", details["reason"] == expected["reason"]),
                ("errorCode", details["errorCode"] == expected.get("errorCode")),
                ("flagMetadata", _same_json(details["flagMetadata"], expected.get("flagMetadata", {}))),
                ("errorMessage", (details["errorMessage"] is None) == (details["errorCode"] is None)),
            )
            if not ok
        ]
        if mismatched:
            wrong.append((case["flag"], kind, mismatched, details, expected))
    assert not wrong, (len(wrong), wrong[:5])


@pytest.mark.parametrize(
    "broken",
    [
        pytest.param(lambda d: d.update(value=float(d["value"])) if type(d["value"]) is int else None, id="int-as-float"),
        pytest.param(lambda d: d.update(value=1) if d["value"] is True else None, id="true-as-int"),
        pytest.param(lambda d: d.update(flagMetadata={}), id="drops-metadata"),
        pytest.param(lambda d: d.update(variant=None), id="drops-variant"),
        pytest.param(lambda d: d.update(errorCode=None) if d["errorCode"] else None, id="drops-error"),
        pytest.param(lambda d: d.update(reason="STATIC" if d["reason"] != "STATIC" else "DEFAULT"), id="wrong-reason"),
    ],
)
def test_comparison_catches_a_wrong_result(typed_evaluator, broken):
    """The runner fails for wrong details, so it cannot pass vacuously."""

    class Broken:
        def __getattr__(self, name):
            method = getattr(typed_evaluator, name)

            def wrapped(*args):
                details = method(*args)
                broken(details)
                return details

            return wrapped

    with pytest.raises(AssertionError):
        test_matches_the_typed_golden_results(Broken())

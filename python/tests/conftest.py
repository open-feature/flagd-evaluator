"""Fixtures that run a test against both Python evaluators: the native PyO3
binding (``FlagEvaluator``) and the WASM wrapper (``WasmFlagEvaluator``).

They share one API, so a test written with ``make_evaluator`` runs twice. An
evaluator that isn't available is skipped: the native binding needs
``maturin develop``, the WASM wrapper needs ``flagd_evaluator.wasm`` in
``flagd_evaluator_wasm/``. Set ``FLAGD_REQUIRE_NATIVE`` / ``FLAGD_REQUIRE_WASM``
to fail instead of skip.
"""

import os
from pathlib import Path

import pytest

WASM = Path(__file__).resolve().parents[1] / "flagd_evaluator_wasm" / "flagd_evaluator.wasm"


def unavailable(name: str, reason: str):
    """Skip the test, or fail it when ``FLAGD_REQUIRE_<NAME>`` is set: the CI
    job that builds the evaluator sets it, so a broken build or a missing
    artifact cannot turn the tests into skips."""
    if os.environ.get(f"FLAGD_REQUIRE_{name.upper()}"):
        pytest.fail(f"the {name} evaluator is required here but unavailable: {reason}")
    pytest.skip(f"{name} evaluator unavailable: {reason}")


def native_class():
    try:
        from flagd_evaluator import FlagEvaluator
    except ImportError as e:
        unavailable("native", str(e))
    return FlagEvaluator


def wasm_class():
    try:
        import wasmtime  # noqa: F401
    except ImportError as e:
        unavailable("wasm", str(e))
    if not WASM.exists():
        unavailable("wasm", f"{WASM} is not built")
    from flagd_evaluator_wasm import WasmFlagEvaluator

    return WasmFlagEvaluator


@pytest.fixture(params=[native_class, wasm_class], ids=["native", "wasm"])
def make_evaluator(request):
    """Factory ``make_evaluator(**kwargs)`` of the evaluator under test; the
    evaluators it made are closed after the test."""
    cls = request.param()
    made = []

    def make(**kwargs):
        evaluator = cls(**kwargs)
        made.append(evaluator)
        return evaluator

    yield make
    for evaluator in made:
        close = getattr(evaluator, "close", None)
        if close:
            close()

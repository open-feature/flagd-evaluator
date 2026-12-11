"""Fixtures that run a test against both Python evaluators: the native PyO3
binding (``FlagEvaluator``) and the WASM wrapper (``WasmFlagEvaluator``).

They share one API, so a test written with ``make_evaluator`` runs twice. An
evaluator that isn't available is skipped: the native binding needs
``maturin develop``, the WASM wrapper needs ``flagd_evaluator.wasm`` in
``flagd_evaluator_wasm/``.
"""

from pathlib import Path

import pytest

WASM = Path(__file__).resolve().parents[1] / "flagd_evaluator_wasm" / "flagd_evaluator.wasm"


def native_class():
    return pytest.importorskip("flagd_evaluator").FlagEvaluator


def wasm_class():
    pytest.importorskip("wasmtime")
    if not WASM.exists():
        pytest.skip(f"{WASM} is not built")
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

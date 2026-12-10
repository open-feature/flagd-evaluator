"""Shared setup for the unified cross-language comparison benchmark.

Implements benchmarks/shared/SPEC.md for Python. Every implementation is driven
through the API a flagd provider would use:

- ``evaluator``      -- this repo's PyO3 bindings, ``FlagEvaluator.evaluate()``
                        (full result: value/variant/reason; pre-evaluated cache,
                        context-key filtering and index evaluation happen inside).
- ``evaluator-wasm`` -- python/flagd_evaluator_wasm (wasmtime-py driving the shared
                        WASM module), ``WasmFlagEvaluator.evaluate()``. Informative
                        extra column; not the shipped Python approach.
- ``flagd-core``     -- PyPI ``openfeature-flagd-core``, ``FlagdCore`` used exactly as
                        the flagd provider's InProcessResolver uses it:
                        ``set_flags_and_get_changed_keys(json_str)`` and
                        ``resolve_<type>_value(key, default, EvaluationContext)``.
"""

from __future__ import annotations

import json
import os
import platform
import sys
from dataclasses import dataclass
from importlib import metadata
from pathlib import Path
from typing import Any, Callable

REPO_ROOT = Path(__file__).resolve().parents[3]
FLAGS_PATH = REPO_ROOT / "benchmarks" / "shared" / "flags.json"

IMPLS = ("evaluator", "evaluator-wasm", "flagd-core")

# ---------------------------------------------------------------------------
# Contexts (SPEC "Contexts")
# ---------------------------------------------------------------------------

API_ATTRS: dict[str, Any] = {"environment": "production", "service": "checkout"}

SMALL_ATTRS: dict[str, Any] = {
    "tier": "premium",
    "role": "admin",
    "region": "us-east",
    "score": 85,
}


def _large_extra() -> dict[str, Any]:
    extra: dict[str, Any] = {}
    for i in range(100):
        m = i % 4
        if m == 0:
            extra[f"attr_{i}"] = f"value-{i}"
        elif m == 1:
            extra[f"attr_{i}"] = i * 7
        elif m == 2:
            extra[f"attr_{i}"] = i % 2 == 0
        else:
            extra[f"attr_{i}"] = i * 1.5
    return extra


# name -> (targetingKey or None, attributes without targetingKey)
CONTEXTS: dict[str, tuple[str | None, dict[str, Any]]] = {
    "EMPTY": (None, dict(API_ATTRS)),
    "SMALL": ("user-123", {**API_ATTRS, **SMALL_ATTRS}),
    "LARGE": ("user-123", {**API_ATTRS, **SMALL_ATTRS, **_large_extra()}),
    "SMALL_SEMVER": ("user-123", {**API_ATTRS, **SMALL_ATTRS, "appVersion": "2.4.1"}),
}

# ---------------------------------------------------------------------------
# Scenarios (SPEC "Scenarios")
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class Scenario:
    id: str
    flag: str
    context: str
    flag_type: str  # "boolean" | "string"
    expected: Callable[[Any], bool]
    expected_desc: str
    threads: int = 1


SCENARIOS: dict[str, Scenario] = {
    s.id: s
    for s in (
        Scenario("U1", "simple-bool", "EMPTY", "boolean", lambda v: v is True, "true"),
        Scenario(
            "U2", "targeted-access", "SMALL", "boolean", lambda v: v is True, "true"
        ),
        Scenario(
            "U3", "targeted-access", "LARGE", "boolean", lambda v: v is True, "true"
        ),
        Scenario(
            "U4",
            "ab-test",
            "SMALL",
            "string",
            lambda v: v in ("control", "treatment"),
            "control|treatment",
        ),
        Scenario(
            "U5", "semver-gate", "SMALL_SEMVER", "boolean", lambda v: v is True, "true"
        ),
        Scenario(
            "U6", "targeted-access", "SMALL", "boolean", lambda v: v is True, "true", 4
        ),
        Scenario(
            "U7", "targeted-access", "LARGE", "boolean", lambda v: v is True, "true", 16
        ),
    )
}
SINGLE_THREAD_IDS = ("U1", "U2", "U3", "U4", "U5")
THREADED_IDS = ("U6", "U7")

# ---------------------------------------------------------------------------
# Flag configs
# ---------------------------------------------------------------------------


def load_flags_json() -> str:
    return FLAGS_PATH.read_text()


def generate_flags_json(n: int) -> str:
    """SPEC generator: flag-<i>; even i = simple-bool copy, odd i = targeted-access copy."""
    base = json.loads(load_flags_json())["flags"]
    flags = {
        f"flag-{i}": base["simple-bool"] if i % 2 == 0 else base["targeted-access"]
        for i in range(n)
    }
    return json.dumps({"flags": flags})


# ---------------------------------------------------------------------------
# Implementation adapters
# ---------------------------------------------------------------------------


class Impl:
    """Uniform handle over one implementation.

    ``new()`` creates an empty instance, ``load(inst, payload)`` loads state,
    ``payload(json_str)`` converts a JSON config into the input type the impl's
    update API takes (done in setup, outside timing), ``context(name)`` builds the
    impl's natural context object, and ``call(inst, scenario)`` returns a
    zero-arg-ish ``(fn, args)`` pair so the timed loop is the raw API call.
    """

    name: str

    def new(self) -> Any: ...
    def payload(self, json_str: str) -> Any: ...
    def load(self, inst: Any, payload: Any) -> Any: ...
    def context(self, name: str) -> Any: ...
    def call(self, inst: Any, sc: Scenario, ctx: Any) -> tuple[Callable, tuple]: ...
    def value(self, result: Any) -> Any: ...
    def version(self) -> str: ...
    def gil_note(self) -> str: ...


def _evaluator_version() -> str:
    v = metadata.version("openfeature-flagd-evaluator")
    sha = os.environ.get("FLAGD_EVALUATOR_GIT_SHA")
    return f"{v}+{sha}" if sha else v


class EvaluatorImpl(Impl):
    name = "evaluator"

    def __init__(self) -> None:
        from flagd_evaluator import FlagEvaluator

        self._cls = FlagEvaluator

    def new(self):
        return self._cls()

    def payload(self, json_str):
        return json_str  # update_state takes the JSON string

    def load(self, inst, payload):
        return inst.update_state(payload)

    def context(self, name):
        tk, attrs = CONTEXTS[name]
        ctx = dict(attrs)
        if tk is not None:
            ctx["targetingKey"] = tk
        return ctx

    def call(self, inst, sc, ctx):
        return inst.evaluate, (sc.flag, ctx)

    def value(self, result):
        return result["value"]

    def version(self):
        return _evaluator_version()

    def gil_note(self):
        return (
            "GIL held for the whole call (python/src/lib.rs has no py.detach/allow_threads); "
            "threads serialize on the GIL"
        )


class EvaluatorWasmImpl(Impl):
    name = "evaluator-wasm"

    def __init__(self) -> None:
        from flagd_evaluator_wasm import WasmFlagEvaluator

        self._cls = WasmFlagEvaluator

    def new(self):
        return self._cls()

    def payload(self, json_str):
        return json.loads(json_str)  # WasmFlagEvaluator.update_state takes a dict

    def load(self, inst, payload):
        return inst.update_state(payload)

    def context(self, name):
        return EvaluatorImpl.context(self, name)  # same dict shape

    def call(self, inst, sc, ctx):
        return inst.evaluate, (sc.flag, ctx)

    def value(self, result):
        return result["value"]

    def version(self):
        return f"{_evaluator_version()} (wasmtime-py {metadata.version('wasmtime')})"

    def gil_note(self):
        return (
            "wasmtime-py calls go through ctypes (GIL dropped inside the wasm call) but "
            "the wrapper serializes every call on a threading.Lock, so no parallelism"
        )


class FlagdCoreImpl(Impl):
    name = "flagd-core"

    def __init__(self) -> None:
        from openfeature.contrib.tools.flagd.core import FlagdCore
        from openfeature.evaluation_context import EvaluationContext

        self._cls = FlagdCore
        self._ctx_cls = EvaluationContext

    def new(self):
        return self._cls()

    def payload(self, json_str):
        return json_str  # InProcessResolver passes a JSON string

    def load(self, inst, payload):
        return inst.set_flags_and_get_changed_keys(payload)

    def context(self, name):
        tk, attrs = CONTEXTS[name]
        # The SDK merges API/client/invocation contexts into one EvaluationContext
        # before calling the provider; build that merged object once.
        return self._ctx_cls(targeting_key=tk, attributes=dict(attrs))

    def call(self, inst, sc, ctx):
        if sc.flag_type == "boolean":
            return inst.resolve_boolean_value, (sc.flag, False, ctx)
        return inst.resolve_string_value, (sc.flag, "", ctx)

    def value(self, result):
        return result.value

    def version(self):
        return metadata.version("openfeature-flagd-core")

    def gil_note(self):
        return (
            "pure Python (panzi-json-logic) and every resolve holds FlagdCore's RLock; "
            "GIL-bound, no parallelism"
        )


IMPL_CLASSES: dict[str, type[Impl]] = {
    "evaluator": EvaluatorImpl,
    "evaluator-wasm": EvaluatorWasmImpl,
    "flagd-core": FlagdCoreImpl,
}


def make_impl(name: str) -> Impl:
    return IMPL_CLASSES[name]()


def check_load(impl: Impl, result: Any) -> None:
    """Fail loudly if a load was rejected (the evaluators report errors in-band)."""
    if isinstance(result, dict) and result.get("success") is False:
        raise AssertionError(
            f"{impl.name}: update_state rejected config: {result.get('error')}"
        )


def loaded(impl: Impl, json_str: str | None = None) -> Any:
    inst = impl.new()
    check_load(impl, impl.load(inst, impl.payload(json_str or load_flags_json())))
    return inst


def prepare(impl: Impl, inst: Any, sc: Scenario) -> tuple[Callable, tuple]:
    """Build context + bound call for a scenario and assert the expected value once."""
    ctx = impl.context(sc.context)
    fn, args = impl.call(inst, sc, ctx)
    val = impl.value(fn(*args))
    if not sc.expected(val):
        raise AssertionError(
            f"{impl.name} {sc.id} ({sc.flag}/{sc.context}): got {val!r}, "
            f"expected {sc.expected_desc}"
        )
    return fn, args


def runtime_info() -> tuple[str, str]:
    ver = platform.python_version()
    if hasattr(sys, "_is_gil_enabled") and not sys._is_gil_enabled():
        ver += " (free-threaded)"
    return platform.python_implementation(), ver

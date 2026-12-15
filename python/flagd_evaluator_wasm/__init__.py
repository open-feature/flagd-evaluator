"""Python WASM-based flag evaluator using wasmtime.

Mirrors the Go (wazero) and Java (Endive) implementations: filter context
on the host side, serialize only needed keys as JSON, call into the shared
flagd-evaluator WASM binary.
"""

import hashlib
import json
import logging
import math
import os
import struct
import time
import threading
import weakref
from pathlib import Path

import wasmtime

__all__ = ["WasmFlagEvaluator"]

_WASM_PATH = Path(__file__).parent / "flagd_evaluator.wasm"
# The schema validation module (#348): Strict validates in it before a load,
# Permissive in the background; Off never compiles it.
_VALIDATOR_PATH = Path(__file__).parent / "flagd_validator.wasm"

# Pre-allocated context buffer size (same as Go/Java)
_MAX_CONTEXT_SIZE = 1024 * 1024  # 1 MB


def _unpack_ptr_len(packed: int) -> tuple:
    """Unpack a u64 into (ptr_u32, len_u32)."""
    ptr = (packed >> 32) & 0xFFFFFFFF
    length = packed & 0xFFFFFFFF
    return ptr, length


# ---------------------------------------------------------------------------
# Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md)
#
# evaluate_by_index_bin returns one non-negative i32 instead of a JSON result;
# the host rebuilds the result from it and the variant table built from the
# flag entries load_flags returns.
# ---------------------------------------------------------------------------

# Bits 0-23: the variant index; 0xFFFFFF means "no variant" (value None).
_VARIANT_MASK = 0xFFFFFF
_NO_VARIANT = 0xFFFFFF
# Bits 24-26: the reason; bits 27-29: the error code.
_REASON_SHIFT = 24
_ERROR_SHIFT = 27
_FIELD_MASK = 0x7
# Bit 30: the result has a message (binary_result_message): the error
# message with an error code, else the extras of a `resolve` result.
_HAS_MESSAGE = 1 << 30

# Reason codes 0-5; 6 is unassigned, 7 is not a reason (CACHE_MISS).
_REASONS = (
    "STATIC",
    "DEFAULT",
    "TARGETING_MATCH",
    "DISABLED",
    "ERROR",
    "FALLBACK",
    None,
    None,
)
# Error codes 1-5; 0 is "no error", 6-7 are unassigned.
_ERROR_CODES = (None, "FLAG_NOT_FOUND", "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL", "INVALID_CONTEXT", None, None)
# Reasons whose results carry the flag's table metadata.
_METADATA_REASONS = frozenset(("STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "FALLBACK"))


def _public_reason(reason: str) -> str:
    """The reason the wrapper reports for one of the core's own reasons: the
    core's FALLBACK (no variant, no value: the caller's default applies) is
    reported as DEFAULT, the reason flagd providers report. A `resolve`
    rule's reason never goes through this: it is passed through as is."""
    return "DEFAULT" if reason == "FALLBACK" else reason


def _report_fallback_as_default(result: dict) -> dict:
    """:func:`_public_reason` applied to a core result (preEvaluated results
    of static and disabled flags, which never carry a rule's reason)."""
    result["reason"] = _public_reason(result["reason"])
    return result


def _fresh_cached_result(cached: dict) -> dict:
    """A copy of a pre-evaluated result that the caller may mutate: a shallow
    copy, with a dict or list value and the metadata copied as well."""
    result = cached.copy()
    value = result.get("value")
    if isinstance(value, (dict, list)):
        result["value"] = _clone_json(value)
    metadata = result.get("flagMetadata")
    if metadata is not None:
        result["flagMetadata"] = _clone_json(metadata)
    return result


def _clone_json(value):
    """Deep copy of a JSON value (dicts, lists and immutable scalars only).

    Several times faster than copy.deepcopy, which has to handle cycles and
    arbitrary objects.
    """
    if isinstance(value, dict):
        return {k: _clone_json(v) for k, v in value.items()}
    if isinstance(value, list):
        return [_clone_json(v) for v in value]
    return value


class _BinaryFlag:
    """One flag's entry of the variant table, ready to build results.

    Dict and list values (and the metadata) are copied per result, as the JSON
    path hands out a fresh object per evaluation: callers may mutate results
    without corrupting the table.
    """

    __slots__ = ("names", "values", "copy", "metadata")

    def __init__(self, entry: dict):
        variants = entry["variants"]
        self.names = [name for name, _ in variants]
        self.values = [value for _, value in variants]
        self.copy = [isinstance(value, (dict, list)) for value in self.values]
        self.metadata = entry.get("flagMetadata")


def _decode_binary_result(code: int, flag: _BinaryFlag, read_message):
    """Rebuild the result a code stands for, with the reason the wrapper
    reports (see :func:`_public_reason`).

    ``read_message`` is called only when the code has a message. Without an
    error code, the message is the extras of a `resolve` result: its reason
    replaces the reported one as is, its metadata is merged over a copy of
    the table's. Returns None for a code that doesn't fit the layout or the
    table, or extras that aren't the documented JSON.
    """
    if code < 0:
        return None
    reason = _REASONS[(code >> _REASON_SHIFT) & _FIELD_MASK]
    if reason is None:
        return None
    error_bits = (code >> _ERROR_SHIFT) & _FIELD_MASK
    error_code = _ERROR_CODES[error_bits]
    if error_bits and error_code is None:
        return None
    index = code & _VARIANT_MASK

    # Keys in the order of the JSON result.
    if index == _NO_VARIANT:
        result = {"value": None, "reason": reason}
    else:
        if index >= len(flag.names):
            return None
        value = flag.values[index]
        if flag.copy[index]:
            value = _clone_json(value)
        result = {"value": value, "variant": flag.names[index], "reason": reason}
    if error_code is not None:
        result["errorCode"] = error_code
    if code & _HAS_MESSAGE and error_code is not None:
        result["errorMessage"] = read_message()
    if flag.metadata is not None and reason in _METADATA_REASONS:
        result["flagMetadata"] = _clone_json(flag.metadata)
    result["reason"] = _public_reason(reason)
    if code & _HAS_MESSAGE and error_code is None:
        try:
            extras = json.loads(read_message())
        except ValueError:
            return None
        if not isinstance(extras, dict):
            return None
        rule_reason = extras.get("reason")
        if rule_reason is not None:
            result["reason"] = rule_reason
        rule_metadata = extras.get("metadata")
        if rule_metadata is not None:
            metadata = result.setdefault("flagMetadata", {})
            metadata.update(rule_metadata)
    return result


# The exclusive bounds of the i64 range (the integer type of the typed methods).
_I64_MIN = -(2**63)
_I64_END = 2**63

_JSON_TYPE_NAMES = {bool: "boolean", int: "integer", float: "float", str: "string", list: "array", dict: "object"}


def _lossless_int(value):
    """An int from a JSON number with an integral value in the i64 range
    (``2.0`` is ``2``), else None: ``1.5``, out-of-range values and booleans
    (``bool`` is an ``int`` in Python) are not integers here."""
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value if _I64_MIN <= value < _I64_END else None
    if isinstance(value, float) and value.is_integer() and _I64_MIN <= value < _I64_END:
        return int(value)
    return None


def _coerce(value, expected: str):
    """``(True, converted)`` when ``value`` is accepted as ``expected``, else
    ``(False, None)`` (see "Coercion rule" in ARCHITECTURE.md)."""
    if expected == "boolean":
        return isinstance(value, bool), value
    if expected == "string":
        return isinstance(value, str), value
    if expected == "integer":
        converted = _lossless_int(value)
        return converted is not None, converted
    if expected == "float":
        if isinstance(value, (int, float)) and not isinstance(value, bool):
            return True, float(value)
        return False, None
    # object: the result's value is already the caller's own copy.
    return isinstance(value, dict), value


def _typed_details(result: dict, expected: str, default_value) -> dict:
    """The details of a typed method, built from an ``evaluate`` result: all of
    ``value``, ``variant``, ``reason``, ``errorCode``, ``errorMessage`` and
    ``flagMetadata`` (``{}`` when there is none). The caller's default is the
    value on an error, when there is no value, and on a TYPE_MISMATCH, which
    keeps the flag's metadata."""
    details = {
        "value": default_value,
        "variant": None,
        "reason": result["reason"],
        "errorCode": result.get("errorCode"),
        "errorMessage": result.get("errorMessage") if result.get("errorCode") else None,
        "flagMetadata": result.get("flagMetadata") or {},
    }
    value = result.get("value")
    if details["errorCode"] is not None or value is None:
        return details
    accepted, converted = _coerce(value, expected)
    if accepted:
        details["value"] = converted
        details["variant"] = result.get("variant")
        return details
    if expected == "integer" and isinstance(value, (int, float)) and not isinstance(value, bool):
        got = f"{value} (not an integer in the i64 range)"
    else:
        got = _JSON_TYPE_NAMES.get(type(value), type(value).__name__)
    details["reason"] = "ERROR"
    details["errorCode"] = "TYPE_MISMATCH"
    details["errorMessage"] = f"Flag value has incorrect type. Expected {expected}, got {got}"
    return details


# The deepest a context container may nest, counting the context itself as
# depth 1, so a value directly in it is at depth 2 (the core's MAX_JSON_DEPTH,
# counted like the core and the native binding).
_MAX_CONTEXT_DEPTH = 128
_U64_END = 2**64


def _check_context_value(value, depth: int) -> None:
    """The context rule both Python evaluators apply (see the native
    ``context_to_json``): containers are dict, list and tuple only, with str
    keys, nesting at most ``_MAX_CONTEXT_DEPTH`` deep (a cycle hits the
    limit); ints are in ``[-2^63, 2^64)``. ``json.dumps`` checks the rest:
    other types raise TypeError, NaN and Infinity ValueError. Raises
    ValueError or TypeError when the value breaks the rule."""
    if value is None or isinstance(value, (bool, str, float)):
        return
    if isinstance(value, int):
        if not _I64_MIN <= value < _U64_END:
            raise ValueError("an integer outside [-2^63, 2^64)")
        return
    if not isinstance(value, (dict, list, tuple)):
        raise TypeError(f"unsupported type {type(value).__name__}")
    if depth > _MAX_CONTEXT_DEPTH:
        raise ValueError(f"nesting deeper than {_MAX_CONTEXT_DEPTH} levels (or a cycle)")
    if isinstance(value, dict):
        for key, item in value.items():
            if not isinstance(key, str):
                raise TypeError("a dict key that is not a str")
            _check_context_value(item, depth + 1)
    else:
        for item in value:
            _check_context_value(item, depth + 1)


def _invalid_context(message: str) -> dict:
    return {"value": None, "reason": "ERROR", "errorCode": "INVALID_CONTEXT", "errorMessage": message}


def _trap_message(error: Exception) -> str:
    """The cause of a trap: the last line of wasmtime's message, without the backtrace."""
    lines = [line.strip() for line in str(error).splitlines() if line.strip()]
    return lines[-1] if lines else type(error).__name__


# A call into the module that traps raises one of these. The instance's memory
# may then be mid-operation (the core's evaluator stays borrowed, so every
# later call on that instance traps too): it is never used again.
_TRAPS = (wasmtime.Trap, wasmtime.WasmtimeError)


# The fewest plan keys for which the context is ever walked instead of the
# plan (#343): under it, the plan walk costs well under a microsecond.
_MIN_WALK_PLAN = 32
# Walk the context when it has at most 1/_CONTEXT_WALK_FACTOR of the plan's
# keys: each context key costs a set lookup like each plan key, plus a sort
# of the keys found (see benchmarks/context_walk.py).
_CONTEXT_WALK_FACTOR = 4


class _ContextPlan:
    """A flag's required context keys, sorted (the module's order), without
    the evaluator's own ``$flagd`` (a user key like ``$flagdUser`` is sent).
    ``keys`` is the order they are sent in. Plans of at least
    ``_MIN_WALK_PLAN`` keys also keep ``keyset``, the same keys for lookups:
    a context much smaller than the plan is walked instead of the plan
    (#343), and the keys found, sorted, are in plan order. Smaller plans
    keep only the tuple (``keyset`` is None)."""

    __slots__ = ("keys", "keyset", "walk_below")

    def __init__(self, required_keys):
        self.keys = tuple(
            sorted(
                {
                    key
                    for key in required_keys
                    if key != "$flagd" and not key.startswith("$flagd.")
                }
            )
        )
        n = len(self.keys)
        walkable = n >= _MIN_WALK_PLAN
        self.keyset = frozenset(self.keys) if walkable else None
        # The largest context walked instead of the plan, plus one.
        self.walk_below = n // _CONTEXT_WALK_FACTOR + 1 if walkable else 0

    def __contains__(self, key):
        # A small plan's tuple scan is at most _MIN_WALK_PLAN - 1 compares.
        return key in (self.keyset if self.keyset is not None else self.keys)

    def __iter__(self):
        return iter(self.keys)

    def __len__(self):
        return len(self.keys)

    def __eq__(self, other):
        if isinstance(other, _ContextPlan):
            return self.keys == other.keys
        if isinstance(other, (set, frozenset)):
            return set(self.keys) == other
        return NotImplemented

    __hash__ = None

    def __repr__(self):
        return f"_ContextPlan({list(self.keys)!r})"


class _BatchAllocError(wasmtime.WasmtimeError):
    """The module could not allocate the batch ids buffer (handled like a trap)."""


class _ModuleInstance:
    """One instance of a module, in its own store, with the exports the
    wrapper calls and a view over its linear memory. Subclasses name the
    module's file (``_path``) and the exports they bind (``_exports``)."""

    __slots__ = ("store", "instance", "memory", "alloc", "dealloc", "view", "_mem_len")
    _exports: tuple = ("memory", "alloc", "dealloc")

    @classmethod
    def _path(cls) -> Path:
        raise NotImplementedError

    def __init__(self, engine: wasmtime.Engine, module: wasmtime.Module):
        self.store = wasmtime.Store(engine)
        self.instance = wasmtime.Instance(self.store, module, [])
        exports = self.instance.exports(self.store)
        try:
            for name in self._exports:
                setattr(self, name, exports[name])
        except KeyError as e:
            path = self._path()
            raise RuntimeError(
                f"WASM module {path} lacks the export {e}: "
                f"use the {path.name} of this package version"
            ) from None
        # Cached view over linear memory; refreshed after export calls that
        # may grow memory (see refresh_view).
        self._mem_len = -1
        self.view = memoryview(b"")
        self.refresh_view()

    def refresh_view(self) -> int:
        """Re-create the memory view if linear memory has grown; returns the
        memory size in bytes.

        Must be called after every export call that can grow memory (alloc,
        load_flags_since, evaluate_*, validate_*) before the view is used again.
        Memory never shrinks, so an unchanged size means the view is still
        valid.
        """
        size = self.memory.data_len(self.store)
        if size != self._mem_len:
            self.view = memoryview(self.memory.get_buffer_ptr(self.store, size)).cast("B")
            self._mem_len = size
        return size

    def write(self, data: bytes) -> tuple:
        """Allocate memory and write data. Returns (ptr, len). Caller must dealloc."""
        data_len = len(data)
        ptr = self.alloc(self.store, data_len)
        self.refresh_view()
        self.view[ptr : ptr + data_len] = data
        return ptr, data_len

    def take_text(self, packed: int) -> str:
        """Decode a packed (ptr, len) UTF-8 result straight from memory, then
        free it."""
        self.refresh_view()
        ptr, length = _unpack_ptr_len(packed)
        try:
            return str(self.view[ptr : ptr + length], "utf-8")
        finally:
            self.dealloc(self.store, ptr, length)

    def take_result(self, packed: int):
        """Decode and parse a packed (ptr, len) JSON result, then free it."""
        return json.loads(self.take_text(packed))

    def snapshot(self) -> bytes:
        """A copy of the whole linear memory. Taken only while no call runs.

        Both modules import nothing and their only mutable global,
        ``__stack_pointer``, is back at its initial value whenever no call
        runs, so the memory is the instance's whole state.
        """
        self.refresh_view()
        return bytes(self.view)

    def restore(self, snapshot: bytes) -> None:
        """Bring a fresh instance to a snapshot: grow its memory to the
        snapshot's page count and write the snapshot's bytes into it."""
        pages = len(snapshot) // _PAGE_SIZE
        current = self.memory.size(self.store)
        if pages > current:
            self.memory.grow(self.store, pages - current)
        self.refresh_view()
        self.view[: len(snapshot)] = snapshot


class _Instance(_ModuleInstance):
    """An instance of the evaluator module (flagd_evaluator.wasm)."""

    __slots__ = (
        "load_flags_since",
        "load_flags_since_possible",
        "take_load_tokens",
        "take_load_reduced",
        "evaluate_by_index_bin",
        "evaluate_by_index_batch_bin",
        "binary_result_message",
        "batch_ptr",
        "batch_cap",
    )
    _exports = _ModuleInstance._exports + (
        "load_flags_since",
        "load_flags_since_possible",
        "take_load_tokens",
        "take_load_reduced",
        # Binary evaluation result (see ARCHITECTURE.md)
        "evaluate_by_index_bin",
        "evaluate_by_index_batch_bin",
        "binary_result_message",
    )

    @classmethod
    def _path(cls) -> Path:
        return _WASM_PATH

    def __init__(self, engine: wasmtime.Engine, module: wasmtime.Module):
        # The batch ids buffer, allocated on first use and grown on demand.
        self.batch_ptr = 0
        self.batch_cap = 0
        super().__init__(engine, module)

    def write_batch_ids(self, ids: bytes) -> int:
        """Write a batch's ids into the batch buffer, allocating or growing it
        (geometrically) first when it is too small; returns its pointer."""
        if len(ids) > self.batch_cap:
            size = max(len(ids), 2 * self.batch_cap, 1024)
            if self.batch_cap:
                self.dealloc(self.store, self.batch_ptr, self.batch_cap)
                self.batch_ptr = self.batch_cap = 0
            ptr = self.alloc(self.store, size)
            if ptr == 0:
                raise _BatchAllocError(f"alloc of {size} bytes failed")
            self.batch_ptr = ptr
            self.batch_cap = size
            self.refresh_view()
        self.view[self.batch_ptr : self.batch_ptr + len(ids)] = ids
        return self.batch_ptr

    def read_binary_message(self) -> str:
        """The error message of the last binary result. The buffer is
        module-owned: no dealloc."""
        ptr, length = _unpack_ptr_len(self.binary_result_message(self.store))
        self.refresh_view()
        return str(self.view[ptr : ptr + length], "utf-8")

    def load(self, config_bytes: bytes, known: bytes = b""):
        """Call load_flags_since with a configuration and the reuse token
        records of the flags this instance holds (none: a whole load, as
        load_flags); returns the parsed response (a rejection, or one entry
        per flag in index order, see update_state), the token records of
        the response's flags (24 bytes each; empty when there are none) and,
        after an incremental load, the configuration it loaded (the changed
        and new flags with every non-flag top-level member; empty otherwise,
        #362).

        The records and the loaded configuration come apart from the
        response; they are taken (and freed in the instance) here, in every
        validation mode, before the instance is snapshotted."""
        config_ptr, config_len = self.write(config_bytes)
        known_ptr = known_len = 0
        if known:
            known_ptr, known_len = self.write(known)
        try:
            packed = self.load_flags_since(self.store, config_ptr, config_len, known_ptr, known_len)
        finally:
            if known_len:
                self.dealloc(self.store, known_ptr, known_len)
            self.dealloc(self.store, config_ptr, config_len)
        result = self.take_result(packed)
        records = reduced = b""
        if isinstance(result, dict) and result.get("success"):
            records = self._take_bytes(self.take_load_tokens(self.store))
            reduced = self._take_bytes(self.take_load_reduced(self.store))
        return result, records, reduced

    def _take_bytes(self, packed: int) -> bytes:
        """The bytes at a packed ptr/len the caller owns, freed here (none
        when the length is 0)."""
        ptr, length = _unpack_ptr_len(packed)
        if not length:
            return b""
        self.refresh_view()
        data = bytes(self.view[ptr : ptr + length])
        self.dealloc(self.store, ptr, length)
        return data

    def load_possible(self, config_bytes: bytes, known: bytes) -> bool:
        """Whether load_flags_since with ``known``, in an instance holding
        their flags, would load rather than refuse at once (#330)."""
        config_ptr, config_len = self.write(config_bytes)
        try:
            known_ptr, known_len = self.write(known)
            try:
                return self.load_flags_since_possible(self.store, config_ptr, config_len, known_ptr, known_len) == 1
            finally:
                self.dealloc(self.store, known_ptr, known_len)
        finally:
            self.dealloc(self.store, config_ptr, config_len)


class _ValidatorInstance(_ModuleInstance):
    """An instance of the validation module (flagd_validator.wasm)."""

    __slots__ = ("validate_flags",)
    _exports = _ModuleInstance._exports + ("validate_flags",)

    @classmethod
    def _path(cls) -> Path:
        return _VALIDATOR_PATH

    def validate(self, config_bytes: bytes) -> str:
        """Call validate_flags with a configuration. The result is the JSON
        text the module returns: ``{"valid": bool, "errors": [{"path",
        "message"}]}``."""
        config_ptr, config_len = self.write(config_bytes)
        try:
            packed = self.validate_flags(self.store, config_ptr, config_len)
        finally:
            self.dealloc(self.store, config_ptr, config_len)
        return self.take_text(packed)


def _check_no_imports(module: wasmtime.Module, path: Path) -> None:
    """Refuse a module that imports anything ($flagd.timestamp is an export
    argument; the validator needs no host)."""
    for imp in module.imports:
        raise RuntimeError(
            f"WASM module {path} imports {imp.module}::{imp.name}: "
            f"use the {path.name} of this package version"
        )


class _Validator:
    """The compiled validation module and a snapshot of an instance that has
    validated an empty configuration, so the flag schema is compiled in its
    memory. Each validation runs in a throwaway instance spawned from the
    snapshot, so validations on several threads never share a store.
    Immutable once built."""

    __slots__ = ("_engine", "_module", "_snapshot")

    def __init__(self, engine: wasmtime.Engine):
        """Compile flagd_validator.wasm on ``engine`` and warm it up. Raises
        RuntimeError (naming the file) for a module with imports or without
        an export the wrapper calls."""
        self._engine = engine
        self._module = wasmtime.Module.from_file(engine, str(_VALIDATOR_PATH))
        _check_no_imports(self._module, _VALIDATOR_PATH)
        inst = _ValidatorInstance(engine, self._module)
        warm_up = json.loads(inst.validate(b'{"flags":{}}'))
        if not isinstance(warm_up, dict) or not warm_up.get("valid"):
            raise RuntimeError(f"WASM module {_VALIDATOR_PATH}: validating an empty configuration failed: {warm_up}")
        self._snapshot = inst.snapshot()

    def spawn(self) -> _ValidatorInstance:
        """A fresh instance at the warm snapshot."""
        inst = _ValidatorInstance(self._engine, self._module)
        inst.restore(self._snapshot)
        return inst

    def validate(self, config_bytes: bytes) -> str:
        """The validation result of a configuration, as the module's JSON
        text (see :meth:`_ValidatorInstance.validate`)."""
        return self.spawn().validate(config_bytes)


# WASM page size in bytes.
_PAGE_SIZE = 65536

_STRICT = "strict"
_PERMISSIVE = "permissive"
_VALIDATION_MODES = (_STRICT, _PERMISSIVE, "off")

_logger = logging.getLogger("flagd_evaluator")


def _log_warnings(errors: list) -> None:
    """The default ``on_validation_warnings`` handler: one logged warning."""
    _logger.warning(
        "flag configuration is invalid (loaded in permissive mode): %s",
        "; ".join(f"{e.get('path')}: {e.get('message')}" for e in errors),
    )


class _HandlerHolder:
    """The ``on_validation_warnings`` handler, owned by the evaluator. The
    validation thread reaches it through a weak reference only, so a handler
    that refers to its evaluator does not keep the evaluator alive."""

    __slots__ = ("handler", "__weakref__")

    def __init__(self, handler):
        self.handler = handler


class _BackgroundValidator:
    """The background schema validation of Permissive mode (#341).

    One daemon thread, started on the first update, and one latest-wins
    pending slot. The thread compiles the validation module on its first job
    (off the update path; a failure is logged and retried on the next job),
    validates each job in a throwaway instance spawned from the validator's
    warm snapshot (wasmtime stores are not shared across threads), and
    reports errors only if the update is still the latest and the evaluator
    is open. It holds no reference to the evaluator, reaches the handler
    weakly, and holds no configuration while idle.
    """

    def __init__(self, engine: wasmtime.Engine, holder: _HandlerHolder):
        self._engine = engine
        # The compiled validation module, made by the thread on its first job.
        # Immutable, so a forked child keeps it.
        self._validator = None
        self._holder = weakref.ref(holder)
        self._init_state()
        self._stop = False
        _forkable.add(self)

    def _init_state(self) -> None:
        self._cond = threading.Condition()
        self._pending = None  # (seq, config bytes)
        self._latest = 0  # the seq of the latest successful update
        self._last_hash = None  # the hash of the latest submitted configuration
        self._busy = False
        self._thread = None

    def _after_fork_in_child(self) -> None:
        """The parent's thread does not exist in a forked child, and the lock
        may have been held at the fork: start afresh (never join it). A
        stopped validator stays stopped."""
        self._init_state()

    def submit(self, config_bytes: bytes) -> None:
        """Queue a successful update's configuration, replacing a pending one;
        a validation in flight becomes stale. An update identical to the
        latest one is skipped: a pending or running validation of the same
        bytes still reports."""
        digest = hashlib.sha256(config_bytes).digest()
        with self._cond:
            if self._stop or digest == self._last_hash:
                return
            self._last_hash = digest
            self._latest += 1
            self._pending = (self._latest, config_bytes)
            self._cond.notify_all()
            if self._thread is None:
                self._thread = threading.Thread(target=self._run, name="flagd-validator", daemon=True)
                self._thread.start()

    def signal_stop(self) -> None:
        """Drop the pending update and tell the thread to exit."""
        with self._cond:
            self._stop = True
            self._pending = None
            self._cond.notify_all()

    def stop(self) -> None:
        """Stop the thread and wait for it, also on a second call; from the
        thread itself (a handler that closes the evaluator) only signal."""
        self.signal_stop()
        thread = self._thread
        if thread is not None and thread is not threading.current_thread():
            thread.join()

    def wait_idle(self) -> None:
        """Wait until nothing is pending or validating (test hook)."""
        with self._cond:
            while not self._stop and (self._pending is not None or self._busy):
                self._cond.wait()

    def _run(self) -> None:
        while True:
            with self._cond:
                while not self._stop and self._pending is None:
                    self._cond.wait()
                if self._stop:
                    return
                job = self._pending
                self._pending = None
                self._busy = True
            try:
                self._validate(*job)
            except Exception:  # noqa: BLE001 - the thread must survive
                _logger.exception("background validation failed")
            finally:
                # Hold no configuration while idle.
                job = None
                with self._cond:
                    self._busy = False
                    self._cond.notify_all()

    def _validate(self, seq: int, config_bytes: bytes) -> None:
        if self._validator is None:
            self._validator = _Validator(self._engine)
        # The throwaway instance is gone before the handler runs. The bytes
        # stay referenced by _run's job until its finally.
        result = json.loads(self._validator.validate(config_bytes))
        if result.get("valid"):
            return
        with self._cond:
            if self._stop or seq != self._latest:
                return
        holder = self._holder()
        if holder is None:  # the evaluator is gone
            self.signal_stop()
            return
        errors = [{"path": e.get("path"), "message": e.get("message")} for e in result.get("errors") or []]
        try:
            holder.handler(errors)
        except Exception:  # noqa: BLE001 - a handler never kills the thread
            _logger.exception("on_validation_warnings handler failed")


# The background validators of this process, reset in a forked child.
_forkable: "weakref.WeakSet[_BackgroundValidator]" = weakref.WeakSet()


def _reset_after_fork() -> None:
    for validator in list(_forkable):
        validator._after_fork_in_child()


if hasattr(os, "register_at_fork"):
    os.register_at_fork(after_in_child=_reset_after_fork)

# Bytes of a reuse token record (load_flags_since, take_load_tokens).
_TOKEN_RECORD = 24


def _plan_walk(context, plan):
    """The filtered context, looking up each plan key in the context."""
    return {key: context[key] for key in plan.keys if key in context}


def _context_walk(context, plan):
    """The same dict as :func:`_plan_walk`, walking the context (#343): a
    rule may read thousands of keys of a context that has two. The keys
    found, sorted, are in plan order. Only for a plain dict, whose iteration
    and lookup agree on its keys; a key that is not a str is not in the
    plan."""
    keyset = plan.keyset
    return {key: context[key] for key in sorted(key for key in context if key in keyset)}


class WasmFlagEvaluator:
    """Feature flag evaluator backed by the flagd-evaluator WASM module.

    The evaluator runs one instance at a time, which serves a **generation**:
    one loaded and validated configuration (or none yet) and a snapshot of the
    instance's memory, taken while it is idle (after setup, and after each
    successful ``update_state``). The module is compiled once; a replacement
    instance is *spawned* from the snapshot (instantiated, its memory grown to
    the snapshot's size and the snapshot written in), with no parse and no
    validation:

    - **update:** in Strict mode, ``update_state`` first validates the
      configuration in the validation module (flagd_validator.wasm, a
      throwaway instance per update; only the flags whose reuse token the
      evaluator does not hold, once a configuration is loaded). It then loads
      it in a fresh instance spawned from the loader snapshot (set up, warmed
      up with an empty load, and no configuration), so a generation's memory
      holds its own load only; once a configuration is loaded, it loads only
      the changed flags, in an instance spawned from the current snapshot
      (#330), when it can. On success, that
      instance, its snapshot and the host-side caches become the current
      generation together; on failure, it is dropped and the current instance
      keeps serving, untouched.
    - **recovery:** an evaluation whose WASM call traps returns an
      ERROR/GENERAL result, and the instance is replaced by one spawned from
      the snapshot, so the next evaluation succeeds.
    - **recycle:** WASM memory never shrinks. When an evaluation leaves the
      instance's memory above twice the snapshot's size, the instance is
      replaced by one spawned from the snapshot.

    Thread-safe: calls into the serving instance are serialized with a lock,
    and the generation is swapped under it, so every evaluation sees either
    the old or the new generation. Updates are serialized with a second lock
    and load in their own instance, so evaluations go on while one loads.

    ``close()`` waits for a running update and evaluation, then drops the
    instance, the snapshot and the host-side caches; later evaluations and
    updates raise ``RuntimeError``. Closing again releases nothing more; like
    the first call, it waits until the background validation worker has exited.
    """

    def __init__(
        self,
        *,
        permissive: bool = False,
        validation_mode: str | None = None,
        on_validation_warnings=None,
    ):
        """Create an evaluator.

        ``validation_mode`` is ``"strict"`` (the default: validate against the
        flagd schema, reject invalid configurations), ``"permissive"`` (load
        without the schema, validate in the background after each successful
        ``update_state``) or ``"off"`` (no schema validation); ``permissive``
        is an alias for ``"permissive"``. ``on_validation_warnings`` is called
        (Permissive only, from a background thread) with the schema errors
        (``{"path", "message"}`` dicts) of the latest successful update; the
        default logs a warning on the ``flagd_evaluator`` logger.
        """
        if validation_mode is None:
            validation_mode = "permissive" if permissive else "strict"
        if validation_mode not in _VALIDATION_MODES:
            raise ValueError(
                f'validation_mode must be "strict", "permissive" or "off", not {validation_mode!r}'
            )
        if permissive and validation_mode != "permissive":
            raise ValueError(f"permissive=True conflicts with validation_mode={validation_mode!r}")
        if on_validation_warnings is not None and not callable(on_validation_warnings):
            raise TypeError("on_validation_warnings must be callable")
        self._mode = validation_mode

        self._engine = wasmtime.Engine()
        # Strict validates every update in the validation module: compile it
        # now, on its own thread while this one compiles the evaluator
        # module, joined before the constructor returns. Permissive compiles
        # it in the background worker on its first job; Off never does.
        self._validator = None
        compiled = {}
        compiler = None
        if self._mode == _STRICT:

            def compile_validator():
                try:
                    compiled["validator"] = _Validator(self._engine)
                except BaseException as e:  # noqa: BLE001 - re-raised below
                    compiled["error"] = e

            compiler = threading.Thread(target=compile_validator, name="flagd-validator-compile", daemon=True)
            compiler.start()
        try:
            self._module = wasmtime.Module.from_file(self._engine, str(_WASM_PATH))
            _check_no_imports(self._module, _WASM_PATH)

            inst = _Instance(self._engine, self._module)
            # Pre-allocate the context buffer before the first snapshot: it has the
            # same address in every instance spawned from it.
            self._context_buf_ptr = inst.alloc(inst.store, _MAX_CONTEXT_SIZE)
        finally:
            if compiler is not None:
                compiler.join()
        if "error" in compiled:
            raise compiled["error"]
        self._validator = compiled.get("validator")

        # The setup is done: the first generation, without a configuration.
        self._attach(inst, inst.snapshot())

        # Host-side caches (populated by update_state)
        self._pre_evaluated: dict = {}
        self._required_context_keys: dict = {}
        self._flag_indices: dict = {}
        # Each flag's definition hash: the next update's changedFlags are computed against it.
        self._hashes: dict = {}
        self._batch_layout = None  # (pending, ids) of evaluate_all, per configuration
        # Metadata of an ERROR/FLAG_NOT_FOUND result: flag-set metadata without $ keys.
        self._not_found_metadata = None
        # Variant table per flag index, for binary results.
        self._binary_table: list = []
        # Whether a configuration was loaded: before, no flag has an index.
        self._loaded = False
        # The snapshot updates load in (see _loader_snapshot); made on the first update.
        self._loader = None
        # The reuse token record of each flag by index (24 bytes each), for
        # incremental updates (#330) and Strict validation (#348); empty when
        # the module gave none.
        self._tokens = b""
        # The snapshot size (bytes) and flag count of the last whole load:
        # they bound an incremental load's memory (see _incremental_limit).
        self._whole_bytes = 0
        self._whole_flags = 0
        # Updates that loaded only the changed flags, and incremental attempts
        # that failed with an error (each then loaded whole), with the last error.
        self._incremental_loads = 0
        self._incremental_errors = 0
        self._last_incremental_error = None

        # Serializes calls into the serving instance and generation swaps.
        self._lock = threading.Lock()
        # Serializes updates: each loads from the snapshot the previous one swapped in.
        self._update_lock = threading.Lock()
        self._closed = False

        # Permissive: the background validation; its thread exits on close()
        # or when the evaluator is collected. The evaluator holds the handler;
        # the thread reaches it weakly (a handler may refer to the evaluator).
        self._background = None
        self._handler_holder = None
        if self._mode == _PERMISSIVE:
            self._handler_holder = _HandlerHolder(on_validation_warnings or _log_warnings)
            self._background = _BackgroundValidator(self._engine, self._handler_holder)
            weakref.finalize(self, self._background.signal_stop)

    # ------------------------------------------------------------------
    # Instances
    # ------------------------------------------------------------------

    def _attach(self, inst: _Instance, snapshot: bytes) -> None:
        """Serve with ``inst``, an instance at ``snapshot``; the previous
        instance is dropped. Caller holds self._lock (or is the constructor)."""
        self._inst = inst
        self._snapshot = snapshot
        # Memory size in bytes above which the instance is recycled.
        self._recycle_above = 2 * len(snapshot)

    def _spawn(self, snapshot: bytes) -> _Instance:
        """A fresh instance at ``snapshot``."""
        inst = _Instance(self._engine, self._module)
        inst.restore(snapshot)
        return inst

    def _loader_snapshot(self) -> bytes:
        """The snapshot every update loads in: an instance at setup that has
        loaded an empty configuration (the evaluator module's one-time setup
        of a load is done in it, and no configuration is in it). It never
        validates: the schema lives in the validation module. Made on the
        first update (under the update lock) from the current snapshot,
        which is the setup one until then."""
        if self._loader is None:
            inst = self._spawn(self._snapshot)
            warm_up, _, _ = inst.load(b'{"flags":{}}')
            # A ValueError: update_state reports it as a failed update.
            if not isinstance(warm_up, dict) or not warm_up.get("success"):
                raise ValueError(f"loading an empty configuration failed: {warm_up}")
            self._loader = inst.snapshot()
        return self._loader

    def _respawn(self) -> None:
        """Replace the instance with one spawned from the current snapshot.
        Caller holds self._lock."""
        self._attach(self._spawn(self._snapshot), self._snapshot)

    # ------------------------------------------------------------------
    # Context serialization
    # ------------------------------------------------------------------

    @staticmethod
    def _serialize_context(context: dict, required_keys) -> bytes:
        """The context as UTF-8 JSON: only the keys the targeting rule
        references when ``required_keys`` is known, else in full. ``$flagd``
        is left out (the module adds its own).

        Raises ValueError or TypeError for a context that breaks the context
        rule (see :func:`_check_context_value`).
        """
        if required_keys is not None:
            if type(context) is dict and len(context) < required_keys.walk_below:
                sent = _context_walk(context, required_keys)
            else:
                sent = _plan_walk(context, required_keys)
        else:
            sent = {}
            for key, value in context.items():
                if not isinstance(key, str):
                    raise TypeError("a dict key that is not a str")
                if key != "$flagd":
                    sent[key] = value
        for value in sent.values():
            _check_context_value(value, 2)
        # allow_nan=False: NaN and Infinity are not JSON. Lone surrogates
        # fail the encode (UnicodeEncodeError, a ValueError).
        return json.dumps(
            sent, separators=(",", ":"), ensure_ascii=False, allow_nan=False
        ).encode("utf-8")

    # ------------------------------------------------------------------
    # Public API
    # ------------------------------------------------------------------

    def update_state(self, config: str) -> dict:
        """Update flag configuration from a JSON string; returns the result dict:
        ``success``, ``error`` (None on success) and ``changedFlags`` (a list,
        empty when the configuration is rejected).

        JSON or YAML, as the native ``FlagEvaluator.update_state``. Bad data
        never raises: a rejected configuration (including YAML that does not
        parse), a trap while loading and output of the module that does not
        decode are reported in the result (``success`` False, ``error``).
        A ``config`` that is not a ``str`` raises ``TypeError``; after
        ``close()``, ``RuntimeError``.

        In Strict mode what was loaded is validated in the validation module
        (``validate_flags``) before it is published (#362): after an
        incremental load only the configuration it loaded (the changed and new
        flags with everything that is not a flag, ``take_load_reduced``), after
        a whole load the whole configuration. An invalid one is rejected with
        the module's JSON result (``{"valid": false, "errors": [...]}``) as
        ``error``; the loading instance is dropped, the current one keeps
        serving, and an invalid incremental update is not loaded whole. A
        configuration the module rejects is reported before any validation.

        When a configuration is loaded, only the flags that changed are
        loaded, in an instance spawned from the current snapshot, which holds
        the others (#330). Otherwise, or when that is not possible (most flags
        or a top-level member changed, a rejection, the instance's memory
        grew past the last whole load's, the set shrank below 3/4 of it), the
        configuration is loaded in a fresh instance spawned from the loader
        snapshot. Both give the same result. On success,
        that instance, its snapshot and the host-side caches (pre-evaluated
        flags, required context keys, flag indices, variant table, definition
        hashes) replace the current ones together. On failure (a rejected
        configuration, or a trap while loading), the current instance keeps
        serving. The changed flags are those added, removed, or with a
        different definition hash than in the configuration that was serving;
        a rejected update changes nothing, so the next one is compared with
        the configuration still serving.
        """
        if not isinstance(config, str):
            raise TypeError(f"config must be a str, not {type(config).__name__}")
        with self._update_lock:
            # close() takes the update lock first, so the evaluator stays open
            # until this update has swapped its generation in.
            self._check_open()
            # On every failure the loading instance is dropped; the current
            # one keeps serving.
            try:
                config_bytes = config.encode("utf-8")
                loader = self._loader_snapshot()
                # Done, or rejected by Strict validation: no whole load
                # either way.
                incremental = self._update_incremental(config_bytes, loader)
                if incremental is not None:
                    return incremental
                inst = self._spawn(loader)
                result, records, _ = inst.load(config_bytes)
                if not isinstance(result, dict):
                    raise TypeError("the update result is not a JSON object")
                if not result.get("success"):
                    return self._update_failed(result.get("error") or "configuration rejected")
                # Strict: validate the whole configuration before publishing;
                # a rejection drops the loading instance.
                rejected = self._strict_rejection(config_bytes)
                if rejected is not None:
                    return rejected
                snapshot = inst.snapshot()
                caches = self._loaded_caches(result["flags"])
                pre_evaluated, required_context_keys, flag_indices, hashes, binary_table = caches
                if len(records) != _TOKEN_RECORD * len(binary_table):
                    records = b""
                changed = self._changed_flags(hashes)
                visible = {
                    k: v
                    for k, v in (result.get("flagSetMetadata") or {}).items()
                    if not k.startswith("$")
                }
            except _TRAPS as e:
                return self._update_failed(f"Failed to update state: {_trap_message(e)}")
            except (ValueError, KeyError, TypeError, AttributeError) as e:
                # Output of the module that does not decode (UnicodeError and
                # JSONDecodeError are ValueErrors), or a config with lone surrogates.
                return self._update_failed(f"Failed to update state: {type(e).__name__}: {e}")

            # Swap the generation: instance, snapshot and caches together.
            with self._lock:
                self._attach(inst, snapshot)
                self._pre_evaluated = pre_evaluated
                self._required_context_keys = required_context_keys
                self._flag_indices = flag_indices
                self._hashes = hashes
                self._batch_layout = None
                self._not_found_metadata = visible or None
                self._binary_table = binary_table
                self._loaded = True
            self._tokens = records
            self._whole_bytes = len(snapshot)
            self._whole_flags = len(binary_table)
            # Permissive: validate in the background, as given (#341).
            if self._background is not None:
                self._background.submit(config_bytes)

            return {"success": True, "error": None, "changedFlags": changed}

    def _strict_rejection(self, config_bytes: bytes):
        """In Strict mode, the update's rejection when ``config_bytes`` is
        invalid (the validator's JSON as ``error``), else None; always None in
        the other modes. A result that does not decode raises (TypeError or
        ValueError), a trap its wasmtime error."""
        if self._validator is None:
            return None
        report = self._validator.validate(config_bytes)
        verdict = json.loads(report)
        if not isinstance(verdict, dict):
            raise TypeError("the validation result is not a JSON object")
        if not verdict.get("valid"):
            return self._update_failed(report)
        return None

    @staticmethod
    def _loaded_caches(flags):
        """The host-side caches of a load_flags_since response's entries, in
        their order: pre-evaluated results, required context keys, indices
        (an entry's position), hashes and the variant table. An entry with
        ``requiredContextKeysOf`` shares the plan of the earlier entry that
        lists its keys: each distinct list is written once (#365)."""
        pre_evaluated = {}
        required_context_keys = {}
        plans = {}
        flag_indices = {}
        hashes = {}
        binary_table = []
        for index, flag in enumerate(flags):
            key = flag["key"]
            if key in hashes:
                raise ValueError(f"load_flags returned flag {key} twice")
            hashes[key] = flag["hash"]
            flag_indices[key] = index
            binary_table.append(_BinaryFlag(flag))
            if "preEvaluated" in flag:
                pre_evaluated[key] = _report_fallback_as_default(flag["preEvaluated"])
            if "requiredContextKeys" in flag:
                plan = _ContextPlan(flag["requiredContextKeys"])
                plans[index] = plan
                required_context_keys[key] = plan
            elif "requiredContextKeysOf" in flag:
                at = flag["requiredContextKeysOf"]
                if at not in plans or at >= index:
                    raise ValueError(f"load_flags: flag {key} refers to the keys of entry {at}")
                required_context_keys[key] = plans[at]
        return pre_evaluated, required_context_keys, flag_indices, hashes, binary_table

    def _changed_flags(self, hashes: dict) -> list:
        """The flags added, removed or with a different definition hash than
        in the configuration serving, sorted by code point: the byte order of
        the UTF-8 keys, as every wrapper sorts them."""
        old = self._hashes
        return sorted(
            [k for k, h in hashes.items() if old.get(k) != h] + [k for k in old if k not in hashes]
        )

    def _update_incremental(self, config_bytes: bytes, loader: bytes):
        """Load only the flags that changed since the current generation, in
        an instance spawned from its snapshot (#330), and swap the generation;
        or None, with nothing changed, when that is not possible: no tokens,
        the module would refuse or refuses (it then loads nothing), the
        instance's memory is over ``_incremental_limit``, or anything failed
        (counted in ``_incremental_errors``). The caller then loads the whole
        configuration. In Strict mode what it loaded is validated before the
        swap (#362): an invalid one is returned as the rejection (success
        False), with nothing changed, and the caller must not load the whole
        configuration. Caller holds the update lock.

        Whether the module would load is asked first, in a throwaway instance
        spawned from the loader snapshot: not in the whole load's instance,
        whose snapshot would keep the question's garbage, and not in the
        serving one, which would hold the evaluation lock meanwhile. So an
        update that loads whole (most flags or a top-level member changed)
        copies no snapshot for nothing."""
        if not self._loaded or not self._tokens:
            return None
        try:
            if not self._spawn(loader).load_possible(config_bytes, self._tokens):
                return None
            inst = self._spawn(self._snapshot)
            result, records, reduced = inst.load(config_bytes, self._tokens)
            if not isinstance(result, dict) or not result.get("success") or not result.get("incremental"):
                return None
            count = result.get("count")
            if not isinstance(count, int) or inst.refresh_view() > self._incremental_limit(count, len(loader)):
                return None
            merged = self._merge_load(result, records)
            snapshot = inst.snapshot()
        except MemoryError:
            raise
        except Exception as e:  # noqa: BLE001 - every failure falls back to the whole load
            # Not a refusal: a failure the whole load recovers from (a trap, a
            # response that does not decode or merge, whatever its exception),
            # but which would otherwise only show as slower updates.
            self._incremental_errors += 1
            self._last_incremental_error = f"{type(e).__name__}: {e}"
            return None
        # Strict, outside the try: a rejection is the update's answer, not a
        # failure to fall back from; its errors propagate to update_state. The
        # spawned instance is dropped. An incremental load always reports
        # what it loaded; without it, the whole configuration is validated
        # rather than publish unvalidated flags.
        rejected = self._strict_rejection(reduced or config_bytes)
        if rejected is not None:
            return rejected
        pre_evaluated, required_context_keys, flag_indices, hashes, binary_table, tokens = merged
        changed = self._changed_flags(hashes)
        # Swap the generation: the flag-set metadata is unchanged.
        with self._lock:
            self._attach(inst, snapshot)
            self._pre_evaluated = pre_evaluated
            self._required_context_keys = required_context_keys
            self._flag_indices = flag_indices
            self._hashes = hashes
            self._batch_layout = None
            self._binary_table = binary_table
        self._tokens = tokens
        self._incremental_loads += 1
        # Permissive: validate in the background, as given (#341).
        if self._background is not None:
            self._background.submit(config_bytes)
        return {"success": True, "error": None, "changedFlags": changed}

    def _incremental_limit(self, count: int, base: int) -> int:
        """The most memory (bytes) an incremental load to ``count`` flags may
        leave (0: load whole). WASM memory never shrinks, so a load that
        removes flags keeps the spawned snapshot's size: below 3/4 of the last
        whole load's flag count the update loads whole, and otherwise the
        limit is that load's memory, scaled up above the loader snapshot
        (``base`` bytes) for flags added since. A generation so holds at most
        the memory of a whole load of 4/3 of its flags."""
        whole_flags, whole_bytes = self._whole_flags, self._whole_bytes
        if 4 * count < 3 * whole_flags:
            return 0
        if count <= whole_flags or whole_flags <= 0 or whole_bytes <= base:
            return whole_bytes
        return base + math.ceil((whole_bytes - base) / whole_flags * count)

    def _merge_load(self, result: dict, records: bytes):
        """The caches after an incremental load_flags_since response: the
        current flags not at the ``stale`` indices, in their order, and the
        loaded flags at their ``at`` indices. Raises ValueError on an
        inconsistent response."""
        flags = result.get("flags") or []
        stale = result.get("stale") or []
        at = result.get("at") or []
        count = result["count"]
        n = len(self._binary_table)
        if (
            len(at) != len(flags)
            or count != n - len(stale) + len(flags)
            or len(records) != _TOKEN_RECORD * len(flags)
            or len(self._tokens) != _TOKEN_RECORD * n
        ):
            raise ValueError("inconsistent incremental load_flags_since response")
        keys = [None] * n
        for key, index in self._flag_indices.items():
            keys[index] = key
        pre_evaluated = dict(self._pre_evaluated)
        required_context_keys = dict(self._required_context_keys)
        hashes = dict(self._hashes)
        is_stale = [False] * n
        for i in stale:
            if not isinstance(i, int) or not 0 <= i < n or is_stale[i]:
                raise ValueError(f"stale index {i} of {n}")
            is_stale[i] = True
            pre_evaluated.pop(keys[i], None)
            required_context_keys.pop(keys[i], None)
            del hashes[keys[i]]
        loaded_pre, loaded_required, _, loaded_hashes, loaded_table = self._loaded_caches(flags)
        binary_table = [None] * count
        tokens = bytearray(_TOKEN_RECORD * count)
        flag_indices = {}
        for j, flag in enumerate(flags):
            i = at[j]
            if not isinstance(i, int) or not 0 <= i < count or binary_table[i] is not None:
                raise ValueError(f"index {i} of {count}")
            key = flag["key"]
            binary_table[i] = loaded_table[j]
            tokens[i * _TOKEN_RECORD : (i + 1) * _TOKEN_RECORD] = records[j * _TOKEN_RECORD : (j + 1) * _TOKEN_RECORD]
            flag_indices[key] = i
            hashes[key] = loaded_hashes[key]
            if key in loaded_pre:
                pre_evaluated[key] = loaded_pre[key]
            if key in loaded_required:
                required_context_keys[key] = loaded_required[key]
        slot = 0
        for i in range(n):
            if is_stale[i]:
                continue
            while slot < count and binary_table[slot] is not None:
                slot += 1
            if slot == count:
                raise ValueError("more kept flags than indices")
            binary_table[slot] = self._binary_table[i]
            tokens[slot * _TOKEN_RECORD : (slot + 1) * _TOKEN_RECORD] = self._tokens[
                i * _TOKEN_RECORD : (i + 1) * _TOKEN_RECORD
            ]
            flag_indices[keys[i]] = slot
            slot += 1
        if len(flag_indices) != count or len(hashes) != count:
            raise ValueError("inconsistent incremental load_flags_since response")
        return pre_evaluated, required_context_keys, flag_indices, hashes, binary_table, bytes(tokens)

    @staticmethod
    def _update_failed(error: str) -> dict:
        return {"success": False, "error": error, "changedFlags": []}

    def evaluate(self, flag_key: str, context: dict) -> dict:
        """Evaluate a flag and return the full result dict, the core's raw result."""
        with self._lock:
            return self._evaluate_locked(flag_key, context)

    def evaluate_all(self, context: dict) -> dict:
        """Evaluate every flag of the current configuration against one
        context (OFREP bulk, ResolveAll); returns the result dicts by flag key.

        Each result is the one :meth:`evaluate` gives for that flag and
        context, disabled flags included (reason ``DISABLED``). All results
        come from one configuration. Static and disabled flags are answered on
        the host; the others are evaluated with one call into the module, the
        context serialized, written and parsed once, in full. When the full
        context cannot be serialized, is over the size limit or is rejected by
        the module (a bad value under a key no rule reads), each flag is
        evaluated on its own with its filtered context instead. Empty before
        the first configuration. The results are the caller's to modify.
        """
        with self._lock:
            return self._evaluate_all_locked(context)

    def _evaluate_all_locked(self, context: dict) -> dict:
        self._check_open()
        if not isinstance(context, dict):
            raise TypeError(f"context must be a dict, not {type(context).__name__}")
        results = {key: _fresh_cached_result(cached) for key, cached in self._pre_evaluated.items()}
        if self._batch_layout is None:
            pending = sorted(
                (index, key) for key, index in self._flag_indices.items() if key not in self._pre_evaluated
            )
            self._batch_layout = (pending, struct.pack(f"<{len(pending)}I", *(i for i, _ in pending)))
        pending, ids = self._batch_layout
        if pending:
            batch = self._evaluate_batch(pending, ids, context)
            if batch is None:
                batch = [self._evaluate_locked(key, context) for _, key in pending]
            results.update(zip((key for _, key in pending), batch))
        return dict(sorted(results.items()))

    def _evaluate_batch(self, pending: list, ids: bytes, context: dict):
        """The results of ``pending`` ((index, key) pairs) from one batch call,
        or None when each flag must be evaluated on its own. Caller holds
        self._lock."""
        context_bytes = b""
        try:
            if context:
                context_bytes = self._serialize_context(context, None)
        except (TypeError, ValueError):
            return None
        if len(context_bytes) > _MAX_CONTEXT_SIZE:
            return None
        inst = self._inst
        n = len(pending)
        context_ptr = 0
        if context_bytes:
            context_ptr = self._context_buf_ptr
            inst.view[context_ptr : context_ptr + len(context_bytes)] = context_bytes
        failure = None
        try:
            ids_ptr = inst.write_batch_ids(ids)
            packed = inst.evaluate_by_index_batch_bin(
                inst.store, ids_ptr, len(ids), context_ptr, len(context_bytes), int(time.time())
            )
            size = inst.refresh_view()
            ptr, length = _unpack_ptr_len(packed)
            # A copy: the buffer is the module's, valid until the next batch call.
            out = bytes(inst.view[ptr : ptr + length])
        except _TRAPS as e:
            self._respawn()
            failure = f"Evaluation trapped: {_trap_message(e)}"
        if failure is not None:
            return [
                {"value": None, "reason": "ERROR", "errorCode": "GENERAL", "errorMessage": failure}
                for _ in pending
            ]
        if size > self._recycle_above:
            self._respawn()
        general = {"value": None, "reason": "ERROR", "errorCode": "GENERAL"}
        if len(out) < 4 + 4 * n:
            return [{**general, "errorMessage": "batch output is unreadable"} for _ in pending]
        if struct.unpack_from("<I", out)[0] != 0:
            # The module could not parse the full context; the flags' filtered
            # contexts may be fine.
            return None
        codes = struct.unpack_from(f"<{n}I", out, 4)
        offset = 4 + 4 * n
        table = self._binary_table
        results = []
        for code, (index, _) in zip(codes, pending):
            message = ""
            if code & _HAS_MESSAGE:
                if len(out) < offset + 4:
                    results.append({**general, "errorMessage": "batch output is truncated"})
                    continue
                (m,) = struct.unpack_from("<I", out, offset)
                if len(out) < offset + 4 + m:
                    results.append({**general, "errorMessage": "batch output is truncated"})
                    continue
                message = str(out[offset + 4 : offset + 4 + m], "utf-8")
                offset += 4 + m
            # The decoder takes a code as the signed i32 the single export returns.
            signed = code - (1 << 32) if code >> 31 else code
            result = None
            if index < len(table):
                result = _decode_binary_result(signed, table[index], lambda message=message: message)
            results.append(
                result
                or {
                    **general,
                    "errorMessage": f"Binary result {code:#x} does not fit the variant table",
                }
            )
        return results

    def _evaluate_typed(self, flag_key: str, context: dict, expected: str, default_value) -> dict:
        with self._lock:
            result = self._evaluate_locked(flag_key, context)
        return _typed_details(result, expected, default_value)

    def evaluate_boolean(self, flag_key: str, context: dict, default_value: bool) -> dict:
        """Evaluate a boolean flag; returns the details: ``value``, ``variant``,
        ``reason``, ``errorCode``, ``errorMessage`` and ``flagMetadata``. A value
        of another type is an ERROR/TYPE_MISMATCH result with ``default_value``
        as value."""
        return self._evaluate_typed(flag_key, context, "boolean", default_value)

    def evaluate_string(self, flag_key: str, context: dict, default_value: str) -> dict:
        """Evaluate a string flag; returns the details (see :meth:`evaluate_boolean`).
        A number is not converted to a string."""
        return self._evaluate_typed(flag_key, context, "string", default_value)

    def evaluate_integer(self, flag_key: str, context: dict, default_value: int) -> dict:
        """Evaluate an integer flag; returns the details (see :meth:`evaluate_boolean`).
        A number with an integral value in the i64 range is accepted (``2.0``
        is ``2``); ``1.5``, out-of-range values and booleans are TYPE_MISMATCH."""
        return self._evaluate_typed(flag_key, context, "integer", default_value)

    def evaluate_float(self, flag_key: str, context: dict, default_value: float) -> dict:
        """Evaluate a float flag; returns the details (see :meth:`evaluate_boolean`).
        Any number is accepted and returned as a float."""
        return self._evaluate_typed(flag_key, context, "float", default_value)

    def evaluate_object(self, flag_key: str, context: dict, default_value: dict) -> dict:
        """Evaluate an object flag; returns the details (see :meth:`evaluate_boolean`).
        Only a JSON object is accepted; arrays and primitives are TYPE_MISMATCH."""
        return self._evaluate_typed(flag_key, context, "object", default_value)

    def get_flag_set_metadata(self) -> dict:
        """The flag-set metadata of the current configuration without
        ``$``-prefixed keys, as a copy: empty before the first successful
        ``update_state``, and replaced only by a successful one."""
        with self._lock:
            self._check_open()
            return _clone_json(self._not_found_metadata or {})

    def close(self):
        """Release the instance, the snapshot and the host-side caches.

        Waits for a running update and evaluation. Afterwards, evaluations and
        ``update_state`` raise ``RuntimeError``. Closing again releases
        nothing more but also waits for the worker. A pending background validation is dropped and one in flight is waited
        for (by every close() call); no warnings are reported after close.
        """
        # Idempotent: a second close() also waits for the thread below.
        with self._update_lock, self._lock:
            if self._background is not None:
                self._background.signal_stop()
            self._closed = True
            self._handler_holder = None
            self._inst = None
            self._snapshot = None
            self._pre_evaluated = {}
            self._required_context_keys = {}
            self._flag_indices = {}
            self._hashes = {}
            self._loader = None
            self._validator = None
            self._batch_layout = None
            self._not_found_metadata = None
            self._binary_table = []
            self._tokens = b""
        # Joined outside the locks: a handler running now may call in.
        if self._background is not None:
            self._background.stop()

    def _wait_validation(self) -> None:
        """Wait until the background validation is idle (test hook)."""
        if self._background is not None:
            self._background.wait_idle()

    def _check_open(self) -> None:
        if self._closed:
            raise RuntimeError("evaluator is closed")

    # ------------------------------------------------------------------
    # Internal evaluation pipeline
    # ------------------------------------------------------------------

    def _evaluate_locked(self, flag_key: str, context: dict) -> dict:
        """Internal evaluation pipeline. Caller must hold self._lock."""
        if self._closed:
            raise RuntimeError("evaluator is closed")
        if not isinstance(flag_key, str):
            raise TypeError(f"flag_key must be a str, not {type(flag_key).__name__}")
        if not isinstance(context, dict):
            raise TypeError(f"context must be a dict, not {type(context).__name__}")
        # Fast path: pre-evaluated cache hit (static/disabled flags). The
        # caller gets its own copy, as on the binary path.
        cached = self._pre_evaluated.get(flag_key)
        if cached is not None:
            return _fresh_cached_result(cached)

        # Every flag of the configuration has an index; unknown flags are
        # answered here, without WASM.
        flag_index = self._flag_indices.get(flag_key)
        if flag_index is None:
            return self._flag_not_found(flag_key)

        # The context, filtered to the flag's required keys when they are
        # known, else in full; an empty context is sent as none. The module
        # adds $flagd (replacing a caller's).
        context_bytes = b""
        required_keys = self._required_context_keys.get(flag_key)
        try:
            if context:
                context_bytes = self._serialize_context(context, required_keys)
        except (TypeError, ValueError) as e:
            return _invalid_context(f"Context cannot be converted to JSON: {e}")
        # The limit is measured on what is sent, after filtering.
        if len(context_bytes) > _MAX_CONTEXT_SIZE:
            return _invalid_context(f"Context exceeds maximum size of {_MAX_CONTEXT_SIZE} bytes")

        return self._evaluate_binary(flag_index, context_bytes)

    def _flag_not_found(self, flag_key: str) -> dict:
        """The core's result for a flag the configuration doesn't have:
        ERROR/FLAG_NOT_FOUND with the flag-set metadata (without $ keys), or, before
        the first configuration, its error for an evaluation without state."""
        if not self._loaded:
            return {
                "value": None,
                "reason": "ERROR",
                "errorCode": "FLAG_NOT_FOUND",
                "errorMessage": "Flag state not initialized. Load a flag configuration first.",
            }
        result = {
            "value": None,
            "reason": "ERROR",
            "errorCode": "FLAG_NOT_FOUND",
            "errorMessage": f"Flag '{flag_key}' not found in configuration",
        }
        if self._not_found_metadata is not None:
            result["flagMetadata"] = _clone_json(self._not_found_metadata)
        return result

    def _evaluate_binary(self, flag_index: int, context_bytes: bytes) -> dict:
        """Evaluate by index with the binary result: one WASM call, no result
        memory. A code that doesn't fit the table (fetched with the same
        state, so not expected) is a GENERAL error.

        A trap returns a GENERAL error and replaces the instance; an instance
        whose memory grew past the recycle limit is replaced after the call.
        Caller holds self._lock.
        """
        inst = self._inst
        context_ptr = 0
        context_len = len(context_bytes)
        if context_len:
            # The caller checked the size: the context fits the buffer.
            context_ptr = self._context_buf_ptr
            inst.view[context_ptr : context_ptr + context_len] = context_bytes

        try:
            # $flagd.timestamp: the current Unix time in seconds.
            code = inst.evaluate_by_index_bin(
                inst.store, flag_index, context_ptr, context_len, int(time.time())
            )
            # The call may grow memory; keep the view valid for the next write.
            size = inst.refresh_view()
            result = None
            table = self._binary_table
            if flag_index < len(table):
                result = _decode_binary_result(code, table[flag_index], inst.read_binary_message)
        except _TRAPS as e:
            self._respawn()
            return {
                "value": None,
                "reason": "ERROR",
                "errorCode": "GENERAL",
                "errorMessage": f"Evaluation trapped: {_trap_message(e)}",
            }
        if size > self._recycle_above:
            self._respawn()
        if result is not None:
            return result
        return {
            "value": None,
            "reason": "ERROR",
            "errorCode": "GENERAL",
            "errorMessage": f"Binary result {code & 0xFFFFFFFF:#x} does not fit the variant table",
        }

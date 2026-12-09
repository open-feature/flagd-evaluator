"""Python WASM-based flag evaluator using wasmtime.

Mirrors the Go (wazero) and Java (Endive) implementations: filter context
on the host side, serialize only needed keys as JSON, call into the shared
flagd-evaluator WASM binary.
"""

import json
import time
import threading
from pathlib import Path

import wasmtime

__all__ = ["WasmFlagEvaluator"]

_WASM_PATH = Path(__file__).parent / "flagd_evaluator.wasm"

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
# the host rebuilds the result from it and the variant table that the
# variant_table export returns once per update_state.
# ---------------------------------------------------------------------------

# Bits 0-23: the variant index; 0xFFFFFF means "no variant" (value None).
_VARIANT_MASK = 0xFFFFFF
_NO_VARIANT = 0xFFFFFF
# Bits 24-26: the reason; bits 27-29: the error code.
_REASON_SHIFT = 24
_ERROR_SHIFT = 27
_FIELD_MASK = 0x7
# Bit 30: the result has an error message (binary_result_message).
_HAS_MESSAGE = 1 << 30

# Reason codes 0-6; 7 is not a reason (CACHE_MISS).
_REASONS = (
    "STATIC",
    "DEFAULT",
    "TARGETING_MATCH",
    "DISABLED",
    "ERROR",
    "FLAG_NOT_FOUND",
    "FALLBACK",
    None,
)
# Error codes 1-4; 0 is "no error", 5-7 are unassigned.
_ERROR_CODES = (None, "FLAG_NOT_FOUND", "PARSE_ERROR", "TYPE_MISMATCH", "GENERAL", None, None, None)
# Reasons whose results carry the flag's table metadata.
_METADATA_REASONS = frozenset(("STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED"))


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
    """Rebuild the result a code stands for.

    ``read_message`` is called only when the code has a message. Returns None
    for a code that doesn't fit the layout or the table (the caller then uses
    the JSON path).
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
    if code & _HAS_MESSAGE:
        result["errorMessage"] = read_message()
    if flag.metadata is not None and reason in _METADATA_REASONS:
        result["flagMetadata"] = _clone_json(flag.metadata)
    return result


# ---------------------------------------------------------------------------
# Host functions (see HOST_FUNCTIONS.md)
#
# wasmtime-py converts a host function's return value by the result count of
# its FuncType: None for no results, a single value for one result, and a
# sequence only for several results. Returning [x] for one result raises
# TypeError inside the call, which traps and leaves the instance unusable.
# ---------------------------------------------------------------------------


def _get_current_time_unix_seconds() -> int:
    """host::get_current_time_unix_seconds: Unix time in whole seconds."""
    return int(time.time())


_I64 = wasmtime.ValType.i64()

# (module, name, params, results, callback): every function the module imports.
_HOST_FUNCTIONS = (
    ("host", "get_current_time_unix_seconds", [], [_I64], _get_current_time_unix_seconds),
)


def _host_function(store: wasmtime.Store, module: str, name: str):
    """The host function for an import, or None if there is none."""
    for mod, func_name, params, results, callback in _HOST_FUNCTIONS:
        if mod == module and func_name == name:
            return wasmtime.Func(store, wasmtime.FuncType(params, results), callback)
    return None


class WasmFlagEvaluator:
    """Feature flag evaluator backed by the flagd-evaluator WASM module.

    Thread-safe: all WASM calls are serialized with a lock.
    """

    def __init__(self, *, permissive: bool = False):
        """Create an evaluator."""
        engine = wasmtime.Engine()
        self._store = wasmtime.Store(engine)
        linker = wasmtime.Linker(engine)

        module = wasmtime.Module.from_file(engine, str(_WASM_PATH))

        # Register host functions before instantiation
        self._register_host_functions(linker, module)

        instance = linker.instantiate(self._store, module)

        # Look up WASM exports
        exports = instance.exports(self._store)
        try:
            self._memory = exports["memory"]
            self._alloc = exports["alloc"]
            self._dealloc = exports["dealloc"]
            self._update_state_fn = exports["update_state"]
            self._set_validation_fn = exports["set_validation_mode"]
            # Binary evaluation result (see ARCHITECTURE.md)
            self._eval_by_index_bin_fn = exports["evaluate_by_index_bin"]
            self._variant_table_fn = exports["variant_table"]
            self._binary_result_message_fn = exports["binary_result_message"]
        except KeyError as e:
            raise RuntimeError(
                f"WASM module {_WASM_PATH} lacks the export {e}: "
                "use the flagd_evaluator.wasm of this package version"
            ) from None
        # Variant table per flag index, for binary results.
        self._binary_table: list = []

        # Cached view over linear memory; refreshed after export calls that
        # may grow memory (see _refresh_view).
        self._mem_len = -1
        self._view = memoryview(b"")

        # Pre-allocate the context buffer
        self._context_buf_ptr = self._alloc(self._store, _MAX_CONTEXT_SIZE)

        # Set validation mode
        self._set_validation_fn(self._store, 1 if permissive else 0)
        self._refresh_view()

        # Host-side caches (populated by update_state)
        self._pre_evaluated: dict = {}
        self._required_context_keys: dict = {}
        self._flag_indices: dict = {}
        # Metadata of a FLAG_NOT_FOUND result: flag-set metadata without $ keys.
        self._not_found_metadata = None
        # Whether a configuration was loaded: before, no flag has an index.
        self._loaded = False

        self._lock = threading.Lock()
        self._closed = False

    # ------------------------------------------------------------------
    # Host function registration
    # ------------------------------------------------------------------

    def _register_host_functions(self, linker: wasmtime.Linker, module: wasmtime.Module):
        """Define a host function for every function import of the module.

        See HOST_FUNCTIONS.md: the module imports only
        host::get_current_time_unix_seconds.
        """
        for imp in module.imports:
            func = _host_function(self._store, imp.module, imp.name)
            if func is None:
                raise RuntimeError(
                    f"WASM module imports {imp.module}::{imp.name}, "
                    "which has no host function"
                )
            linker.define(self._store, imp.module, imp.name, func)

    # ------------------------------------------------------------------
    # Memory helpers
    # ------------------------------------------------------------------

    def _refresh_view(self):
        """Re-create the memory view if linear memory has grown.

        Must be called after every export call that can grow memory (alloc,
        update_state, evaluate_*) before the view is used again. Memory never
        shrinks, so an unchanged size means the view is still valid.
        """
        size = self._memory.data_len(self._store)
        if size != self._mem_len:
            self._view = memoryview(
                self._memory.get_buffer_ptr(self._store, size)
            ).cast("B")
            self._mem_len = size

    def _write_to_wasm(self, data: bytes) -> tuple:
        """Allocate WASM memory and write data. Returns (ptr, len).
        Caller must dealloc."""
        data_len = len(data)
        ptr = self._alloc(self._store, data_len)
        self._refresh_view()
        self._view[ptr : ptr + data_len] = data
        return ptr, data_len

    def _write_to_prealloc(self, buf_ptr: int, buf_size: int, data: bytes, label: str):
        """Write data into a pre-allocated buffer; never truncates or overruns."""
        n = len(data)
        if n > buf_size:
            raise ValueError(f"{label} exceeds maximum size of {buf_size} bytes")
        self._view[buf_ptr : buf_ptr + n] = data

    def _take_result(self, packed: int) -> dict:
        """Decode and parse a packed (ptr, len) result straight from WASM
        memory, then free it."""
        self._refresh_view()
        ptr, length = _unpack_ptr_len(packed)
        try:
            text = str(self._view[ptr : ptr + length], "utf-8")
        finally:
            self._dealloc(self._store, ptr, length)
        return json.loads(text)

    # ------------------------------------------------------------------
    # Context serialization
    # ------------------------------------------------------------------

    def _serialize_filtered_context(
        self, flag_key: str, context: dict, required_keys: set
    ) -> bytes:
        """Serialize only the keys the targeting rule references, plus enrichment."""
        filtered = {}
        for key in required_keys:
            if key in ("targetingKey", "$flagd.flagKey", "$flagd.timestamp"):
                continue
            if key in context:
                filtered[key] = context[key]

        # Always include targetingKey
        filtered["targetingKey"] = context.get("targetingKey", "")

        # $flagd enrichment
        filtered["$flagd"] = {
            "flagKey": flag_key,
            "timestamp": int(time.time()),
        }
        return json.dumps(filtered, separators=(",", ":")).encode("utf-8")

    # ------------------------------------------------------------------
    # Public API
    # ------------------------------------------------------------------

    def update_state(self, config: dict) -> dict:
        """Update flag configuration. Accepts a dict, returns result dict.

        Populates internal caches for pre-evaluated flags, required context
        keys, and flag indices.
        """
        with self._lock:
            config_bytes = json.dumps(config, separators=(",", ":")).encode("utf-8")
            config_ptr, config_len = self._write_to_wasm(config_bytes)
            try:
                packed = self._update_state_fn(self._store, config_ptr, config_len)
            finally:
                self._dealloc(self._store, config_ptr, config_len)

            result = self._take_result(packed)
            if not result.get("success"):
                # A rejected configuration leaves the module's flags in
                # place, so the caches stay too.
                return result

            # Populate pre-evaluated cache
            self._pre_evaluated = result.get("preEvaluated") or {}

            # Populate required context keys cache (list -> set)
            raw_keys = result.get("requiredContextKeys") or {}
            self._required_context_keys = {
                k: set(v) for k, v in raw_keys.items()
            }

            # Populate flag index cache
            self._flag_indices = result.get("flagIndices") or {}

            visible = {
                k: v
                for k, v in (result.get("flagSetMetadata") or {}).items()
                if not k.startswith("$")
            }
            self._not_found_metadata = visible or None
            self._binary_table = self._fetch_binary_table()
            self._loaded = True

            return result

    def evaluate(self, flag_key: str, context: dict) -> dict:
        """Evaluate a flag and return the full result dict."""
        with self._lock:
            return self._evaluate_locked(flag_key, context)

    def evaluate_bool(self, flag_key: str, context: dict, default: bool) -> bool:
        """Evaluate a boolean flag. Returns default on error."""
        with self._lock:
            result = self._evaluate_locked(flag_key, context)
        if result.get("errorCode") or result.get("reason") == "ERROR":
            return default
        value = result.get("value")
        if isinstance(value, bool):
            return value
        return default

    def evaluate_string(self, flag_key: str, context: dict, default: str) -> str:
        """Evaluate a string flag. Returns default on error."""
        with self._lock:
            result = self._evaluate_locked(flag_key, context)
        if result.get("errorCode") or result.get("reason") == "ERROR":
            return default
        value = result.get("value")
        if isinstance(value, str):
            return value
        return default

    def evaluate_int(self, flag_key: str, context: dict, default: int) -> int:
        """Evaluate an integer flag. Returns default on error."""
        with self._lock:
            result = self._evaluate_locked(flag_key, context)
        if result.get("errorCode") or result.get("reason") == "ERROR":
            return default
        value = result.get("value")
        if isinstance(value, (int, float)):
            return int(value)
        return default

    def evaluate_float(self, flag_key: str, context: dict, default: float) -> float:
        """Evaluate a float flag. Returns default on error."""
        with self._lock:
            result = self._evaluate_locked(flag_key, context)
        if result.get("errorCode") or result.get("reason") == "ERROR":
            return default
        value = result.get("value")
        if isinstance(value, (int, float)):
            return float(value)
        return default

    def close(self):
        """Release WASM resources."""
        with self._lock:
            if self._closed:
                return
            self._dealloc(self._store, self._context_buf_ptr, _MAX_CONTEXT_SIZE)
            self._closed = True

    # ------------------------------------------------------------------
    # Internal evaluation pipeline
    # ------------------------------------------------------------------

    def _evaluate_locked(self, flag_key: str, context: dict) -> dict:
        """Internal evaluation pipeline. Caller must hold self._lock."""
        # Fast path: pre-evaluated cache hit (static/disabled flags)
        cached = self._pre_evaluated.get(flag_key)
        if cached is not None:
            return cached

        # Every flag of the configuration has an index; unknown flags are
        # answered here, without WASM.
        flag_index = self._flag_indices.get(flag_key)
        if flag_index is None:
            return self._flag_not_found(flag_key)

        # The context, enriched with targetingKey and $flagd on the host:
        # filtered to the flag's required keys when they are known, else in
        # full. An empty context is sent as none (the module enriches it).
        context_bytes = b""
        required_keys = self._required_context_keys.get(flag_key)
        if required_keys is not None and context:
            context_bytes = self._serialize_filtered_context(
                flag_key, context, required_keys
            )
        elif context:
            # A caller's $flagd is replaced, as the module does.
            enriched = {k: v for k, v in context.items() if k != "$flagd"}
            enriched.setdefault("targetingKey", "")
            enriched["$flagd"] = {
                "flagKey": flag_key,
                "timestamp": int(time.time()),
            }
            context_bytes = json.dumps(enriched, separators=(",", ":")).encode("utf-8")

        return self._evaluate_binary(flag_index, context_bytes)

    def _flag_not_found(self, flag_key: str) -> dict:
        """The core's result for a flag the configuration doesn't have:
        FLAG_NOT_FOUND with the flag-set metadata (without $ keys), or, before
        the first configuration, its error for an evaluation without state."""
        if not self._loaded:
            return {
                "value": None,
                "reason": "ERROR",
                "errorCode": "FLAG_NOT_FOUND",
                "errorMessage": "Flag state not initialized. Call update_state first.",
            }
        result = {
            "value": None,
            "reason": "FLAG_NOT_FOUND",
            "errorCode": "FLAG_NOT_FOUND",
            "errorMessage": f"Flag '{flag_key}' not found in configuration",
        }
        if self._not_found_metadata is not None:
            result["flagMetadata"] = dict(self._not_found_metadata)
        return result

    def _fetch_binary_table(self) -> list:
        """The variant table of the current state, from the variant_table export."""
        entries = self._take_result(self._variant_table_fn(self._store))
        return [_BinaryFlag(entry) for entry in entries]

    def _read_binary_message(self) -> str:
        """The error message of the last binary result. The buffer is
        module-owned: no dealloc."""
        packed = self._binary_result_message_fn(self._store)
        ptr, length = _unpack_ptr_len(packed)
        return str(self._view[ptr : ptr + length], "utf-8")

    def _evaluate_binary(self, flag_index: int, context_bytes: bytes) -> dict:
        """Evaluate by index with the binary result: one WASM call, no result
        memory. A code that doesn't fit the table (fetched with the same
        state, so not expected) is a GENERAL error."""
        context_ptr = 0
        context_len = 0
        if context_bytes:
            self._write_to_prealloc(
                self._context_buf_ptr, _MAX_CONTEXT_SIZE, context_bytes, "Context"
            )
            context_ptr = self._context_buf_ptr
            context_len = len(context_bytes)

        code = self._eval_by_index_bin_fn(
            self._store, flag_index, context_ptr, context_len
        )
        # The call may grow memory; keep the view valid for the next write.
        self._refresh_view()
        table = self._binary_table
        if flag_index < len(table):
            result = _decode_binary_result(
                code, table[flag_index], self._read_binary_message
            )
            if result is not None:
                return result
        return {
            "value": None,
            "reason": "ERROR",
            "errorCode": "GENERAL",
            "errorMessage": f"Binary result {code & 0xFFFFFFFF:#x} does not fit the variant table",
        }

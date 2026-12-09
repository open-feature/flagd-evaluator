# Architecture

flagd-evaluator is a Rust-based feature flag evaluation engine designed to replace per-language JSON Logic implementations with a single core — one implementation to maintain, one test suite, consistent behavior across all languages. Thin wrapper libraries keep language-specific code minimal. It ships as:

- **WASM module** (~2.4MB) — for Java (Endive), Go (wazero), JavaScript, .NET, and other WASM runtimes
- **Native bindings** — Python (PyO3), with more planned
- **Rust library** — direct API for Rust consumers

The best integration strategy is chosen per language based on benchmarks. For example, Python benchmarks showed PyO3 native bindings outperform WASM via wasmtime-py, while Go (wazero) and Java (Endive) perform well with embedded WASM. Each wrapper must meet or exceed the performance of the language-native approach it replaces. Cross-language [benchmarks](BENCHMARKS.md) validate this.

## Design Principles

1. **WASM-First** — Compiled to WebAssembly for cross-language portability
2. **No External Dependencies** — Single WASM file, no JNI, no JavaScript bindings
3. **Endive Compatible** — Works with pure Java WASM runtimes (no native code)
4. **Memory Safe** — Explicit alloc/dealloc, no panics, all errors returned as JSON
5. **Size Optimized** — Aggressive compilation flags (`opt-level = "z"`, LTO, `panic = "abort"`)

## Module Organization

```
src/
├── lib.rs              # Main entry point, WASM exports (update_state, evaluate)
├── evaluation.rs       # Core flag evaluation logic, context enrichment ($flagd properties)
├── memory.rs           # WASM memory management (alloc/dealloc, pointer packing)
├── storage/            # Thread-local flag state storage
├── operators/          # Custom JSON Logic operators (registered via datalogic_rs::Operator)
│   ├── cbor.rs         # Deterministic CBOR encoding of fractional bucketing inputs
│   ├── fractional.rs   # MurmurHash3-over-CBOR consistent bucketing for A/B testing
│   └── sem_ver.rs      # Semantic version comparison (=, !=, <, <=, >, >=, ^, ~)
├── model/              # Flag configuration data structures
└── validation.rs       # JSON Schema validation against flagd schemas
```

## WASM Exports

Unless noted otherwise, WASM export functions return a **packed u64**: upper 32 bits = pointer, lower 32 bits = length. The binary result exports return an `i32` code instead (see [Binary Evaluation Result](#binary-evaluation-result)).

| Export | Signature | Description |
|--------|-----------|-------------|
| `update_state` | `(config_ptr, config_len) -> u64` | Store flag configuration, returns changed flags |
| `alloc` | `(len) -> *mut u8` | Allocate WASM memory |
| `dealloc` | `(ptr, len)` | Free WASM memory |
| `set_validation_mode` | `(mode) -> u64` | Set strict (0) or permissive (1) validation |
| `evaluate_by_index_bin` | `(flag_index, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Evaluate by the index from `flagIndices`, binary result code (no result memory) |
| `variant_table` | `() -> u64` | Variant table of the current state, for binary results (caller `dealloc`s) |
| `binary_result_message` | `() -> u64` | Error message of the last binary result (module-owned buffer, no `dealloc`) |
| `prepare_flags` | `(config_ptr, config_len) -> u64` | Compile cache: validate and parse once, return per-flag payloads and hashes |
| `eval_cached_bin` | `(hash: i64, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Compile cache: evaluate a cached flag, `CACHE_MISS` on a miss |
| `eval_compile_bin` | `(hash: i64, flag_ptr, flag_len, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Compile cache: compile a payload, cache it and evaluate |
| `clear_cache` | `() -> u32` | Compile cache: drop every compiled flag |
| `cache_len` | `() -> u32` | Compile cache: number of compiled flags |

Evaluation goes through the binary result only (#136): every wrapper evaluates through the
exports above. The Rust API (`FlagEvaluator::evaluate_flag`, used by the Python native bindings)
still returns the JSON result and is the oracle for the golden results below.

**Unknown flags.** Every flag of the configuration has an index in `flagIndices`, so a key without
one isn't in the configuration. Wrappers answer it on the host, without WASM, with the core's
result: reason and error code `FLAG_NOT_FOUND`, message `Flag '<key>' not found in configuration`
and the flag-set metadata without `$`-prefixed keys (absent when empty). Before the first
successful `update_state`, every flag gets reason `ERROR`, error code `FLAG_NOT_FOUND` and the
message `Flag state not initialized. Call update_state first.`

**Context.** The host sends the caller's context as JSON, filtered to the flag's
`requiredContextKeys` when the flag has them and in full otherwise, **without** `$flagd`; an
empty context may be sent as none (pointer and length 0). It passes the current Unix time in
seconds as the `timestamp` argument. The module always enriches the context: it adds
`$flagd.flagKey` and `$flagd.timestamp` (= `timestamp`), replacing a `$flagd` of the caller, and
`targetingKey: ""` when the context has no `targetingKey`. `requiredContextKeys` never lists
`$flagd` (keys that merely start with `$flagd`, such as `$flagdUser`, are user keys and are
sent). The module imports no host functions, so every runtime instantiates it with an empty
import object: it has no clock of its own, randomness for `ahash` seeding comes from a custom
getrandom backend (`getrandom_backend="custom"`), and `datalogic-rs` is built without its
`wasm` feature, so no wasm-bindgen shims are imported. The Python WASM tests check that the
module has no imports.

## Binary Evaluation Result

`evaluate_by_index_bin` evaluates the flag with the given index (the context contract is above:
the host filters the context and passes the timestamp; the module adds `$flagd` and
`targetingKey`) and returns the outcome as one
non-negative `i32`. Nothing is allocated for the result and nothing has to be freed: one boundary
crossing per evaluation. The host rebuilds the result from the code and a **variant table** it
fetches once per configuration. The code is implemented in `src/binary_result.rs`;
`tests/binary_result_tests.rs` checks that it rebuilds the core's JSON result.

The core computes only the code: at `update_state` (or when the compile cache compiles a flag)
it prepares a plan per flag (`BinaryPlan` in `src/evaluator.rs`) with the sorted variant names
and every outcome that doesn't depend on the context (disabled, static, the default variant,
an empty variant name). An evaluation then parses the context, runs the rule and looks the
selected name up in the sorted names: no flag lookup by key, no value, variant or metadata
copies, and an error message only when the code has one (written straight into the
`binary_result_message` buffer).

The three evaluation exports take `$flagd.timestamp` as their last argument (#135). The core
writes `$flagd` itself, so the host never serializes it: the context stays small (`$flagd` alone
is about the size of a small filtered context), the module needs no clock import, and the
enrichment lives in one place. A wrapper and its `.wasm` go together: each wrapper embeds or
ships the module it was built with.

### Bit layout

```
 31  30  29   27 26   24 23                           0
+---+---+-------+-------+------------------------------+
| 0 | M | error | reason|        variant index         |
+---+---+-------+-------+------------------------------+
```

| Bits | Field | Values |
|------|-------|--------|
| 0–23 | variant index | index into the flag's `variants` in the variant table; `0xFFFFFF` = no variant (and no value) |
| 24–26 | reason | 0 `STATIC`, 1 `DEFAULT`, 2 `TARGETING_MATCH`, 3 `DISABLED`, 4 `ERROR`, 5 `FLAG_NOT_FOUND`, 6 `FALLBACK`; 7 is not a reason (`CACHE_MISS`) |
| 27–29 | error code | 0 none, 1 `FLAG_NOT_FOUND`, 2 `PARSE_ERROR`, 3 `TYPE_MISMATCH`, 4 `GENERAL` |
| 30 | `M` (has message) | 1: the result has an `errorMessage`; read it with `binary_result_message` |
| 31 | – | always 0 |

`CACHE_MISS` = `0x07FFFFFF` (reason field 7, no variant), returned only by `eval_cached_bin`.
24 bits of variant index cover every flag a WASM host can load: 2^24 distinct variant names
take more than the 100 MB configuration limit. (Should a flag still exceed it, the result is a
`GENERAL` error with a message.) The core never returns `SPLIT`: a `fractional` rule resolves
with `TARGETING_MATCH`, as in flagd.

### Variant table

After every successful `update_state`, call `variant_table()` once. It returns (packed
pointer/length, free it with `dealloc`) a JSON array with one entry per flag index, in index
order (the `flagIndices` of the `update_state` response):

```json
[
  {"key": "my-flag", "variants": [["off", false], ["on", true]], "flagMetadata": {"team": "a"}},
  {"key": "other", "variants": [["a", {"x": 1}], ["b", null]]}
]
```

- `variants`: `[name, value]` pairs **sorted by name, byte-wise over UTF-8**. Variant index
  `i` in a code is `variants[i]`. Use the array order as given; don't re-sort (Java's and
  .NET's string order is UTF-16, which differs for characters outside the BMP).
- `flagMetadata`: the flag-set metadata (without `$`-prefixed keys) merged with the flag's
  metadata, flag keys winning. Absent when empty.
- Before the first successful `update_state` the table is `[]`.

The table is a separate export rather than a field of the `update_state` response: hosts that
don't use binary results pay nothing, and wrappers that parse the response strictly (Java's
default `ObjectMapper` fails on unknown properties) keep working.

### Rebuilding the result

Given `code` and the flag's table entry `t`:

1. `reason` = bits 24–26, `errorCode` = bits 27–29 (omitted when 0), `index` = bits 0–23.
2. `index == 0xFFFFFF`: `value` = `null`, no `variant`. Otherwise `variant` =
   `t.variants[index][0]`, `value` = `t.variants[index][1]`.
3. Bit 30 set: `errorMessage` = the UTF-8 string `binary_result_message()` points to (packed
   pointer/length into a module-owned buffer: **don't `dealloc`**; valid until the next binary
   evaluation call on the instance). Otherwise no `errorMessage`.
4. `flagMetadata` = `t.flagMetadata` when the reason is `STATIC`, `DEFAULT`,
   `TARGETING_MATCH` or `DISABLED`; none otherwise.

The result equals the core's JSON result of the same evaluation field for field. Hosts must hand
out fresh values: if a caller could mutate an object value or the metadata,
copy them (or make the table immutable) so callers can't corrupt the table.

**Which outcomes need what:**

| Outcome | Code | Extra call |
|---------|------|------------|
| `STATIC` / `DEFAULT` / `TARGETING_MATCH` with a variant | reason + index | none |
| No default variant and none selected (`DEFAULT`, `value: null`) | reason + `0xFFFFFF` | none |
| `DISABLED` (error `FLAG_NOT_FOUND`, message, metadata) | reason + error + M | `binary_result_message` |
| `ERROR`: `PARSE_ERROR` (bad context, rule error), `GENERAL` (unknown or empty variant name, missing default variant), `FLAG_NOT_FOUND` (index out of range, no state) | reason + error + M | `binary_result_message` |
| `TYPE_MISMATCH` | never returned: type checks happen in the host | – |

No outcome needs a JSON result: only error results need one extra call, for the message. Static and disabled flags are normally answered from `preEvaluated` on the host anyway.

### Compile-cache path

`eval_cached_bin(hash, ctx)` and `eval_compile_bin(hash, payload, ctx)` return the same code
layout and use the same message export. `eval_cached_bin` returns `CACHE_MISS` when `hash` isn't cached; the host then calls
`eval_compile_bin`. The table entry of a cached flag comes from its `prepare_flags` payload, which
the host already holds: `variants` in the order of the payload's `variants` object (the core
writes it sorted byte-wise over UTF-8; Go can also sort with `sort.Strings`, which compares bytes),
and `flagMetadata` = the payload's `metadata` (absent when `{}`). Parse the payload with an
order-preserving parser (Jackson, `System.Text.Json`) or sort the names byte-wise.

### Golden results, per wrapper

`tests/fixtures/evaluation-golden.jsonl` holds the core's results (`FlagEvaluator::evaluate_flag`)
for every flag of `testbed/flags/*.json`, `testbed/evaluator/flags/testkit-flags.json` and
`tests/fixtures/binary-result-edge-flags.json` (disabled flags, no default variant, null, empty,
unknown and non-string variant names, object values, metadata, non-ASCII names, rule errors),
against no context and every context in `tests/fixtures/binary-result-contexts.json`, plus one flag
key that isn't in the configuration. It is JSON Lines: a header line with the contexts, then one
result per line (`{"path", "flag", "context", "result"}`, `context` indexing the header's
`contexts`), in configuration order, then by flag key, then by context. `tests/golden_results_tests.rs` fails when the file is out
of date; regenerate it with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests` (also after
a testbed bump).

Every wrapper loads each configuration, evaluates every flag against every context through its
public API and compares the results with the golden ones field for field. Compare metadata as
maps, not as text: the core serializes it from a hash map in no fixed order. Also check that the
outcomes of the table above occurred on the binary path, so the test can't pass vacuously. See
`go/golden_results_test.go`, `java/.../GoldenResultsTest.java`, `dotnet/tests/.../GoldenResultsTests.cs`,
`js/tests/binary-result.test.ts` and `python/tests/test_wasm_evaluator.py`; at the core level,
`tests/binary_result_tests.rs` also covers malformed context JSON.

## Memory Model

Caller allocates input buffers, callee allocates result buffers. Caller must free all allocations. UTF-8 JSON strings for all inputs/outputs.

### Memory Safety Rules

1. **Never panic in WASM exports** — All errors must be returned as JSON error responses
2. **Always validate UTF-8** — Use `string_from_memory()` which returns `Result`
3. **Pointer lifetime** — WASM memory is stable within a single function call but may be reallocated between calls
4. **Safety comments required** — All `unsafe` blocks must have `// SAFETY:` comments

## Resource Limits

The evaluator enforces strict resource limits at the WASM boundary and within the Rust API to prevent resource exhaustion from adversarial or accidentally oversized inputs. All limits are defined as constants in `src/limits.rs`.

| Constant | Value | Real-world meaning |
|----------|-------|--------------------|
| `MAX_CONFIG_BYTES` | **100 MB** | ~125,000 complex flags at ~800 bytes each — covers the largest conceivable local-file deployment |
| `MAX_CONTEXT_BYTES` | **1 MB** | ~26,000 context fields at ~40 bytes each — far exceeds any realistic evaluation context |
| `MAX_REF_DEPTH` | **64** | Maximum `$ref` hops during evaluator resolution — more than any real-world chain needs |
| `MAX_JSON_DEPTH` | **128** | Maximum JSON nesting depth checked before parsing — prevents stack overflows |

### Where limits are enforced

- **Config size** (`MAX_CONFIG_BYTES`): Checked in `update_state_internal` (WASM boundary) before reading memory. A host passing an oversized `config_len` gets a JSON error without any memory access.
- **Context size** (`MAX_CONTEXT_BYTES`): Checked in `context_from_memory` (every evaluation export) before reading context bytes.
- **JSON depth** (`MAX_JSON_DEPTH`): Pre-parse byte scan in `FlagEvaluator::update_state` (see `limits::check_json_depth`). Fires before `serde_json` recursion, preventing stack overflows from adversarial nesting. Also covers YAML configs, since `update_state_from_yaml` converts to JSON first.
- **`$ref` depth** (`MAX_REF_DEPTH`): Depth counter in `resolve_refs` (see `feature_flag.rs`). Counts only `$ref` hops — JSON structural traversal does not consume the budget.

### Behavior when limits are exceeded

All limit violations return deterministic errors — no panics, no crashes:
- Config/context size violations → `{"success": false, "error": "... exceeds maximum ..."}`
- JSON depth violation → `{"success": false, "error": "JSON nesting depth exceeds ..."}`
- `$ref` depth violation → `{"success": false, "error": "$ref resolution depth limit of 64 exceeded ..."}`
- Evaluation with oversized context → reason `ERROR`, error code `PARSE_ERROR`, with a message

### WASM Build Flags

From `Cargo.toml` release profile:

```toml
[profile.release]
opt-level = "z"      # Optimize for size
lto = true           # Link-time optimization
codegen-units = 1    # Single codegen unit for better optimization
strip = true         # Strip symbols
panic = "abort"      # Remove panic unwinding infrastructure
```

Always build WASM with `--no-default-features` to exclude unnecessary dependencies.

## Context Enrichment

The evaluator automatically injects standard `$flagd` properties into the evaluation context (see [flagd provider spec](https://flagd.dev/reference/specifications/providers/#in-process-resolver)):

| Property | Description |
|----------|-------------|
| `$flagd.flagKey` | The flag being evaluated |
| `$flagd.timestamp` | Unix timestamp (seconds) at evaluation time |
| `targetingKey` | Defaults to empty string if not provided |

### Context Filtering

On `update_state`, the evaluator derives each targeting flag's required context keys from
its compiled rule (`extract_required_context_keys` in `src/evaluator.rs`) and returns them as
`requiredContextKeys`. WASM hosts serialize only those keys; the native Rust API
(`evaluate_flag`, `evaluate_flag_ref`, typed variants) applies the same filter before
enrichment. A flag gets no key list, and is evaluated against the full context, when its keys
cannot be determined statically: whole-context reads (`{"var": ""}`), paths computed at runtime
(`{"var": {"var": "which"}}`), non-literal `missing`/`missing_some` key lists, or unknown custom
operators.

## Custom Operators

Two custom operators are implemented in `src/operators/` and registered via `datalogic_rs::Operator` in `src/operators/mod.rs`. See the [flagd custom operations spec](https://flagd.dev/reference/specifications/custom-operations/) for full details.

The `starts_with` and `ends_with` string-matching operators are **built into `datalogic-rs`** and require no custom implementation in this repository.

## Validation

Uses the `boon` crate to validate flag configs against [flagd-schemas](https://github.com/open-feature/flagd-schemas):
- **Strict** (default): Reject invalid configs
- **Permissive**: Accept with warnings (for legacy compatibility)

## Flag State Management

Thread-local storage for flag configurations (`src/storage/mod.rs`). `update_state` detects and reports changed flags (added, removed, or mutated).

## Error Handling

**JSON Logic evaluation** (lib.rs):
```rust
match logic.evaluate_json(&rule_str, &data_str) {
    Ok(result) => EvaluationResponse::success(result),
    Err(e) => EvaluationResponse::error(format!("{}", e)),
}
```

**Flag evaluation** returns `EvaluationResult` with standardized error codes:

| Error Code | Meaning |
|------------|---------|
| `FLAG_NOT_FOUND` | Flag key not in configuration |
| `PARSE_ERROR` | JSON parsing or rule evaluation error |
| `TYPE_MISMATCH` | Resolved value doesn't match expected type |
| `GENERAL` | Other errors |

Resolution reasons: `STATIC`, `DEFAULT`, `TARGETING_MATCH`, `DISABLED`, `ERROR`, `FLAG_NOT_FOUND`

## Common Workflows

### Adding a New Custom Operator

1. Create new file in `src/operators/` (e.g., `my_operator.rs`)
2. Implement `datalogic_rs::Operator` trait
3. Register in `src/operators/mod.rs` via `create_evaluator()`
4. Add tests in both unit tests and `tests/integration_tests.rs`
5. Document in README.md under "Custom Operators"

### Modifying Flag Evaluation Logic

1. Primary logic is in `src/evaluation.rs`
2. Context filtering (to the flag's required keys) and enrichment happen in `build_eval_context()` in `src/evaluator.rs`
3. State retrieval uses thread-local storage via `get_flag_state()`
4. Always maintain backward compatibility with the flagd provider specification
5. Test with targeting rules, disabled flags, and missing flags

### Memory Management Changes

1. All WASM-facing functions must use packed u64 returns
2. Use `string_to_memory()` to allocate and pack results
3. Use `string_from_memory()` to read inputs (handles UTF-8 validation)
4. Document caller responsibilities in function doc comments
5. Test with the Java example in `examples/java/`

## Cross-Language Integration

This WASM module is embedded in multiple language providers. The general integration pattern:

1. Load WASM module
2. Get function exports (`alloc`, `dealloc`, `update_state`, `evaluate_by_index_bin`, `variant_table`, `binary_result_message`)
3. For each call that passes JSON (`update_state`, `variant_table`, the context):
   - Allocate memory for inputs using `alloc()`
   - Write UTF-8 encoded JSON strings to WASM memory
   - Call evaluation function with pointers and lengths
   - Unpack returned u64 (`ptr = upper 32 bits`, `len = lower 32 bits`)
   - Read result JSON from WASM memory
   - Free all allocations using `dealloc()`

**Memory lifecycle**: Host application owns all memory allocation/deallocation decisions. WASM module only allocates result memory internally.

See `examples/java/FlagdEvaluatorExample.java` for a complete Java (Endive) integration example. See `python/README.md` for native Python bindings via PyO3.

## Dependencies

### Production

| Crate | Version | Purpose |
|-------|---------|---------|
| `datalogic-rs` | 4.0 | JSON Logic implementation |
| `serde`, `serde_json` | — | JSON serialization (no_std compatible with alloc) |
| `boon` | 0.6 | JSON Schema validation |
| `murmurhash3` | — | Hash function for fractional operator |
| `ahash` | — | Hash table implementation (SIMD disabled for the WASM build, see `.cargo/config.toml`) |
| `getrandom` | — | Random number generation for WASM |

### Dev

| Crate | Purpose |
|-------|---------|
| `cucumber` | Gherkin/BDD testing |
| `tokio` | Async runtime for tests |

# Architecture

flagd-evaluator is a Rust feature flag evaluation engine that replaces per-language JSON Logic implementations with a single core: one implementation, one test suite, the same behavior in every language. It ships as:

- **WASM modules** (`flagd_evaluator.wasm`, and `flagd_validator.wasm` for schema validation): for Java ([Endive](https://github.com/bytecodealliance/endive)), Go ([wazero](https://wazero.io/)), .NET ([Wasmtime](https://github.com/bytecodealliance/wasmtime-dotnet)) and JavaScript (Node.js `WebAssembly`)
- **Native bindings**: Python (PyO3)
- **Rust library**: `FlagEvaluator`, for Rust consumers

The integration per language is chosen by benchmark (see [BENCHMARKS.md](BENCHMARKS.md)); Python uses native bindings because they beat WASM through wasmtime-py by a wide margin. Java has two artifacts with the same package and API, one per Endive backend, because neither wins everywhere (#384, #388): `flagd-evaluator-java-redline` runs the modules as Redline (Cranelift) native code, built at build time for six platforms, with the generated JVM bytecode as the fallback; `flagd-evaluator-java-bytecode` runs only the generated JVM bytecode (functions split into JIT-sized methods, linear memory in a `byte[]`) and has no native code. Both compile the same Java sources (`java/src`) with their own `WasmRuntime`; switching is a dependency change.

## Design Principles

1. **Two WASM modules, no imports**: the evaluator module serves every pool instance and carries no schema validator; the validator module validates and is compiled only when a mode needs it (see [Validation](#validation)). Neither imports host functions, so every runtime instantiates them with an empty import object. No JNI, no wasm-bindgen.
2. **Pure runtimes**: works with pure-Java (Endive) and pure-Go (wazero) runtimes; no SIMD instructions (`-simd128` in `.cargo/config.toml`).
3. **Few boundary crossings**: the host answers static, disabled and unknown flags itself and sends only the context keys a flag reads; a targeting evaluation is one call returning one `i32`.
4. **Errors as values**: exports return JSON error responses or binary error codes; `unsafe` blocks carry `// SAFETY:` comments.
5. **Reproducible builds**: `scripts/build-wasm.sh` and the pinned toolchain in `rust-toolchain.toml` produce byte-identical modules on every machine; CI checks the committed copies against one build.

## Module Organization

```
src/
├── lib.rs              # WASM exports, the per-instance FlagEvaluator, context reading
├── evaluator.rs        # FlagEvaluator: state, update_state, lean load_flags, evaluation, BinaryPlan, context filtering
├── binary_result.rs    # Binary result code layout and variant table entries
├── compile_cache.rs    # Compile cache: prepare_flags, eval_cached_bin / eval_compile_bin, per-instance cache
├── memory.rs           # alloc/dealloc, pointer/length packing, reading strings from memory
├── limits.rs           # Size and depth limits
├── model/              # Flag configuration (FeatureFlag, $ref resolution, UpdateStateResponse)
├── operators/          # Custom operators (registered via datalogic_rs::CustomOperator)
│   ├── cbor.rs         # Deterministic CBOR encoding of fractional bucketing inputs
│   ├── common.rs       # starts_with, ends_with
│   ├── fractional.rs   # MurmurHash3-over-CBOR consistent bucketing
│   ├── resolve.rs      # resolve: a terminal result with a rule reason and metadata
│   └── sem_ver.rs      # Semantic version comparison (=, !=, <, <=, >, >=, ^, ~)
├── types.rs            # EvaluationResult, ResolutionReason, ErrorCode
├── validation.rs       # JSON Schema validation against the flagd schemas (boon)
└── yaml.rs             # YAML configuration support
```

## Flag State

Each WASM instance holds one `FlagEvaluator` (a `RefCell` singleton in `lib.rs`; WASM is
single-threaded). `load_flags` validates and parses the configuration (JSON, or YAML when it
doesn't start with `{`) and replaces the state. Concurrency is the host's job: the wrappers pool
instances (see their READMEs). The compile cache, the default mode of the Go, Java and .NET
wrappers, keeps no flag state in the instance, only compiled flags (see
[Compile-cache path](#compile-cache-path)); the stateful mode of Go, Java and .NET, the JS
wrapper and the Python WASM evaluator use `load_flags_since` (see
[Incremental load](#incremental-load)).

**Lean state.** The instance keeps only what evaluating by index reads: one `BinaryPlan` per flag
(sorted variant names, the context-independent outcomes, the compiled rule) and whether a
configuration is loaded. `load_flags` makes one pass over the flags in index order: per flag it
builds the plan, writes the flag's entry of the response into one buffer and drops the parsed
flag, so the configuration's variants, metadata and rule text are never kept in the instance
(#309). Identical rules are compiled once per load and shared. The Rust API (`FlagEvaluator`,
used by the Python native bindings, the tests and `prepare_flags`) keeps the full parsed state.

The `load_flags` response:

```json
{"success": true,
 "flags": [
   {"key": "my-flag", "hash": "8c3f0a5d2e1b4c77", "variants": [["off", false], ["on", true]],
    "flagMetadata": {"team": "a"}, "requiredContextKeys": ["email"]},
   {"key": "static", "hash": "…", "variants": [["a", 1]], "preEvaluated": {"value": 1, "variant": "a", "reason": "STATIC"}}
 ],
 "flagSetMetadata": {"version": "1"}}
```

| Field | Content |
|-------|---------|
| `success`, `error` | Outcome; a rejection is `{"success": false, "error": …}` and the loaded state keeps serving |
| `flags` | One entry per flag, sorted by key: a flag's **index** for `evaluate_by_index_bin` is its position |
| `flags[].hash` | The flag's definition hash (16 hex digits), the same as `prepare_flags`' `hashes` |
| `flags[].variants`, `flags[].flagMetadata` | The flag's [variant table](#variant-table) entry |
| `flags[].preEvaluated` | The result of a static or disabled flag, for the host to answer without WASM |
| `flags[].requiredContextKeys` | The context keys the flag's rule reads (absent: send the full context) |
| `flags[].requiredContextKeysOf` | Instead of `requiredContextKeys` when an earlier entry of this response lists the same keys: that entry's position in `flags` (not its flag index; they differ in an incremental response). Each distinct list is written once (#365); hosts share one context plan per list |
| `flagSetMetadata` | The configuration's top-level `metadata` (absent when empty) |

The response has no changed flags: hosts compute `changedFlags` themselves, in both modes, from
the hashes: the flags added, removed, or whose hash differs from the configuration that was
serving (every flag on the first load), sorted by Unicode code point, which is the byte order of
the UTF-8 keys: the same order in every wrapper (Java, .NET and JS compare code points, not their
default UTF-16 order). A rejected update keeps the hashes of the configuration still serving. The
hash is 64-bit FNV-1a, not collision-resistant: a collision would hide a change, which assumes
trusted configuration sources.

### Incremental load

An update after the first loads only the flags that changed (#330), with the result of a whole
load. It reuses [the incremental prepare's](#compile-cache-path) reuse tokens: a 128-bit hash of a
flag's key and source text, every other top-level member's source text, the validation mode and
the crate version, plus the flag's `$ref` cost. A flag whose token is known is kept as it is
loaded; the others (changed or new) are validated, parsed and compiled from the configuration
with only them as its flags, under the whole configuration's `$ref` budget less the kept flags'
cost. The two sorted flag lists are then merged.

- **Rust API (Python native).** `FlagEvaluator::update_state` keeps a token per flag (24 bytes)
  and loads incrementally when it can: the kept flags keep their parsed and compiled state, and
  `changed_flags` is the loaded flags that are new or differ plus the removed ones, as a whole
  load reports them. It loads the whole configuration when nothing is reused (the first load, a
  changed top-level member or validation mode), the configuration does not split, the
  configuration with only the changed flags is over half of the whole (the changed flags are
  parsed while the state they replace is held, where a whole load frees it first), the changed
  flags are rejected (for the whole configuration's error) or run out of the shared `$ref`
  budget. `update_state_delta` is the same load with a response for a host that keeps the
  response's caches (the Python wrapper): after an incremental load, a `StateDelta` names the
  flags loaded and removed, and the response's `pre_evaluated` and `required_context_keys`
  hold the loaded flags' entries only (`flag_indices` all of them, when the set of keys
  changed).
- **WASM (`load_flags_since`).** The instance keeps no tokens: instance memory is copied into
  every pool instance. The host keeps them, one 24-byte record per flag in index order, and
  sends them as `known`; a record's position is the index of the plan it reuses. After a
  successful load, `take_load_tokens` hands over the records of the response's flags (a packed
  pointer and length the host frees; 0 when there are none). They are kept apart from the
  response so its buffer stays the size `load_flags` reserves for it, and the host takes them
  before it snapshots the instance.
  - Without records it is `load_flags` (and its tokens; none for a configuration no load can
    reuse). Hosts run it in a fresh instance (the loader image), as before.
  - With records it runs in an instance that holds those flags: a copy of the current
    generation. It drops the plans of the flags not kept before it loads the changed ones, so
    their memory is reused, and merges the plans in place (a new vector of every plan would
    take the large free block the next load's configuration needs); from there a refusal
    leaves the copy with nothing loaded, and the host discards it. The response holds the loaded flags' entries in their index order, plus
    `"incremental": true`, `"stale"` (indices of the flags held that are not kept: changed or
    removed), `"at"` (the new index of each entry) and `"count"` (the number of flags), and a
    token per entry. The kept flags take the other indices, in their order; the
    flag-set metadata is unchanged. The host merges its caches the same way and computes
    `changedFlags` from the hashes, as for a whole load.
  - It refuses, loading nothing, with `{"success": false, "reload": true, "error": …}` when the
    load can't be incremental: the records aren't the loaded flags', nothing is reused, the
    configuration with only the changed flags is over half of the whole (its load would need
    most of a whole load's memory on top of the state held), the changed flags are rejected or
    run out of the shared budget. The host then loads the whole configuration in a fresh
    instance. A host that doesn't know `reload` reads a rejection.
  - `load_flags_since_possible(config, known) -> i32` answers, in any instance, whether the
    load would load (1) or refuse at once (0: nothing reused, most of the configuration
    changed). The hosts ask it before they copy the current generation, so an update that
    loads whole copies nothing for nothing: Go, Java, .NET and Python WASM in a throwaway
    instance spawned from the loader image, JS (single-threaded) in the serving instance,
    which the update replaces.
    Not in the whole load's own instance: the question's garbage would raise its image, by 41
    pages for 20,000 flags shrinking to 2,000.
  - WASM memory never shrinks, so a copy keeps the size of the generation it was made from.
    The hosts (the stateful mode of Go, Java and .NET, JS, Python WASM) bound it, before they
    copy the memory: below 3/4 of the last whole load's flag count the update loads the whole
    configuration, and otherwise the copy's memory may not exceed the last whole load's image,
    scaled up above the loader image for flags added since. A generation's image is so at
    most a whole load's of 4/3 of its flags; in the sync-cost benchmark it stays at the whole
    load's size.

The tokens hash source text: a flag whose text changes in whitespace or key order only is loaded
again, with the same result, and so is a flag whose `$ref` resolution stopped at a limit (it has
no token). Flags that share a rule share one compiled rule within a load; a loaded flag does not
share with a kept one, so an incremental generation can hold a rule twice until the next whole
load. In the WASM hosts the memory bound turns that drift into a whole load now and then (Go's
`TestSyncDrift`: with every rule shared by 100 flags (1k) or 2,000 flags (20k), 200 syncs of
1% of the flags each loaded whole about every 48th sync at 1k flags and never at 20k, and the
image stayed at the whole load's size); the native evaluator has no such bound, and holds at
most one copy of a rule per flag (no sharing): in the Python sync-cost benchmark its RSS rose
by about 2 MiB (1k flags) and 8 MiB (20k) over the first 100 such syncs, then stayed level.

## WASM Exports

Exports returning `u64` return a packed pointer (upper 32 bits) and length (lower 32 bits) of a
UTF-8 JSON string the caller frees with `dealloc`, except `binary_result_message` and the batch
exports, which return module-owned buffers. The
evaluation exports return a binary result code (see [Binary Evaluation Result](#binary-evaluation-result)).

| Export | Signature | Description |
|--------|-----------|-------------|
| `alloc` | `(len) -> ptr` | Allocate WASM memory |
| `dealloc` | `(ptr, len)` | Free WASM memory |
| `load_flags` | `(config_ptr, config_len) -> u64` | Load a configuration, return the response above |
| `load_flags_since` | `(config_ptr, config_len, known_ptr, known_len) -> u64` | `load_flags` with reuse tokens: loads only the changed flags (see [Incremental load](#incremental-load)) |
| `load_flags_since_possible` | `(config_ptr, config_len, known_ptr, known_len) -> i32` | Whether `load_flags_since` with these tokens would load rather than refuse at once (see [Incremental load](#incremental-load)) |
| `take_load_tokens` | `() -> u64` | The reuse token records of the last successful `load_flags_since` (24 bytes per flag), packed ptr/len for the host to free; 0 when none |
| `take_load_reduced` | `() -> u64` | The configuration the last successful incremental `load_flags_since` or `prepare_flags_since` loaded (the changed flags and everything that is not a flag), JSON text as packed ptr/len for the host to free; 0 after a whole one. A Strict host validates it with the validator module (see [Validation](#validation)); every host takes it before it snapshots the instance |
| `evaluate_by_index_bin` | `(flag_index, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Evaluate by a flag's index (its position in `load_flags`' `flags`) |
| `binary_result_message` | `() -> u64` | Message of the last binary result: its error message, or its `resolve` extras (module-owned buffer, no `dealloc`) |
| `prepare_flags` | `(config_ptr, config_len) -> u64` | Compile cache: validate and parse a configuration (JSON or YAML) once, return per-flag payloads and hashes |
| `prepare_flags_since` | `(config_ptr, config_len, known_ptr, known_len) -> u64` | Compile cache, incremental: `prepare_flags` for a host holding earlier results; prepares only the changed flags (see [Incremental prepare](#incremental-prepare)) |
| `eval_cached_bin` | `(hash: i64, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Compile cache: evaluate a cached flag, `CACHE_MISS` on a miss |
| `eval_compile_bin` | `(hash: i64, flag_ptr, flag_len, ctx_ptr, ctx_len, timestamp: i64) -> i32` | Compile cache: compile a payload, cache it and evaluate |
| `clear_cache` | `() -> u32` | Compile cache: drop every compiled flag, return how many there were |
| `forget_cached` | `(hashes_ptr, hashes_len) -> u32` | Compile cache: drop the compiled flags of the given hashes (little-endian `u64`s), return how many were cached |
| `cache_len` | `() -> u32` | Compile cache: number of compiled flags |
| `cache_bytes` | `() -> u32` | Compile cache: estimated compiled size in bytes (each flag, plus each distinct rule once; saturates) |
| `eval_cached_batch_bin` | `(hashes_ptr, hashes_len, ctx_ptr, ctx_len, timestamp: i64) -> u64` | Compile cache: evaluate the cached flags of the given hashes (little-endian `u64`s) against one context; batch output (module-owned buffer, no `dealloc`) |
| `evaluate_by_index_batch_bin` | `(indices_ptr, indices_len, ctx_ptr, ctx_len, timestamp: i64) -> u64` | Evaluate the flags of the given indices (little-endian `u32`s) against one context; batch output (module-owned buffer, no `dealloc`) |

Wrappers evaluate only through these exports. The Rust API (`FlagEvaluator::evaluate_flag` and
the typed variants, used by the Python bindings) returns an `EvaluationResult` and is the oracle
for the golden results below.

**Unknown flags.** Every flag of the configuration has an entry in `load_flags`' `flags`, so a key
without one isn't in the configuration. Wrappers answer it on the host, without WASM, with the core's
result: reason `ERROR`, error code `FLAG_NOT_FOUND`, message `Flag '<key>' not found in configuration`
and the flag-set metadata without `$`-prefixed keys (absent when empty). Before the first
successful `load_flags`, every flag gets reason `ERROR`, error code `FLAG_NOT_FOUND` and the
message `Flag state not initialized. Load a flag configuration first.`

**Context.** The host sends the caller's context as JSON, filtered to the flag's
`requiredContextKeys` when the flag has them and in full otherwise, **without** `$flagd`; an
empty context may be sent as none (pointer and length 0). It passes the current Unix time in
seconds as the `timestamp` argument. The module enriches the context as the
[flagd provider spec](https://flagd.dev/reference/specifications/providers/#in-process-resolver)
requires: it adds `$flagd.flagKey` and `$flagd.timestamp` (= `timestamp`), replacing a `$flagd`
of the caller. It adds no default `targetingKey`: a context without one is evaluated without one,
as in flagd and the other providers ([#280](https://github.com/open-feature/flagd-evaluator/issues/280)).
`requiredContextKeys` never lists `$flagd` (keys that merely start with `$flagd`, such as
`$flagdUser`, are user keys and are sent).

**Required context keys.** `load_flags` derives each targeting flag's keys from its compiled
rule (`extract_required_context_keys` in `src/evaluator.rs`). A flag gets no key list, and is
evaluated against the full context, when its keys can't be determined statically: whole-context
reads (`{"var": ""}`), paths computed at runtime (`{"var": {"var": "which"}}`), non-literal
`missing`/`missing_some` key lists, or unknown operators. The Rust API applies the same filter.

**No imports.** The module has no clock (the host passes the timestamp); `ahash` seeding uses a
custom getrandom backend that fills zeros (`getrandom_backend="custom"`, `__getrandom_v03_custom`
in `lib.rs`); `datalogic-rs` is built without default features, so no wasm-bindgen shims are
imported. Every runtime instantiates the module without imports, so a module that imported
something would fail to instantiate, and every wrapper's tests check that the module has no
imports (Java `WasmRuntimeTest`, JS `wasm-runtime.test.ts`, .NET `WasmRuntimeTests`, Python).

### Validator module exports

`flagd_validator.wasm` exports only `memory`, `alloc`, `dealloc` and:

| Export | Signature | Description |
|--------|-----------|-------------|
| `validate_flags` | `(config_ptr, config_len) -> u64` | Validate a configuration (JSON or YAML) against the schema: `{"valid", "errors": [{"path", "message"}]}`, packed ptr/len for the host to free; a load limit is one error with an empty path |

The Rust API with default features (and the Python native bindings) has both halves, plus
`set_validation_mode` in a WASM build with both features; the committed modules have one each.

## Binary Evaluation Result

`evaluate_by_index_bin` evaluates the flag with the given index (context contract
[above](#wasm-exports)) and returns the outcome as one non-negative `i32`. Nothing is allocated for the result and nothing has to be freed: one boundary
crossing per evaluation. The host rebuilds the result from the code and a **variant table** it
fetches once per configuration. The code is implemented in `src/binary_result.rs`;
`tests/binary_result_tests.rs` checks that it rebuilds the core's JSON result.

The core computes only the code: at `load_flags` (or when the compile cache compiles a flag)
it prepares a plan per flag (`BinaryPlan` in `src/evaluator.rs`) with the sorted variant names
and every outcome that doesn't depend on the context (disabled, static, the default variant,
an empty variant name). An evaluation then parses the context, runs the rule and looks the
selected name up in the sorted names: no flag lookup by key, no value, variant or metadata
copies, and a message only when the code has one (written straight into the
`binary_result_message` buffer).

The three evaluation exports take `$flagd.timestamp` as their last argument. The core
writes `$flagd` itself, so the host never serializes it: the context stays small (`$flagd` alone
is about the size of a small filtered context), the module needs no clock import, and the
enrichment lives in one place. A wrapper and its `.wasm` go together: each wrapper embeds or
ships the module it was built with.

### Evaluation flow

What happens on the host for one `EvaluateFlag(key, context)` of the Go wrapper (`evaluateFlagInto`
in `go/evaluate.go`), the reference for the others. Only the last steps enter WASM:

```mermaid
flowchart TD
    S["evaluateFlagInto"] --> C{"closed?"}
    C -->|yes| ER["ERROR GENERAL"]
    C -->|no| P{"in preEvaluated?"}
    P -->|yes| H1["host answer: STATIC or DISABLED"]
    P -->|no| K{"key in snapshot?"}
    K -->|no| H2["host answer: FLAG_NOT_FOUND"]
    K -->|yes| G["pool.get"]
    G -->|fails| ER3["ERROR GENERAL"]
    G --> IM{"stateful and image differs?"}
    IM -->|yes| RG["pool.put, reload snapshot"]
    RG --> G
    IM -->|no| X["serializeContext"]
    X -->|not serializable or over 1 MB| ER2["ERROR INVALID_CONTEXT"]
    X --> M{"mode"}
    M -->|stateful| I["evaluate_by_index_bin"]
    M -->|compile cache| T["tidyCache"]
    T --> EC["eval_cached_bin"]
    EC --> Q{"CACHE_MISS?"}
    Q -->|yes| EP["eval_compile_bin"]
    Q -->|no| D
    I --> D["decodeBinaryOrError"]
    I -->|trap| ER3
    EC -->|trap| ER3
    EP -->|trap| ER3
    EP --> D
    D --> PT["pool.put"]
    PT --> R["EvaluationResult"]
```

- **Host answers** read the current snapshot (`e.cache.Load`, one atomic load) and never take an
  instance: `preEvaluated` holds the static and disabled flags (and the context-independent ones in
  compile-cache mode), and a key the snapshot does not know (`cacheFlags` in compile-cache mode,
  `flagIndex` in stateful mode) is `FLAG_NOT_FOUND`, also before the first configuration.
  A closed evaluator answers `ERROR`/`GENERAL` first, also for those flags.
- **The generation check** is stateful mode's: if an update completed between the snapshot load and
  the `pool.get`, the instance is of another image than the snapshot. The instance goes back, the
  snapshot is loaded again, and the host answers and the flag index are looked up in it again. In
  compile-cache mode every generation has the same image, so the check never fires.
- **`serializeContext`** writes the context into the instance's scratch buffer, filtered to the
  flag's `requiredContextKeys` when it has them (the full context otherwise), without `$flagd`;
  an empty context is sent as none.
- **`tidyCache`** (compile-cache mode) applies the [forget log](#compile-cache-path) to the
  instance before it is used. `eval_compile_bin` gets the flag's payload and the same context;
  `noteCompiled` then records a hash compiled from a snapshot an update has replaced meanwhile.
- **`decodeBinaryOrError`** rebuilds the result from the `i32` code and the flag's variant table,
  and reads `binary_result_message` only when bit `M` is set
  ([Rebuilding the result](#rebuilding-the-result)).
- **`pool.put`** runs on every exit after `pool.get` and retires an instance that trapped. A trap
  or a failed write is an `ERROR`/`GENERAL` result, never a thrown error.

Inside the module, the evaluation exports (`src/lib.rs`, `src/compile_cache.rs`,
`src/evaluator.rs`) run these steps in this order:

1. **Loaded check, `evaluate_by_index_bin` only.** With no configuration loaded (`is_loaded`) the
   code is `FLAG_NOT_FOUND` with the no-state message. `eval_cached_bin` has no such check: it
   reads the instance's compile cache, which `load_flags` does not touch.
2. **`context_from_memory`.** A context over 1 MB is `INVALID_CONTEXT`, and one that is not UTF-8
   is `PARSE_ERROR`. This runs before the flag is looked up, so such a context is reported even
   for an unknown flag. (`eval_compile_bin` first checks its payload's size and UTF-8.)
3. **The plan.** `evaluate_by_index_bin` takes `binary_plans[index]`, and `FLAG_NOT_FOUND` when
   there is none. `eval_cached_bin` takes the plan of the hash, and returns `CACHE_MISS` (a code
   that is not a result) on a miss. `eval_compile_bin` compiles its payload, caches the plan under
   the hash and evaluates it, so it has no lookup.
4. **`parse_context`**, for every plan: invalid JSON is `PARSE_ERROR`. This comes after the lookup,
   so an unknown index with malformed JSON is `FLAG_NOT_FOUND`.
5. **The rule.** A `Fixed` plan (disabled, static, or an error found at load) answers with its
   stored code. For a `Targeting` plan `enrich_data` adds `$flagd.flagKey` and `$flagd.timestamp`
   (the `timestamp` argument), the rule runs, and its result becomes the code: `null` is the
   default outcome, a variant name is its index in the sorted names, and a name that is not one is
   a `GENERAL` error.

A message, if the code has one, is written to the `binary_result_message` buffer.

**Where the wrappers differ.**

| Wrapper | Difference |
|---------|------------|
| Java | Same steps. A closed evaluator throws `IllegalStateException` instead of returning an `ERROR` result. In stateful mode an instance of another generation answers from its own generation's snapshot instead of going back |
| .NET | Same steps. In compile-cache mode the context is serialized before an instance is taken, so none is held meanwhile; a `WasmtimeException` retires the instance |
| JS, Python (WASM) | One instance, no pool and no compile cache: stateful path only, under a lock in Python. A trap, or memory grown past twice the snapshot, respawns the instance from the snapshot |
| Python (native) | No WASM and no `i32` code: the core's `FlagEvaluator` returns the `EvaluationResult` directly, after the same pre-evaluated, key and context-filter steps in the binding |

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
| 24–26 | reason | 0 `STATIC`, 1 `DEFAULT`, 2 `TARGETING_MATCH`, 3 `DISABLED`, 4 `ERROR`, 5 `FALLBACK`; 6 is unassigned; 7 is not a reason (`CACHE_MISS`) |
| 27–29 | error code | 0 none, 1 `FLAG_NOT_FOUND`, 2 `PARSE_ERROR`, 3 `TYPE_MISMATCH`, 4 `GENERAL`, 5 `INVALID_CONTEXT`; 6 and 7 are unassigned |
| 30 | `M` (has message) | 1: the result has a message; read it with `binary_result_message`. With an error code it is the `errorMessage`; without one it is the result's **extras** (see below) |
| 31 | – | always 0 |

`CACHE_MISS` = `0x07FFFFFF` (reason field 7, no variant), returned only by `eval_cached_bin`.
24 bits of variant index cover every flag a WASM host can load: 2^24 distinct variant names
take more than the 100 MB configuration limit. (Should a flag still exceed it, the result is a
`GENERAL` error with a message.) The core itself never returns `SPLIT`: a `fractional` rule
resolves with `TARGETING_MATCH`, as in flagd, unless a `resolve` in the bucket gives a reason.

**Extras.** A `resolve` targeting result with a rule reason and/or rule metadata (see
[Custom Operators](#custom-operators)) sets `M` with error code 0. The message is then UTF-8 JSON:

```json
{"reason":"ALLOWLIST","metadata":{"details":"customer-a allowlist"}}
```

Both members are optional, and at least one is present. `metadata` holds only the rule's pairs
(reserved keys already dropped). The reason field keeps the **base** reason, the one the
equivalent plain result has: `TARGETING_MATCH` for a variant, `DEFAULT` for `null` with a default
variant, `FALLBACK` for `null` without one. No other successful result sets `M` (a disabled flag
has error `FLAG_NOT_FOUND`), so `M` with error 0 always means extras. A `resolve` with neither a
reason nor metadata has exactly the code of the plain result.

### Variant table

Each entry of `load_flags`' `flags` carries its flag's part of the table, so the table is the
`flags` array in index order:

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
- Before the first successful `load_flags` the table is `[]`.

The Rust API's `FlagEvaluator::variant_table()` gives the same table for its full state.

### Rebuilding the result

Given `code` and the flag's table entry `t`:

1. `reason` = bits 24–26, `errorCode` = bits 27–29 (omitted when 0), `index` = bits 0–23.
2. `index == 0xFFFFFF`: `value` = `null`, no `variant`. Otherwise `variant` =
   `t.variants[index][0]`, `value` = `t.variants[index][1]`.
3. Bit 30 set and error code non-zero: `errorMessage` = the UTF-8 string
   `binary_result_message()` points to (packed pointer/length into a module-owned buffer:
   **don't `dealloc`**; valid until the next binary evaluation call on the instance). Otherwise
   no `errorMessage`.
4. `flagMetadata` = `t.flagMetadata` when the reason is `STATIC`, `DEFAULT`,
   `TARGETING_MATCH`, `DISABLED` or `FALLBACK`; none otherwise.
5. Bit 30 set and error code 0: parse the message as the extras JSON. Its `reason`, if present,
   replaces the reason as is: a host that reports the core's `FALLBACK` as `DEFAULT` maps the
   base reason only, never a rule's reason. Its `metadata`, if present, is merged over a copy of
   `t.flagMetadata` (rule keys winning) and becomes the result's `flagMetadata`.

The result equals the core's JSON result of the same evaluation field for field. Hosts must hand
out fresh values: if a caller could mutate an object value or the metadata,
copy them (or make the table immutable) so callers can't corrupt the table.

**Which outcomes need what:**

| Outcome | Code | Extra call |
|---------|------|------------|
| `STATIC` / `DEFAULT` / `TARGETING_MATCH` with a variant | reason + index | none |
| No default variant and none selected (`FALLBACK`, `value: null`) | reason + `0xFFFFFF` | none |
| `resolve` with a rule reason and/or metadata (variant or none) | base reason + index + M | `binary_result_message` (extras) |
| `DISABLED` (no error, no variant, `value: null`, metadata); answered on the host from `preEvaluated` in practice | reason + `0xFFFFFF` | none |
| `ERROR`: `PARSE_ERROR` (unreadable context, rule error), `INVALID_CONTEXT` (context over 1 MB), `GENERAL` (unknown or empty variant name, missing default variant), `FLAG_NOT_FOUND` (index out of range, no state) | reason + error + M | `binary_result_message` |
| `TYPE_MISMATCH` | never returned: type checks happen in the host | – |

No outcome needs a JSON result: only error results and `resolve` results with extras need one
extra call, for the message. Static and disabled flags are normally answered from `preEvaluated` on the host anyway.

### Compile-cache path

In compile-cache mode (the default in the Go, Java and .NET wrappers) the host keeps the flag
state and the instances only compile. The host
calls `prepare_flags` once per configuration, JSON or YAML detected as in `load_flags`: it returns
`success`/`error`, `preEvaluated` and `requiredContextKeys` (each by flag key), `flagSetMetadata`, plus `cacheFlags`, `{flagKey: {hash, payload}}` for every
targeting flag, and `hashes`, a definition hash per flag the host compares to compute
`changedFlags`. A payload is self-contained (variants, default variant, merged metadata, the
targeting rule with `$ref`s resolved) and `hash` is its 64-bit FNV-1a hash, so a stale hit is
impossible. The payload's rule is the parse's canonical text (sorted keys, `$ref`s resolved),
written as is: the text the stateful evaluator compiles, so an instance compiles the same rule
(#365; before, it was datalogic's printed form of the compiled rule, which folds constants and
loses some values, such as an overflow to infinity printed as `null`). Each instance keeps its own `hash → compiled flag` cache (`src/compile_cache.rs`),
filled on first use; the wrappers clear it with `clear_cache` after a configuration change (Go
and .NET and Java: forget the changed flags' hashes instead, see below) and bound its size.

Flags whose payloads carry the same targeting text share one compiled rule in an instance
(#344): the cache keeps the compiled rules by a 128-bit hash of their canonical text (sorted
keys, `$ref`s resolved; two SipHash passes, faster in WASM than FNV-1a's 128-bit multiply) and
the text's length, each flag's plan holds its rule, and a rule is dropped with the last cached
flag that holds it. A key held by a text of another length is a collision: that flag compiles
its own rule, unshared. Two texts of the same length whose 128-bit hashes collide would share a
rule; the risk is accepted, as for the payload hash (the configuration is trusted input). A
compiled rule depends on its text only (`$flagd.flagKey` and the context are read when it is
evaluated), as in the stateful parse's sharing (#309). 64 flags of one 4,096-branch rule compile
once, not 64 times (#336: 113 MiB of linear memory per instance). `cache_bytes` estimates the
cache's compiled size: per flag, its payload without the rule plus a constant; per distinct
rule, once, 8 bytes per byte of rule text (measured: about 5 to 11 in WASM). The wrappers bound
each instance's cache by a flag count, a byte budget or both (Go `WithCompileCacheLimit` /
`WithCompileCacheBytes`, Java `compileCacheLimit` / `compileCacheBytes`, .NET
`CompileCacheLimit` / `CompileCacheBytes`): before a compile, an instance at either limit clears
its whole cache, so a cache exceeds the budget by at most one flag's rule. The wrappers look
`cache_bytes` up only when a byte budget is set: a module without it (built before #344) still
works without a budget, and with one the evaluator fails to start with an error naming the
missing export.

**Incremental prepare.** A host that already holds a configuration's results calls
`prepare_flags_since` instead, so a sync costs what the changed flags cost (#274). It passes
`known`: one 24-byte record per flag it holds, the `reuse` token an earlier response gave it,
hex-decoded. A token is opaque to the host: a string of 48 hex digits (a 128-bit hash and the
flag's `$ref` cost, little-endian), so no JSON number loses precision in Java or JS. The module
splits the configuration into its top-level members and its flags without parsing values, and
computes each flag's reuse hash: 128-bit FNV-1a over the crate version, the validation mode,
the source text of every top-level member but `flags` (`$evaluators`, `metadata`, ...) and the
flag's key and source text. Flags whose hash is known are not prepared again. The others
(changed or new) are prepared as `prepare_flags` does, from the configuration with only them as
its flags, so the results are the whole configuration's:
- validation is flag by flag already (the document without its flags, then each
  `{"flags": {key: flag}}`);
- the `$ref` budget is the whole configuration's, less the `cost` of the reused flags. A flag
  whose resolution stopped at a limit (depth, its own cap, the budget) gets no token and is
  prepared on every call. When the changed flags run out of the shared budget, the whole
  configuration is prepared.

The hashes are over source text, not parsed values. A flag whose text changes only in
whitespace or key order is prepared again (with the same result). **Any change to a top-level
member other than `flags`** (`$evaluators`, flag-set `metadata`, even in whitespace) changes
every token, so the whole configuration is prepared: a flag set whose metadata carries a
changing value (a version, a timestamp) gets no incremental syncs.

The response is `prepare_flags`' for the changed flags only, plus `incremental: true`, `stale`
(indices of the records that matched no flag: changed or removed) and `reuse` (`{flagKey:
{hash, cost}}`). The host drops the stale flags and those it holds without a token, and adds the
response's. Without a match (the first call, a changed `$evaluators` or flag-set metadata), for
a configuration it does not split (a repeated top-level key, `flags` as an array, over a limit),
and for a rejected configuration (for the whole configuration's error), the whole configuration
is prepared: `incremental` is absent, and the response replaces what the host holds.

The Go wrapper uses it for `UpdateState` in compile-cache mode and for `PrepareFlagsFrom`, the
.NET and Java wrappers for `updateState` in compile-cache mode (#329; all three need a module
with `prepare_flags_since`, #328 or later). As above, any change to a top-level member other than
`flags` (`$evaluators`, flag-set `metadata`, even in whitespace) makes every token stale, so
such an update prepares the whole configuration (the instances still forget only the flags
whose payload hash changed); a flag set whose metadata carries a changing value never syncs
incrementally. A sync still costs a
little per flag held (the tokens sent, each flag's text hashed, the snapshot copied), plus the
changed flags. Since payload hashes are content addresses,
their instances keep their compile caches across updates. An update logs the payload hashes of
the flags that changed or went away (Go: as `Forget` does, see below), and each instance forgets
them on its next use (`forget_cached`); when most compiled flags are gone it resets the log
instead, and every instance clears its whole cache. An evaluation that compiled from a snapshot
an update replaced meanwhile drops what it compiled on its next use, unless the current snapshot
holds the flag unchanged. An update that changes nothing keeps the current snapshot. Since an
update no longer retires them, the Java instances shrink only through the pool's idle timeout and
recycle check. Tokens are tied to the module build (the crate version is hashed in), so a host
must not carry them across module versions. No wrapper calls `prepare_flags` on an update any
more.

**Update flow.** `UpdateState` of the Go wrapper in compile-cache mode (`updateStateCached` and
`commitPrepared` in `go/cache.go`; it holds the update lock, and a closed evaluator or a
configuration over 100 MB is refused before it):

```mermaid
flowchart TD
    U["UpdateState"] --> V["loaderImage"]
    V --> K["knownTokens of old.reuse"]
    K --> LD["loader = spawnFrom loaderImage"]
    LD --> PF["prepare_flags_since on the loader"]
    PF --> OK{"success?"}
    OK -->|no| RJ["retire loader, old generation serves"]
    OK -->|yes| NO{"incremental and nothing changed?"}
    NO -->|yes| KEEP["retire loader, keep snapshot"]
    NO -->|no| BF["binaryFlagFromPayload per flag"]
    BF -->|payload does not parse| RJ2["retire loader, error, old generation serves"]
    BF --> INC{"incremental?"}
    INC -->|yes| MG["mergeSnapshot into a copy of old"]
    INC -->|no| WH["snapshot of the response alone"]
    MG --> SW["generation.Add, cache.Store"]
    WH --> SW
    SW --> FG{"forget list over half of old flags?"}
    FG -->|yes| RS["forgets.reset"]
    FG -->|no| AD["forgets.add hashes"]
    RS --> FIN["retire loader, pool.fill"]
    AD --> FIN
```

- The loader is a fresh copy of the loader image and is retired in every branch: pool
  instances spawn from the setup image, so no instance changes and none is retired for being old.
- "Nothing changed" is an incremental response without `stale` or flags, and no flag held without
  a token. Then the snapshot and the generation stay, and `changedFlags` is empty.
- `mergeSnapshot` clones the snapshot's maps (`preEvaluated`, `requiredCtxKey`, `cacheFlags`,
  `hashes`, `reuse`), deletes the flags that are `gone` (the stale tokens, the flags held without a
  token, the flags prepared again) and adds the response's flags. `cache.Store` is the atomic swap:
  evaluations that loaded the old snapshot finish on it.
- The forget list is the payload hashes of the `gone` flags whose entry is absent or has another
  hash in the new snapshot. A trap, or a payload that does not parse, fails the update before the
  swap: the old generation keeps serving.

What `prepare_flags_since` does inside the module (`src/compile_cache.rs`). Every `prepare_whole`
branch is the whole-configuration fallback (`incremental` absent, every token stale); a YAML
configuration is converted to JSON first, and a conversion error is a whole prepare without tokens:

```mermaid
flowchart TD
    A["prepare_flags_since"] --> B{"known tokens?"}
    B -->|none| W["prepare_whole"]
    B -->|some| S{"Split::of splits it?"}
    S -->|no| W
    S -->|yes| M{"a flag hash matches?"}
    M -->|no| W
    M -->|yes| BG{"reused cost over budget?"}
    BG -->|yes| W
    BG -->|no| R["prepare_flags on the changed flags"]
    R --> X{"rejected or budget used up?"}
    X -->|yes| W
    X -->|no| IR["incremental: stale and reuse"]
```

A changed `$evaluators` or flag-set `metadata` is not a check of its own: the reuse hash covers every
top-level member but `flags`, so no token matches. Each instance catches up with the forget log on
its next use (`tidyCache`, `go/cache.go`):

```mermaid
flowchart TD
    T["tidyCache"] --> L{"cache at the limit?"}
    L -->|yes| CC["clear_cache"]
    L -->|no| E{"epoch behind the log?"}
    E -->|no| ST["add staleCompiled hashes"]
    E -->|yes| LG{"log reaches back?"}
    LG -->|no| CC
    LG -->|yes| ST
    ST --> N{"more hashes than cached flags?"}
    N -->|yes| CC
    N -->|no| FC["forget_cached in chunks"]
```

The log is bounded (`maxForgetLog`, 65,536 hashes): an instance that is further behind clears its
cache. Java and .NET follow the same steps with the same limits (`ForgetLog.java`,
`ForgetLog.cs` and `WasmInstance.TidyCache`). They differ only in details: .NET disposes the
loader before it reads the response, and neither offers `PrepareFlags` in its public API (both
call `prepare_flags_since` internally for `updateState`). JS and Python have no compile-cache
mode, so none of this applies to them; Python's native binding has no instances at all.

**Prepared flags (Go).** A host that keeps its own flag store (flagd: sources, priorities,
selectors) uses the same exports without `load_flags`: `PrepareFlags` runs `prepare_flags` and
returns one opaque value per flag (hash, payload, variant table, pre-evaluated result, required
context keys) that the host keeps with its flag record. The evaluator keeps no table of them.
Static, disabled and context-independent flags are answered from the value without WASM; a
targeting flag is evaluated by hash, compiled from the value's payload on a miss. The payload
holds the flag key, so `$flagd.flagKey` and the default `fractional` seed are the real key's.
The host evicts entries it no longer references with `Forget` (only old values that aren't `Same`
as their replacement), which logs the hashes. Each instance applies the log on its next use:
`forget_cached` through its context buffer, so catching up allocates nothing in the instance, or
`clear_cache` when it is behind the bounded log or the backlog is larger than its cache.

`eval_cached_bin(hash, ctx)` and `eval_compile_bin(hash, payload, ctx)` return the same code
layout and use the same message export. `eval_cached_bin` returns `CACHE_MISS` when `hash` isn't
cached; the host then calls `eval_compile_bin`. The table entry of a cached flag comes from its `prepare_flags` payload, which
the host already holds: `variants` in the order of the payload's `variants` object (the core
writes it sorted byte-wise over UTF-8; Go can also sort with `sort.Strings`, which compares bytes),
and `flagMetadata` = the payload's `metadata` (absent when `{}`). Parse the payload with an
order-preserving parser (Jackson, `System.Text.Json`) or sort the names byte-wise.

### Batch evaluation

For bulk requests (OFREP bulk, flagd's `ResolveAll`) the host evaluates many flags against one
context with one call: `eval_cached_batch_bin` (compile cache, by hash) or
`evaluate_by_index_batch_bin` (stateful, by index). The module reads and parses the context once
and evaluates each flag against it exactly as the single export would. Static, disabled and
context-independent flags are still answered on the host and are not sent.

The batch output is a buffer the module owns, valid until the next batch call:

```
[status: u32 LE]                                     0 = OK, 1 = context rejected
[code 0: u32 LE] … [code n-1: u32 LE]                one code per id, in order
[len: u32 LE][len bytes UTF-8] …                     the message of each code with bit M, in order
```

Each code is decoded as a single result: a code with bit M set takes the next message, which is
its error message or its `resolve` extras. `eval_cached_batch_bin` returns `CACHE_MISS` for a hash
that isn't cached. The host decodes the output first, then calls `eval_compile_bin` for each miss.
Before the first `load_flags`, every item of `evaluate_by_index_batch_bin` gets the no-state
error (status 0).

Status 1 means the module could not read or parse the context. The items still hold what each
single evaluation gives, with the single exports' order of checks:
- An error *reading* the context (too large, invalid UTF-8) reaches every item.
- An error *parsing* it (invalid JSON, nesting past the parser's depth limit) reaches only items
  that have a flag. An uncached hash stays `CACHE_MISS`, and an index without a flag keeps its
  `FLAG_NOT_FOUND`.

Since the context is parsed once, the host sends it **in full**, not filtered per flag. Filtering
only saves per-call serialization and parsing, which a batch does once anyway. A full context can
fail where every filtered one succeeds: a bad value under a key no rule reads. So the Go wrapper
falls back to per-flag evaluation with filtered contexts, on the same instance, in three cases:
the full context can't be serialized, it is over the limit, or the module returns status 1. Its
batch results therefore always equal per-flag results.

Every wrapper exposes it as an evaluate-all call returning one result per flag of the current
configuration, disabled flags included (reason `DISABLED`):

| Wrapper | API | Exports used |
|---------|-----|--------------|
| Go | `EvaluateAll`, `EvaluatePreparedFlags` | both |
| Java | `evaluateAll(EvaluationContext)` | both |
| .NET | `EvaluateAll(context)` | both |
| JS | `evaluateAll(context)` | `evaluate_by_index_batch_bin` (no compile cache) |
| Python (WASM) | `evaluate_all(context)` | `evaluate_by_index_batch_bin` |
| Python (native) | `evaluate_all(context)` | `FlagEvaluator::evaluate_by_index_batch_bin` |

The native binding cannot see the status word through the core's public API. It falls back to
per-flag evaluation when any item is an `INVALID_CONTEXT` or `PARSE_ERROR` result, which gives the
same results.

### Golden results, per wrapper

`tests/fixtures/evaluation-golden.jsonl` holds the core's results (`FlagEvaluator::evaluate_flag`)
for every flag of `testbed/flags/*.json`, `testbed/evaluator/flags/*.json` and
`tests/fixtures/binary-result-edge-flags.json` (disabled flags, no default variant, null, empty,
unknown and non-string variant names, object values, metadata, non-ASCII names, rule errors,
`resolve` reasons and metadata),
against no context and every context in `tests/fixtures/binary-result-contexts.json`, plus one flag
key that isn't in the configuration. It is JSON Lines: a header line with the contexts, then one
result per line (`{"path", "flag", "context", "result"}`, `context` indexing the header's
`contexts`), in configuration order, then by flag key, then by context. `tests/golden_results_tests.rs` fails when the file is out
of date; regenerate it with `UPDATE_GOLDEN=1 cargo test --test golden_results_tests` (also after
a testbed bump).

Every wrapper loads each configuration, evaluates every flag against every context through its
public API and compares the results with the golden ones field for field. Compare metadata as
maps, not as text: the core serializes it from a hash map in no fixed order. Also check that the
outcomes of the table above occurred on the binary path, extras included, so the test can't pass
vacuously. The golden results hold the core's reasons: the core's own `FALLBACK` never has a
variant, so a golden `FALLBACK` with a variant is a rule's reason, which wrappers pass through. See
`go/golden_results_test.go`, `java/.../GoldenResultsTest.java`, `dotnet/tests/.../GoldenResultsTests.cs`,
`js/tests/golden-results.test.ts`, `python/tests/test_wasm_evaluator.py` and
`python/tests/test_golden_results.py` (the native binding and the WASM wrapper); at the core level,
`tests/binary_result_tests.rs` also covers malformed context JSON.

#### Typed-evaluation golden fixture

`tests/fixtures/typed-golden.jsonl` ([#252](https://github.com/open-feature/flagd-evaluator/issues/252)) holds the
details a typed method returns, for every flag of `tests/fixtures/typed-golden-flags.json` (plus one unknown key)
and every requested type, with no context. JSON Lines: a header `{"description", "path", "missingFlag", "defaults"}`
(`defaults` maps `boolean`, `string`, `integer`, `float`, `object` to the caller's default), then one line per case,
`{"flag", "type", "default", "expected"}`, by flag key, then in the order `boolean`, `string`, `integer`, `float`,
`object`. A runner loads the file in `path` (permissive mode: the array variant is not valid flagd schema), calls its
typed method for `type` with `default`, and compares with `expected`:

- **Fields:** `value`, `variant`, `reason`, `errorCode` and `flagMetadata`. `null` never appears: an absent
  `variant` or `errorCode` means none, an absent `flagMetadata` means `{}` (compare metadata as maps).
  `errorMessage` is in the file for reading only; don't compare it.
- **Value:** the caller's default on an error or when there is no value. `targeting-null-default-variant`
  resolves to its default variant (reason `DEFAULT`); `targeting-null-no-default-variant` and
  `no-default-variant` give the caller's default.
- **Numbers:** for `integer`, compare as an exact integer and require the integer type (never through a double;
  in Python also check the type, because `bool` is an `int`). For `float`, compare numerically as an IEEE double.
  For `object`, compare deeply and numerically (`1` equals `1.0`). JavaScript has one number type: it runs the
  `float` lines (and `boolean`, `string`, `object`) and skips the `integer` lines.
- **Narrower integers (Java, .NET `int`):** the file holds the `i64` results. For an `integer` line whose value is
  outside the binding's range (`int-2-pow-31`, `int-i64-max`, `int-neg-2-pow-31-minus-1`, ...) derive the
  expectation: set `value` to `default`, `reason` to `ERROR`, `errorCode` to `TYPE_MISMATCH`, drop `variant`, keep
  `flagMetadata`. `int-2-pow-31-minus-1` and `int-neg-2-pow-31` stay as in the file.

Regenerate with `UPDATE_GOLDEN=1 cargo test --test typed_golden_tests`.

## Memory Model

The host allocates input buffers with `alloc`, writes UTF-8 JSON into them and frees them with
`dealloc` after the call (it may keep and reuse them across calls). Exports that return JSON
allocate the result; the host frees it with `dealloc`. The one exception is
`binary_result_message`, which points into a module-owned buffer. WASM memory may grow between
calls, so the host re-reads the memory view after every call that can allocate.

**Generations and the loader image.** WASM memory never shrinks, so an instance's memory is
the peak of everything it ran. The wrappers spawn instances from images (copies of an idle
instance's memory) and load every configuration in a fresh **loader** spawned from a
**loader image**: an instance after setup that has loaded an empty configuration (the evaluator
module holds no schema since #348; validation runs in validator-module instances, spawned from
their own warm image). It is made on the first update and kept
for the evaluator's lifetime. In stateful mode the loader's memory after `load_flags` becomes
the new generation's image, so it holds one load and nothing of the previous state or earlier
loads; a reload costs what a first load costs (#309). In compile-cache mode the loader is
retired after `prepare_flags`, and pool instances keep spawning from the setup image.

Rules for exports:

1. **Never panic**: return a JSON error response or a binary error code. The module is built with `panic = "abort"`, so a panic is a trap: nothing catches it, the call fails and the host retires the instance.
2. **Validate UTF-8**: read inputs with `str_from_memory()`, which returns `Result` and borrows instead of copying.
3. **Safety comments**: every `unsafe` block has a `// SAFETY:` comment.

### Stateful update flow

`updateState` of the Go wrapper with `WithCompileCache(false)` (`go/evaluator.go`). The instances
hold the flag state, so an update makes a new generation, an image the pool's instances are
spawned from. It loads only the changed flags when it can ([Incremental load](#incremental-load)),
and the whole configuration otherwise:

```mermaid
flowchart TD
    U["updateState"] --> V["loaderImage"]
    V --> LD["loader = spawnFrom loaderImage"]
    LD --> T{"current has tokens?"}
    T -->|no| LF
    T -->|yes| LP["loadPossible"]
    LP -->|error| ERR["discard loader, error, old generation serves"]
    LP --> PO{"possible?"}
    PO -->|no| LF
    PO -->|yes| UI["updateIncremental"]
    UI --> D1{"served?"}
    D1 -->|yes| X["discard loader, done"]
    D1 -->|no| LF["load_flags_since without tokens"]
    LF --> OK{"success?"}
    OK -->|no| RJ["discard loader, old generation serves"]
    OK -->|yes| CA["result.caches: binTable, hashes"]
    CA --> TI["takeImage: loader memory is the new image"]
    TI --> SV["snapshot with tokens, generation.Add, serve"]
```

`serve` is `cache.Store` (the generation is published), `pool.retireStale`, `pool.adopt` of the
loader followed by `put`, and `pool.fill`. The incremental branch:

```mermaid
flowchart TD
    A["updateIncremental"] --> B["loader = spawnFrom current image"]
    B --> C["load_flags_since with the tokens"]
    C --> D{"incremental?"}
    D -->|no| N["return nil: whole load follows"]
    D -->|yes| E{"memory over pageLimit?"}
    E -->|yes| N
    E -->|no| F["takeImage"]
    F --> G["mergeLoad: caches of the next generation"]
    G --> H["generation.Add, serve"]
    H --> I["collectRetired"]
```

- `loaderImage` is made on the first update (a set-up instance that loaded `{"flags":{}}`) and
  kept. The whole load runs in a copy of it, so the new image holds this load and nothing of
  earlier ones.
- `loadPossible` calls `load_flags_since_possible` in a throwaway instance spawned from the
  loader image, so an update that loads whole copies no image for nothing. Its answer `false`
  loads whole; an error from it fails the update. The whole load's loader is spawned before the
  question and discarded when the incremental load serves.
- The incremental load runs in a copy of the current generation's image, holding its flags. The
  module refuses it, loading nothing, with `{"success": false, "reload": true}` when it cannot be
  incremental, and `pageLimit` bounds the copy's memory. Any failure returns `nil` with the
  current generation serving, and the whole load runs.
- `mergeLoad` keeps the current flags that are not stale, in their order, and puts the loaded flags
  at the indices the response gives (`at`). `collectRetired` forces a GC when enough old images
  and instances have been retired.
- A rejected configuration, a trap or an output that does not decode retires the loader before
  anything is stored: the old generation, with its host-side caches, keeps serving.
- `retireStale` retires the idle instances and those waiting in handoff that are of an older
  generation; busy ones are retired when they are returned (`put`).

**Where the wrappers differ.**

- **JS** has the same two paths in one instance: `loadPossible` asks the serving instance,
  `updateIncremental` spawns a copy of the current snapshot, and the swap (`attach`) replaces the
  serving instance, with no pool to retire.
- **Java** always loads the whole configuration with `load_flags` (`FlagEvaluator.load`, then
  `InstancePool.adopt` and `retireStale`). Its housekeeping after the swap cannot turn the update
  into a rejection.
- **.NET** also loads whole. `Publish` retires the stale free instances and refills, the loader
  first, and only then stores the snapshot, where Go stores it first.
- **Python (WASM)** loads whole and swaps its instance under a lock.
- **Python (native)** has no loader or generation: `update_state_delta` of the core loads
  incrementally in place and the binding replaces the changed host caches.

### Instance pool lifecycle

The Go pool (`go/pool.go`; Java's `InstancePool` and .NET's `InstancePool` follow it with
their own locking) between a minimum and a maximum number of instances (defaults 2 and
`GOMAXPROCS`; idle timeout 60 s):

```mermaid
stateDiagram-v2
    [*] --> Idle: fill, spawnFrom image
    [*] --> InUse: spawn in get, below min or grow rule
    [*] --> InUse: adopt, the stateful loader
    Idle --> InUse: get
    InUse --> Idle: put when reusable
    InUse --> Retired: put when trapped, stale or oversized
    Idle --> Retired: sweep when idle too long, down to min
    Idle --> Retired: retireStale or get of an old generation
    Retired --> [*]
```

- **`get`** takes the instance last returned on the caller's P, then any idle one; below the
  minimum it spawns one; otherwise it waits for a returned instance, and after 50 µs of waiting
  while the pool is below its maximum it spawns one (the grow rule). While getters wait, `put`
  hands instances to them first-come first-served instead of marking them idle.
- **`put`** keeps an instance only when it is *reusable* (`evaluatorSource.reusable`): not
  trapped, of the current image, and its memory not past the recycle limit (twice the image's
  pages plus an allowance per compiled prepared flag, because WASM memory never shrinks).
  Otherwise it is retired and the pool is refilled to the minimum. `put` also runs the idle sweep
  at most every half idle timeout.
- **Updates** interact with the pool per mode:

| | Stateful | Compile cache |
|---|---|---|
| Image after an update | the loader's memory, new (a changed copy of the current image after an incremental load) | unchanged: the setup image |
| Old instances | retired by `retireStale`, or on `put` | none, they stay and keep their compile caches |
| The loader | adopted into the pool | retired |
| What the instances do | nothing | forget the logged hashes on their next use (`tidyCache`) |

Java's pool is lock-free with one slot per thread and sweeps oldest-idle first; .NET's keeps a
queue and shrinks by a window: it retires the instances that stayed free through a whole idle
window, with no per-instance `lastUsed`. JS and Python (WASM) have one instance and no pool: a
trap, or memory past twice the snapshot, respawns it from the snapshot.

### Shadow stack

The module's shadow stack lies at the bottom of linear memory, below the static data, and the
heap starts after the data. It is 512 KiB (8 pages), set with `-zstack-size` in
`.cargo/config.toml` (the linker default is 1 MiB). Every instance holds it resident, because
spawned instances get the image written over it, so its size counts once per instance. In
compile-cache mode it is most of a pool instance (20 pages, 28 with the old 1 MiB stack).

Every recursion in the core is bounded by a limit, so the deepest stack use is known. Go's
`TestStackHeadroom` drives each path to its limit on an instance whose stack it zeroes first,
then reads the high-water mark. It fails above 85% of the stack. Measured worst cases, in either
evaluation and validation mode:

| Path | Bound | High-water |
|------|-------|-----------:|
| Schema validation, JSON or YAML, warm or on the instance's first load | `MAX_RULE_DEPTH` (20 levels: objects, and arrays inside arrays; the `{"!":[...]}` chain is the worst shape) | ~356 KB (68%) |
| Compiling the schema (an instance's first load) | none (fixed schema) | ~67 KB (13%) |
| Loading a `$ref` chain (resolve, serialize, compile) | `MAX_RESOLVED_DEPTH` (256 levels) | ~250 KB (49%) |
| Loading a rule past the rule depth (permissive) | `MAX_JSON_DEPTH` (128 levels) | ~128 KB (25%) |
| Compiling and evaluating from the compile-cache payload | `MAX_RESOLVED_DEPTH` | ~110 KB (21%) |
| Deep contexts and variants | `MAX_JSON_DEPTH` | ≤ 63 KB (12%) |

Validation costs up to ~20 KB per operation (a literal array level ~12 KB, which counts as a level too) and sets the size. A larger `MAX_RULE_DEPTH` needs a
larger stack: 40 needed the 1 MiB default.

## Resource Limits

The evaluator enforces strict resource limits at the WASM boundary and within the Rust API to prevent resource exhaustion from adversarial or accidentally oversized inputs. All limits are defined as constants in `src/limits.rs`.

| Constant | Value | Real-world meaning |
|----------|-------|--------------------|
| `MAX_CONFIG_BYTES` | **100 MB** | ~125,000 complex flags at ~800 bytes each — covers the largest conceivable local-file deployment |
| `MAX_CONTEXT_BYTES` | **1 MB** | ~26,000 context fields at ~40 bytes each — far exceeds any realistic evaluation context |
| `MAX_REF_DEPTH` | **64** | Maximum `$ref` hops during evaluator resolution — more than any real-world chain needs |
| `MAX_JSON_DEPTH` | **128** | Maximum JSON nesting depth checked before parsing — prevents stack overflows |
| `MAX_RESOLVED_DEPTH` | **256** (2 × `MAX_JSON_DEPTH`) | Maximum nesting of a targeting rule after its `$ref`s are resolved: the depth datalogic compiles (`MAX_COMPILE_DEPTH`) and datavalue parses (`MAX_SUPPORTED_DEPTH`), so stateful and compile-cache mode accept the same rules; a load at this depth uses ~250 KB (49%) of the 512 KiB WASM stack |
| `MAX_REF_EXPANSION` / `MAX_RESOLVED_BYTES` | **16×** the config size, at most **100 MB** | How much `$ref` resolution may copy out of `$evaluators` for one configuration (`limits::resolve_budget`) — bounds fan-out (an evaluator referring to the next one twice) |
| `MAX_FLAG_RESOLVED_BYTES` | **1 MiB** | How much of that budget one flag may spend — bounds the memory of one resolved rule |
| `MAX_RULE_DEPTH` | **20** | Maximum nesting of levels in a targeting rule or `$evaluators` entry that schema validation accepts (objects, plus arrays directly inside arrays; an operator's own argument array is free) — keeps the validator, the deepest path, within ~68% of the 512 KiB WASM stack |

### Where limits are enforced

- **Config size** (`MAX_CONFIG_BYTES`): Checked by `limits::check_config_size` in `FlagEvaluator::update_state` and `update_state_from_yaml` (on the YAML text before conversion, and again on the converted JSON, so YAML whose JSON form exceeds the limit is rejected too), so the Rust API and Python native enforce it: `success: false`, and the loaded state keeps serving. The WASM exports `load_flags`, `prepare_flags` and, for the flag payload, `eval_compile_bin` also check it at the boundary, before reading memory, so a host passing an oversized length gets an error without any memory access.
- **Context size** (`MAX_CONTEXT_BYTES`): `ERROR` / `INVALID_CONTEXT`, measured on what the rule is evaluated against:
  - a context given as JSON text (the evaluation exports, `evaluate_flag_str`, `evaluate_flag_by_index_str`) by its length as given, before parsing: the text stands for what a host sends, already filtered, so unlike a parsed context no keys are dropped first. The exports check it in `context_from_memory` before reading the bytes;
  - a parsed context (`evaluate_flag`, the typed methods; Python native) on the same bytes as a WASM host sends: the context after filtering to the flag's required keys, **before** `$flagd` is added (a caller's `$flagd` is replaced, so it does not count). The context is borrowed and never cloned: `view_eval_context` views the kept entries straight into the evaluation arena (keys and strings borrowed), and `limits::ContextSize` sums the size inside that loop, so there is no second walk: each kept value adds a cheap upper bound (6 bytes per string byte, 24 per number, no formatting). Only when the bound passes 1 MB is the exact length counted. Both passes stop early and reject nesting deeper than `MAX_JSON_DEPTH` (`INVALID_CONTEXT`), so a deeply nested value cannot overflow the stack. Python native converts only the required keys of its dict and then calls `evaluate_flag`, so the core measures and enriches it like any native caller's. A pre-enriched context (`evaluate_flag_by_index`, `evaluate_flag_pre_enriched` with `$flagd`) was measured by its host and is not measured again. Static and disabled flags never read the context, so it is not checked for them.
- **JSON depth** (`MAX_JSON_DEPTH`): Pre-parse byte scan in `FlagEvaluator::update_state` (see `limits::check_json_depth`). Fires before `serde_json` recursion, preventing stack overflows from adversarial nesting. Also covers YAML configs, since `update_state_from_yaml` converts to JSON first.
- **Rule depth** (`MAX_RULE_DEPTH`): Counted in levels (objects, and arrays inside arrays) and checked in `validation::validate_with_schema` on each flag's `targeting` and each `$evaluators` entry before boon runs. boon recurses ~28 frames per operation (the targeting schema's `args` → `ruleArg` → `anyRule` → operator layers): 14–16.5 KiB of WASM shadow stack per operation for most operators, ~19.5 KiB for `fractional` with a rule as a bucket's variant, about 12 KiB (native) per literal array inside an array, which counts as a level (#353), nothing per operator argument array, and the average for mixed shapes. `{"!": {...}}` spends one JSON level per operation, so within `MAX_JSON_DEPTH` it trapped from ~68 levels in both modes (#303). At 20 levels the measured shapes use at most ~356 KB, 68% of the 512 KiB stack (the `{"!":[...]}` chain; a `fractional` bucket's variant costs two levels, the object and its bucket array). This is the limit that sizes the stack (see [Shadow stack](#shadow-stack)); 40, the limit before #318, needed the 1 MiB default. Validation time is polynomial in the nesting: the vendored targeting schema tells the forms of `fractional` and terminal `if` apart with `if`/`then`/`else` instead of `oneOf`/`anyOf`, which made boon validate the nested rule once per form at every level, exponentially (#308; see `schemas/README.md`). A deeper rule is replaced, in place, by `{}` for the validator and reported as a validation error at its path, next to the rest of the configuration's errors (also for a document nested exactly `MAX_JSON_DEPTH` levels, too deep for serde_json as a whole: the errors found flag by flag are reported). Strict mode rejects the configuration; permissive mode loads it, as with any validation error (parsing, compiling and evaluating cost far less stack per level). Permissive mode's warning is printed to stderr, which WASM hosts do not see.
- **`$ref` depth** (`MAX_REF_DEPTH`): Depth counter in `resolve_refs` (see `feature_flag.rs`). Counts only `$ref` hops — JSON structural traversal does not consume the budget.
- **Resolved depth** (`MAX_RESOLVED_DEPTH`): Level counter in `resolve_refs`, checked on every object and array, `{"$ref"}` objects included (one at level 256 is refused even if it would resolve to a scalar), before it is copied into the resolved rule. `MAX_JSON_DEPTH` bounds each text and `MAX_REF_DEPTH` the hops, but every hop can add up to 128 levels, so without this a chain within both limits resolved to a rule thousands of levels deep. Resolving, serializing, compiling and evaluating it each recurse once per level, and the load trapped on the 1 MiB WASM shadow stack of the time (at about 4,500 levels for `{"!": ...}` nesting, ~230 bytes per level; #297). 256 is what the rest of the pipeline accepts anyway: datalogic compiles at most 256 rule levels, and the compile-cache payload (and the stateful fallback that compiles a rule from its text) is parsed by datavalue with a 256-level cap. With the same limit both evaluation modes accept the same rules.
- **Resolution budget** (`limits::resolve_budget`): `resolve_refs` charges every value it copies out of an evaluator (its string and key lengths plus a few bytes) against a budget of `MAX_REF_EXPANSION` (16) × the configuration text's size, at most `MAX_RESOLVED_BYTES` (100 MB, `MAX_CONFIG_BYTES`). Depth alone does not bound size: an evaluator that refers to the next one twice doubles the rule at every hop, and a ~1 KB configuration resolved to gigabytes. The budget is shared by the configuration's flags (resolved in key order), so many flags cannot each spend it; a flag's own rule is not charged, so flags without `$ref`s are never affected. One flag spends at most `MAX_FLAG_RESOLVED_BYTES` (1 MiB): its resolved rule is one value tree in memory, and on the worst shape (fan-out of small `{"and": [..]}` objects) the WASM module needs ~40 B of linear memory per byte charged — without the per-flag cap one flag of a 6 MB configuration grew the module to 3.9 GB in 9.5 s; with it, it peaks near 50 MB and fails in ~0.2 s. The configuration's budget bounds the total (~0.12 s per MB charged on that shape). For scale, the testbed configurations charge at most 0.11× their size, and at most 51 bytes per flag.
- Both resolution limits apply in both validation modes and both evaluation modes (stateful and compile cache).

### Behavior when limits are exceeded

All limit violations return deterministic errors — no panics, no crashes:
- Config size violation → `{"success": false, "error": "Config size (...) exceeds the maximum allowed size ..."}`
- JSON depth violation → `{"success": false, "error": "JSON nesting depth exceeds ..."}`
- `$ref` that cannot be resolved (unknown evaluator, circular, more than `MAX_REF_DEPTH` hops) → the configuration loads; only that flag keeps its unresolved, uncompiled rule and evaluates to reason `ERROR`, error code `PARSE_ERROR` (`Evaluation error: Invalid operator: $ref ...`), in strict and permissive mode alike (as flagd leaves an unknown `$ref` in place)
- `$ref`s resolving deeper than `MAX_RESOLVED_DEPTH` or over the resolution budget → the same, with the limit as the message: `Failed to resolve targeting: resolved targeting nests deeper than the maximum of 256 levels` or `Failed to resolve targeting: resolving $refs builds more than 1024 KB for this flag; ...` (or `... more than 16x the configuration's size (at most 100 MB) across its flags; ...`). The reason is kept on the flag (`FeatureFlag::resolve_error`) and carried in the compile-cache payload (`resolveError`), so both evaluation modes report it
- Evaluation with an oversized context → reason `ERROR`, error code `INVALID_CONTEXT`, with a message. The limit applies to the bytes the host sends: the context after filtering to the flag's `requiredContextKeys`, serialized
- Evaluation with an oversized flag payload (`eval_compile_bin`) → reason `ERROR`, error code `PARSE_ERROR`, with a message

## WASM Build

```bash
./scripts/build-wasm.sh   # -> target/wasm32-unknown-unknown/release/flagd_{evaluator,validator}.wasm
```

The script runs `cargo build --target wasm32-unknown-unknown --release --lib` twice, with
`--no-default-features --features validation` (copied to `flagd_validator.wasm`) and then
`--features evaluator` (left as `flagd_evaluator.wasm`),
and remaps the checkout and `$CARGO_HOME` paths, so every machine builds the same bytes with the
toolchain pinned in `rust-toolchain.toml`. The release profile in `Cargo.toml` uses `opt-level = 3`,
`lto = true`, `codegen-units = 1`, `strip = true` and `panic = "abort"`; releases ship this output
without `wasm-opt`. `.cargo/config.toml` disables SIMD and selects the custom getrandom backend
for the WASM target.

The native Python extension does not use this profile. `python/pyproject.toml` selects `release-py`,
which inherits `release` but sets `panic = "unwind"`, so a panic in the core raises PyO3's
`PanicException` instead of aborting the interpreter. `maturin develop` and `maturin build` use it
without extra flags; do not pass `--release`, which would select the WASM profile.

Both modules are committed at the repository root and in `go/`; the `wasm-staleness` job of
the CI workflow fails when any of the four differs from one fresh build, so the two modules always
come from the same build. Rebuild and copy them (`just build-wasm`) whenever the Rust code, a dependency, the build flags or the pinned toolchain changes;
releases ship the committed files. The other wrappers build or copy the modules themselves (see their READMEs).

## Custom Operators

`fractional`, `sem_ver`, `starts_with`, `ends_with` and `resolve` are implemented in
`src/operators/` and registered in `create_evaluator()` (`src/operators/mod.rs`). The
[operators reference](docs/operators.md) describes their behavior; the [flagd custom operations spec](https://flagd.dev/reference/specifications/custom-operations/)
defines them.

`resolve` returns an arena object whose only key is a string private to `src/operators/resolve.rs`,
recognised by its address rather than its text, so context data can't forge a result. `if` and
`fractional` return a terminal branch's or bucket's result by reference, so the marker reaches the
evaluator from every terminal position. The operator is declared non-deterministic so datalogic
never folds a literal call into an owned copy, which would lose the marker's address.

## Validation

`boon` validates configurations against the [flagd schemas](https://github.com/open-feature/flagd-schemas).
In WASM it lives in its own module, `flagd_validator.wasm` (#348): boon and the schemas were 1.6 MB of
the 4.04 MB module that held both, and their data segment is copied into every instance's
linear memory, so the evaluator module that every pool instance runs leaves them out. Both
modules are this crate built with one Cargo feature each (`evaluator`, `validation`) in one
`scripts/build-wasm.sh` run. The host picks the module by mode and passes the configuration bytes
as they are:

| Mode | Validator module | During the load | Invalid configuration |
|---|---|---|---|
| **Strict** (default) | compiled at construction (concurrently where the runtime allows) | loaded unpublished; what it loaded (the whole, or an incremental load's reduced configuration) validated by the host on the validator module before it is published | rejected with the validator's JSON as `error`; the loaded state keeps serving |
| **Permissive** | compiled lazily by the background worker | none | loaded at once; validated afterwards and reported as warnings |
| **Off** | never compiled | none | loaded; for configurations validated upstream |

A Strict host validates what the evaluator module loaded, before it publishes the load (#362):
the load or prepare runs first, on the throwaway loader (or the copy an incremental load runs in),
and nothing serves from it yet. After an incremental load or prepare, `take_load_reduced` hands the
host the configuration the module loaded: the changed and new flags and everything that is not a
flag (`$evaluators`, the flag-set `metadata`, the document's shape), the reduced configuration
`compile_cache::Incremental::plan` builds for the load itself. The host validates that with
`validate_flags`, so the configuration is split once per update, by the evaluator module; after a
whole load or prepare it validates the whole configuration. An invalid configuration is rejected
with the validator's JSON as `error`: the loader is discarded, and the serving generation and the
tokens the host holds stay as they were. The core's own checks (size, depth, parse, `$ref`) come
first, as on the load path before the split: a configuration that fails both reports the core's
error. #348 validated before the load with `validate_flags_since`, which split and hashed the whole
configuration a second time in the validator module (Strict updates up to about 1.9x as long, #361); it
is gone.

**Trust boundary.** The flags the host does not send for validation are those whose tokens it
holds, which come from loads it published, so each passed a Strict validation. A token says what
was loaded, not that it was validated: a Permissive or Off load yields the same token for the same
flag, and an incremental load or prepare with such a token loads that flag without it in the
reduced configuration. So a token must not cross into a Strict evaluator from anything that did
not validate: Go's `PreparedFlag` records the mode that prepared it and `PrepareFlagsFrom` reuses
only its own mode's values; a wrapper that gains a way to carry prepared values or load tokens
across evaluators, or to change an evaluator's mode at runtime, must drop the tokens of loads that
were not validated. A token the module does not know only costs a validation: the flag is in the
reduced configuration, the safe direction.

Schema validation dominates the load of large rules (#336: 3.5 s of a 3.5 s native load of a
13.5 MiB configuration), so only Strict pays it on the load path (#341). Permissive and Off load
alike: every other check stays (the size limit, `MAX_JSON_DEPTH`, the parse, the `$ref` budget,
`MAX_RESOLVED_DEPTH`), so a configuration still cannot exhaust memory or the stack, and a flag the
schema would reject but that parses surfaces at evaluation (pinned in
`tests/validation_mode_tests.rs`: an unknown `state` evaluates as enabled, an unknown operator is a
`PARSE_ERROR`).

A Permissive host validates after the swap, off the load path: each successful update puts its
configuration into one latest-wins slot; at most one worker per evaluator (Go, Java, .NET and
Python: one goroutine, thread or task; JS: one deferred `setTimeout`) calls `validate_flags` with
the bytes as given, in a throwaway validator-module instance spawned from its warm image, whose
schema is compiled (Python native:
`validation::validate_config`), and reports the errors through the wrapper's warnings handler only
if that update is still the latest and the evaluator is open. A newer update supersedes a pending
or in-flight validation; close/dispose drops a pending one and waits for one in flight (up to
one validation: seconds for a very large configuration). An update whose configuration bytes
hash to the last one posted is neither validated nor reported again. Each in-flight validation
holds one copy of the configuration and one throwaway validator-module instance,
outside the pool's accounting: for a very large configuration that can be several times its
size. The host never parses the configuration. JS validates on the event loop (deferred, not
parallel), so it blocks the loop for the validation's duration.

Strict mode validates against the schema's `flagdConfig` definition, not its root
(`providerConfig`), so `flags` may be an object keyed by flag key or an array of flags that each
carry a `key` (flagd's ADR "Support for Duplicate Flag Keys"; flagd-proxy forwards such
configurations to providers as they are). In both modes:

- an array with a repeated `key`, or an item without a non-empty string `key`, rejects the
  configuration: one configuration holds one flag per key;
- a string `defaultVariant` that is not one of the flag's `variants` rejects the configuration
  (flag-definitions: it "must match the name of one of the variants"), as flagd/core and the JS
  provider do. An absent, `null` or empty (`""`) `defaultVariant` is valid: it means no default
  variant (the code default), as in flagd/core.

A rejected configuration leaves the loaded state serving
([#278](https://github.com/open-feature/flagd-evaluator/issues/278)).

Every rejection, in `load_flags` and in `prepare_flags`, and for YAML that does not parse, is
the same JSON: `{"success": false, "error": "..."}` with no other key (`UpdateStateResponse::rejected`).
The Rust methods `update_state`, `update_state_from_yaml` and `update_state_json_or_yaml` return that response directly; they have no error return.

## Results

`EvaluationResult` (`src/types.rs`) follows the flagd provider spec.

| Error code | Meaning |
|------------|---------|
| `FLAG_NOT_FOUND` | Flag key not in the configuration, or no configuration loaded (the evaluator has no readiness state: no configuration means no flags) |
| `PARSE_ERROR` | Invalid context JSON or a rule evaluation error |
| `INVALID_CONTEXT` | The context sent (after filtering) is larger than 1 MB |
| `TYPE_MISMATCH` | Value doesn't match the requested type (checked by the typed Rust API and the wrappers) |
| `GENERAL` | Other errors |

The core reports the reasons of the flagd-api (`github.com/open-feature/flagd/api`):

| Reason | When |
|--------|------|
| `STATIC` | No targeting; the default variant is used |
| `TARGETING_MATCH` | Targeting selected a variant |
| `DEFAULT` | Targeting returned `null`; the default variant is used |
| `FALLBACK` | No variant: the flag has no default variant, and no targeting or targeting selected none. No value and no variant; the caller's code default applies |
| `DISABLED` | The flag is disabled. Not an error: no error code, no variant, no value (the caller's default applies), and the flag's metadata |
| `ERROR` | An error, named by the error code: an unknown flag (`FLAG_NOT_FOUND`), a variant name that isn't in `variants`, a type mismatch, a rule or context error. Never `FALLBACK` |

A `resolve` targeting result may replace the reason with a free-form one (`ResolutionReason::Custom`),
which the core and every wrapper pass through as is. A rule reason never changes the outcome,
even when spelled like a standard one: the value, variant and error code depend only on the
variant, and whether an evaluation failed depends only on the error code.

These are the core's reasons; the golden results hold them. Every wrapper (Go, Java, .NET,
JavaScript, Python WASM and native) reports the core's own `FALLBACK` (never a rule's) as `DEFAULT` at its whole public surface
(evaluation results, typed methods, pre-evaluated results), with no value and no variant; the
typed methods return the caller's default. The one exception is the Go wrapper's flagd-api
adapter (`go/flagd_api.go`), which returns the flagd-api's `ReasonFallback`, the reason that
contract uses for "no value, the caller's default applies".

## Wrapper API Contract

This section is the normative reference for the public API of every binding (Go, Java, .NET,
JavaScript, Python native and Python WASM). The words MUST, MUST NOT and MAY are used as in RFC 2119.
It is checked by the golden results ([Golden results, per wrapper](#golden-results-per-wrapper)) and
the typed-evaluation golden fixture ([#252](https://github.com/open-feature/flagd-evaluator/issues/252)).
The core's own error codes and reasons are in [Results](#results). The OpenFeature sections cited
are the spec's sections 1 and 2 and `types.md` (OF); the testbed is `testbed/evaluator/gherkin/*.feature`.

### Principles

1. **An evaluation always returns a result.** It throws only when the caller made a programming
   error. Anything caused by the flag, the configuration, the context content or the engine is an
   `ERROR` result with an error code. This lets the providers on top of the bindings meet OF 1.4.10
   (evaluation MUST NOT throw); OF 2.2.7 allows the error to be signalled in the result.
2. **Loading a configuration never throws for bad data.** It returns `success: false` and keeps the
   previous state serving.
3. **One result shape and one coercion rule**, checked by shared golden fixtures rather than
   re-derived in each language.
4. **Expose only what callers need.** Fields a wrapper uses internally to call the module are private.

The evaluator is not a provider: it has no readiness state. Readiness belongs to the provider that
uses it, so no binding reports `PROVIDER_NOT_READY`.

### Typed methods

Every binding has:

- the generic `evaluateFlag(key, context) -> EvaluationResult`, untyped, whose value is the raw JSON
  value; and
- one typed family whose **names, number of methods and integer width follow the language's
  OpenFeature SDK**. Each method takes `(key, context, defaultValue)` and returns *details*: value,
  variant, reason, error code, error message and flag metadata. A method that returns a bare value
  MUST NOT exist, because it discards the reason and the error code.

| Binding | Typed family | Integer type |
|---|---|---|
| Go | the flagd-api `Resolve{Boolean,String,Int,Float,Object}Value`; no second family | `int64` |
| Java | the flagd-api `resolve{Boolean,String,Integer,Double,Object}Value`; no second family | `Integer` (32-bit) |
| .NET | `Evaluate{Boolean,String,Integer,Double,Object}` returning `EvaluationResult<T>` | `int` (32-bit) |
| JavaScript | `evaluate{Boolean,String,Number,Object}` (the OpenFeature JS SDK has one number type) | n/a |
| Python (native and WASM) | `evaluate_{boolean,string,integer,float,object}` returning a details dict | `int`, limited to the i64 range |

`evaluateFlag` stays because providers and the golden tests need the raw result.

### Coercion rule

Every typed method applies this rule in the wrapper; the Rust API's typed evaluation
(`apply_type_check`) applies the same one.

| Requested | Accepted values | Converted | Otherwise |
|---|---|---|---|
| boolean | JSON `true` / `false` | none | `TYPE_MISMATCH` |
| string | a JSON string | none | `TYPE_MISMATCH` (no number-to-string conversion) |
| integer | a JSON number with an integral value (`2`, `2.0`) inside the target type's range | to the integer type | `TYPE_MISMATCH` for `1.5`, out-of-range values and `true` |
| float | any JSON number | an integer becomes a float (above 2^53 precision follows IEEE double) | `TYPE_MISMATCH` (`true` is not a number) |
| object | a JSON object | deep copy | `TYPE_MISMATCH` for arrays and primitives |

- The integer conversion is **lossless or it fails**: values are never truncated or saturated
  (testbed `errors.feature`, "Type mismatch").
- **On a mismatch** the result has reason `ERROR`, error code `TYPE_MISMATCH`, the caller's default
  as value, no variant, and the flag's merged metadata as flag metadata (OF 1.3.4 returns the
  default; flagd's Flag Metadata section says erroneous flags return their metadata).
- **No value**: when the flag has no default variant, or its targeting returned `null` and there is
  no default variant, the result is the caller's default, reason `DEFAULT`, no error (testbed
  `no-default-variant.feature`). Targeting that returns `null` resolves to the flag's default
  variant (value and variant of that variant, reason `DEFAULT`); it is the caller's default only
  when there is no default variant.
- A result that already carries an error code MUST NOT be coerced.

### Error signalling

| Category | Signal | Error code / exception |
|---|---|---|
| **Caller misuse**: null key, null configuration, null context where the language has null, a call after close, invalid constructor options, a module that is missing or lacks exports | **throw**. In Go the constructor returns an `error`; after `Close` an evaluation returns an `ERROR` / `GENERAL` result with a "closed" message, and an update returns `success: false` with a "closed" error | the language's standard exception: `IllegalArgumentException` / `IllegalStateException`, `ArgumentNullException` / `ObjectDisposedException`, `TypeError` / `ValueError` / `RuntimeError`; `EvaluatorException` only for construction failures |
| Empty key, unknown key, **no configuration loaded** (including after a rejected first update) | result | `ERROR` / `FLAG_NOT_FOUND`, with the flag-set metadata; never `PROVIDER_NOT_READY`: the evaluator has no readiness state |
| **Rejected configuration**: invalid JSON or YAML, schema error (strict mode), `MAX_JSON_DEPTH` or size limit (a `$ref` limit fails only its flag), bad compile-cache payload | update result `success: false` and `error`; state, metadata and caches stay unchanged | none |
| **Oversized configuration** (over 100 MB) | the same as a rejected configuration | none |
| **Oversized context** (over 1 MB, measured on what is sent after filtering) | result | `ERROR` / `INVALID_CONTEXT` |
| Context that cannot be serialized (cycles, unsupported types) | result | `ERROR` / `INVALID_CONTEXT` |
| Rule evaluation error, invalid context JSON | result (from the core) | `ERROR` / `PARSE_ERROR` |
| **Trap** during an evaluation | result; the instance is retired and the pool refills | `ERROR` / `GENERAL` |
| Trap during an update | `success: false`; the loader is retired | none |
| **Decode error** (a binary code that doesn't fit the variant table, bad extras) | result | `ERROR` / `GENERAL` |
| Decode error of the update or prepare output | `success: false` | none |

All error codes are from OF `types.md`. The flagd-api adapters (Go `Resolve*`, Java `resolve*`,
`setFlags`) keep their interface's idiom: Go returns a `*ResolutionError` for every `ERROR` result and
`setFlags` throws `FlagStoreException` on `success: false`. On `TYPE_MISMATCH` the Go `Resolve*`
also return the variant, as flagd/core does; providers ignore it on an error, so the result a
provider reports has no variant. They are adapters on top of this contract, not exceptions to it.

### Update result

The public type is `{ success: bool, error: string | null, changedFlags: list<string> }`; `error` is a message, never an exception object, and null on success.

- `changedFlags` is always a list: empty on failure, and never null in either mode.
- `changedFlags` is computed by the wrapper from the flags' definition hashes, in both modes:
  the flags added, removed, or with a different hash than the configuration that was serving,
  sorted. A rejected update changes nothing, so the next one is compared with the configuration
  still serving.
- `flagIndices`, `requiredContextKeys` and `preEvaluated` are private: they are module plumbing
  (from `load_flags`' per-flag entries or `prepare_flags`), null in compile-cache mode, and
  mutable aliases of the caches in some wrappers. They stay internal
  and wrappers MUST keep consuming them: `preEvaluated` drives the host-side short-circuit for static,
  disabled and unknown flags, `requiredContextKeys` the context filtering, and `flagIndices` the
  index-based calls into the module. Only the public result type drops them.
- The flag-set metadata is not part of the result; read it with the getter.

### Flag-set metadata getter

`getFlagSetMetadata()` (Go `FlagSetMetadata()`, Python `get_flag_set_metadata()`) exists in every
binding and:

- returns a **copy or a read-only view**, never the live map;
- returns an **empty map, never null**, also before the first update;
- is replaced **only by a successful update**;
- **strips `$`-prefixed keys**, like the metadata on results, so there is one definition of
  flag-set metadata.

### Disabled flags

A disabled flag returns reason `DISABLED`, **no error code**, no error message and no variant. The
value is the caller's default (typed methods) or null (`evaluateFlag`); the flag metadata is the
flag's metadata merged over the flag set's. `isError` is false.

OF `types.md` defines `DISABLED` as a reason and has no error code for it; flagd's evaluator
returns the reason with no error, and testbed `disabled.feature` expects reason `DISABLED` and the
default value.

### Result shape

| Field | Rule |
|---|---|
| value | the raw JSON value; null when there is no variant (typed methods: the default) |
| variant | **null** when there is none |
| reason | a string; the standard ones are offered as constants; custom `resolve` reasons pass through |
| error code | null on success; `isError` is true exactly when the error code is not null |
| error message | only when there is an error (OF 2.3.2) |
| flag metadata | an **empty map when there is none** (OF 1.4.14); a fresh copy per result, never a shared mutable cache object |

The core's `FALLBACK` is reported as `DEFAULT` at the public surface (see [Results](#results)). The
one documented exception is the Go flagd-api adapter (`Resolve*Value`), which returns
`ReasonFallback` (`FALLBACK`) when a flag has no value: it is the flagd-api's reason for that case,
the reason flagd/core's evaluator returns, and what the flagd api-testkit requires. The provider
reports it as `DEFAULT`, as the testbed expects (decided in
[#254](https://github.com/open-feature/flagd-evaluator/issues/254)). The Go `EvaluateFlag` reports
`DEFAULT`.

### Lifecycle

`close` / `dispose` is idempotent. After it, every evaluation (including flags answered on the host)
and every update throws the language's "closed" exception; in Go an evaluation returns an `ERROR` /
`GENERAL` result and an update returns `success: false`, both with a "closed" message. Python native has `close()` like the other bindings.

### Conformance

Bindings and the core are brought in line by these tickets, all part of
[#225](https://github.com/open-feature/flagd-evaluator/issues/225):

- core: [#250](https://github.com/open-feature/flagd-evaluator/issues/250) (disabled, no configuration, oversized context),
  [#251](https://github.com/open-feature/flagd-evaluator/issues/251) (integer coercion, size limits in the Rust API)
- shared fixture: [#252](https://github.com/open-feature/flagd-evaluator/issues/252)
- all bindings: [#253](https://github.com/open-feature/flagd-evaluator/issues/253) (update result and getter)
- per binding: Go [#254](https://github.com/open-feature/flagd-evaluator/issues/254), Java [#255](https://github.com/open-feature/flagd-evaluator/issues/255),
  .NET [#256](https://github.com/open-feature/flagd-evaluator/issues/256), JavaScript [#257](https://github.com/open-feature/flagd-evaluator/issues/257),
  Python [#258](https://github.com/open-feature/flagd-evaluator/issues/258)

Until a ticket is closed, its binding or the core differs from this section, and this section wins.

## Common Workflows

### Adding a custom operator

1. Add a file in `src/operators/` implementing `datalogic_rs::CustomOperator`
2. Register it in `create_evaluator()` in `src/operators/mod.rs`
3. Add unit tests and tests in `tests/integration_tests.rs`
4. Document it in README.md under "Custom Operators"

### Changing evaluation

1. Evaluation lives in `src/evaluator.rs` (`FlagEvaluator`, `BinaryPlan`); the compile-cache path in `src/compile_cache.rs`
2. Context filtering, measuring and enrichment for the Rust API happen in `view_eval_context()`, straight into the evaluation arena
3. Regenerate the golden results (`UPDATE_GOLDEN=1 cargo test --test golden_results_tests`) and run every wrapper's golden test
4. Rebuild and commit the WASM (`./scripts/build-wasm.sh`)

### Changing an export

1. Keep the [WASM Exports](#wasm-exports) table and the wrappers in step: every wrapper checks the exports it needs when it loads the module
2. Read inputs with `str_from_memory()`, return JSON with `string_to_memory()`
3. Document caller responsibilities in the export's doc comment

## Dependencies

| Crate | Purpose |
|-------|---------|
| `datalogic-rs` (pinned, `=5.9.0`) | JSON Logic engine |
| `serde`, `serde_json` | JSON |
| `serde_yaml` | YAML configurations |
| `boon` | JSON Schema validation |
| `murmurhash3` | Hash for `fractional` |
| `ahash` | Hash maps, without AES-NI (`compile-time-rng`) |
| `getrandom` (wasm32 only) | Custom backend for `ahash` seeding |

Dev: `cucumber` and `tokio` (Gherkin tests, see [tests/GHERKIN_TESTS.md](tests/GHERKIN_TESTS.md)), `criterion` (benchmarks).

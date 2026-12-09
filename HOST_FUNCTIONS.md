# Host Functions

The flagd-evaluator WASM module imports **no host functions**: it can be instantiated with an
empty import object in every runtime (Java/Endive, Go/wazero, JavaScript, .NET/Wasmtime,
Python/wasmtime).

## `$flagd.timestamp`

The module has no clock. The evaluation exports (`evaluate_by_index_bin`, `eval_cached_bin`,
`eval_compile_bin`) take the current Unix time in seconds as their last argument (`i64`), and
the module sets `$flagd.timestamp` to it (see "Context" in
[ARCHITECTURE.md](ARCHITECTURE.md#wasm-exports)). Pass whole seconds, not milliseconds.

Randomness (for `ahash` seeding) comes from a custom getrandom backend
(`getrandom_backend="custom"`), and `datalogic-rs` is built without its optional `wasm` feature,
so no wasm-bindgen shims are imported either.

## Testing

Each wrapper evaluates the golden results (`tests/fixtures/evaluation-golden.jsonl`), including
rules that read `$flagd.timestamp`, through its public API; the Python WASM tests also check that
the module has no imports.

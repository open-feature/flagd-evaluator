//! # flagd-evaluator
//!
//! A WebAssembly-based JSON Logic evaluator with custom operators for feature flag evaluation.
//!
//! This library is designed to work with Endive (pure Java WebAssembly runtime) and other
//! WASM runtimes. It provides a minimal API for evaluating JSON Logic rules with support for
//! custom operators like `fractional` for A/B testing.
//!
//! ## Features
//!
//! - **JSON Logic Evaluation**: Full support for standard JSON Logic operations via `datalogic-rs`
//! - **Custom Operators**: Support for feature-flag specific operators like `fractional` and
//!   `sem_ver` - all registered via the `datalogic_rs::Operator` trait. Additional operators
//!   like `starts_with` and `ends_with` are provided by datalogic-rs.
//! - **Feature Flag Evaluation**: State-based flag evaluation following the flagd provider specification
//! - **Memory Safe**: Clean memory management with explicit alloc/dealloc functions
//! - **Zero JNI**: Works with pure Java WASM runtimes like Endive
//!
//! ## Exported Functions
//!
//! The WASM ABI is documented in ARCHITECTURE.md:
//!
//! - `alloc` / `dealloc`: allocate and free WASM linear memory
//! - `update_state`, `set_validation_mode`: load the flag configuration
//! - `evaluate_by_index_bin`, `variant_table`, `binary_result_message`: evaluate a flag by the
//!   index from `flagIndices` and rebuild the result on the host
//! - `prepare_flags`, `eval_cached_bin`, `eval_compile_bin`, `clear_cache`, `cache_len`: the
//!   per-instance compile cache
//!
//! Evaluation results as JSON ([`EvaluationResult`]) are part of the Rust API only.

use std::panic;
use std::sync::Once;

static PANIC_HOOK_INIT: Once = Once::new();

// Provide a custom getrandom backend for WASM so ahash's runtime-rng feature
// (which XORs a runtime-random value into the compile-time seed) doesn't panic.
// Filling with zeros is safe: ahash already has a good compile-time seed from
// const-random, and this evaluator has no cryptographic randomness requirements.
#[cfg(target_arch = "wasm32")]
#[no_mangle]
unsafe extern "Rust" fn __getrandom_v03_custom(
    dest: *mut u8,
    len: usize,
) -> Result<(), getrandom::Error> {
    // SAFETY: caller guarantees dest..dest+len is valid writable memory.
    unsafe { core::ptr::write_bytes(dest, 0, len) };
    Ok(())
}

// WASM is single-threaded, so we can use RefCell for better semantics.
// For native targets (testing, library usage), we use Mutex for thread safety.

#[cfg(target_family = "wasm")]
mod wasm_evaluator {
    use super::*;
    use std::cell::RefCell;

    /// A wrapper that makes RefCell Sync for WASM.
    ///
    /// # Safety
    /// This is safe because WASM is guaranteed to be single-threaded.
    /// The Sync impl allows using RefCell in static context.
    struct SyncRefCell<T>(RefCell<T>);

    // SAFETY: WASM is single-threaded, so this is safe.
    unsafe impl<T> Sync for SyncRefCell<T> {}

    static WASM_EVALUATOR: SyncRefCell<Option<evaluator::FlagEvaluator>> =
        SyncRefCell(RefCell::new(None));

    /// Get or initialize the global WASM evaluator instance.
    pub fn with_evaluator<F, R>(f: F) -> R
    where
        F: FnOnce(&mut evaluator::FlagEvaluator) -> R,
    {
        let mut borrow = WASM_EVALUATOR.0.borrow_mut();
        let evaluator =
            borrow.get_or_insert_with(|| evaluator::FlagEvaluator::new(ValidationMode::Strict));
        f(evaluator)
    }
}

#[cfg(not(target_family = "wasm"))]
mod wasm_evaluator {
    use super::*;
    use std::sync::{Mutex, OnceLock};

    static WASM_EVALUATOR: OnceLock<Mutex<evaluator::FlagEvaluator>> = OnceLock::new();

    /// Get or initialize the global evaluator instance (thread-safe for native).
    pub fn with_evaluator<F, R>(f: F) -> R
    where
        F: FnOnce(&mut evaluator::FlagEvaluator) -> R,
    {
        let mutex = WASM_EVALUATOR
            .get_or_init(|| Mutex::new(evaluator::FlagEvaluator::new(ValidationMode::Strict)));
        // Recover from a poisoned mutex by reclaiming the inner value.
        // Mutex poisoning only occurs if a thread panicked while holding the lock;
        // since WASM exports use catch_unwind, poisoning should not happen in practice,
        // but we handle it gracefully for robustness in native/test contexts.
        let mut guard = mutex.lock().unwrap_or_else(|e| e.into_inner());
        f(&mut guard)
    }
}

// Import optional host function for getting current time
// If the host doesn't provide this, we'll fall back to a default value
#[cfg(target_family = "wasm")]
#[link(wasm_import_module = "host")]
extern "C" {
    /// Gets the current Unix timestamp in seconds from the host environment.
    ///
    /// This function should be provided by the host (e.g., Java/Endive) to supply
    /// the current time for $flagd.timestamp context enrichment.
    ///
    /// # Returns
    /// Unix timestamp in seconds since epoch (1970-01-01 00:00:00 UTC)
    #[link_name = "get_current_time_unix_seconds"]
    fn host_get_current_time() -> u64;
}

/// Initialize panic hook to prevent unreachable instructions in WASM
fn init_panic_hook() {
    PANIC_HOOK_INIT.call_once(|| {
        panic::set_hook(Box::new(|panic_info| {
            let msg = if let Some(s) = panic_info.payload().downcast_ref::<&str>() {
                *s
            } else if let Some(s) = panic_info.payload().downcast_ref::<String>() {
                s.as_str()
            } else {
                "Unknown panic"
            };

            let location = if let Some(location) = panic_info.location() {
                format!(
                    " at {}:{}:{}",
                    location.file(),
                    location.line(),
                    location.column()
                )
            } else {
                String::new()
            };

            // This will be visible in the host runtime's error output
            eprintln!("PANIC in WASM module: {}{}", msg, location);
        }));
    });
}

pub mod binary_result;
pub mod compile_cache;
pub mod error;
pub mod evaluator;
pub mod memory;
pub mod model;
pub mod operators;
pub mod types;
pub mod validation;
pub mod yaml;

/// Gets the current Unix timestamp in seconds.
///
/// This function attempts to call the host-provided `get_current_time_unix_seconds` function.
/// If the host doesn't provide this function (linking error), or if calling it fails,
/// it defaults to returning 0.
///
/// # Returns
/// Unix timestamp in seconds, or 0 if unavailable
pub fn get_current_time() -> u64 {
    #[cfg(target_family = "wasm")]
    {
        // In WASM, try to call the host function
        // If it's not provided, this will cause a link error that we catch
        std::panic::catch_unwind(|| unsafe { host_get_current_time() }).unwrap_or(0)
    }
    #[cfg(not(target_family = "wasm"))]
    {
        // In native code (tests, CLI), use SystemTime
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_secs())
            .unwrap_or(0)
    }
}

pub mod limits;
use limits::{MAX_CONFIG_BYTES, MAX_CONTEXT_BYTES};

pub use error::{ErrorType, EvaluatorError};
pub use evaluator::{FlagEvaluator, ValidationMode};
pub use memory::{
    bytes_to_memory, pack_ptr_len, string_from_memory, string_to_memory, unpack_ptr_len,
    wasm_alloc, wasm_dealloc,
};
pub use model::{FeatureFlag, ParsingResult, UpdateStateResponse};
pub use operators::create_evaluator;
pub use types::{ErrorCode, EvaluationResult, ResolutionReason};
pub use validation::{validate_flags_config, ValidationError, ValidationResult};

/// Re-exports for external access to allocation functions.
///
/// These are the primary memory management functions that should be used
/// by the host runtime (e.g., Java via Endive).
#[no_mangle]
pub extern "C" fn alloc(len: u32) -> *mut u8 {
    wasm_alloc(len)
}

#[no_mangle]
pub extern "C" fn dealloc(ptr: *mut u8, len: u32) {
    wasm_dealloc(ptr, len)
}

/// Sets the validation mode for flag state updates (WASM export).
///
/// This function controls how validation errors are handled when updating flag state.
///
/// # Arguments
/// * `mode` - Validation mode: 0 = Strict (reject invalid configs), 1 = Permissive (accept with warnings)
///
/// # Returns
/// A packed u64 containing the pointer (upper 32 bits) and length (lower 32 bits)
/// of the response JSON string.
///
/// # Response Format
/// ```json
/// {
///   "success": true|false,
///   "error": null|"error message"
/// }
/// ```
///
/// # Example (from Java via Endive)
/// ```java
/// // Set to permissive mode (1)
/// long result = instance.export("set_validation_mode").apply(1L)[0];
///
/// // Set to strict mode (0) - this is the default
/// long result = instance.export("set_validation_mode").apply(0L)[0];
/// ```
///
/// # Safety
/// The caller must ensure:
/// - The mode value is either 0 (Strict) or 1 (Permissive)
/// - The caller will free the returned memory using `dealloc`
#[export_name = "set_validation_mode"]
pub extern "C" fn set_validation_mode_wasm(mode: u32) -> u64 {
    let validation_mode = match mode {
        0 => ValidationMode::Strict,
        1 => ValidationMode::Permissive,
        _ => {
            let response = serde_json::json!({
                "success": false,
                "error": "Invalid validation mode. Use 0 for Strict or 1 for Permissive."
            })
            .to_string();
            return string_to_memory(&response);
        }
    };

    // Update validation mode on the singleton evaluator
    wasm_evaluator::with_evaluator(|eval| {
        eval.set_validation_mode(validation_mode);
    });

    let response = serde_json::json!({
        "success": true,
        "error": null
    })
    .to_string();

    string_to_memory(&response)
}

/// Updates the feature flag state with a new configuration.
///
/// This function parses the provided JSON configuration and stores it in
/// thread-local storage for later evaluation. It also detects which flags
/// have changed by comparing the new configuration with the previous state.
///
/// # Arguments
/// * `config_ptr` - Pointer to the JSON configuration string in WASM memory
/// * `config_len` - Length of the JSON configuration string
///
/// # Returns
/// A packed u64 containing the pointer (upper 32 bits) and length (lower 32 bits)
/// of the response JSON string. The response includes a list of changed flag keys.
///
/// # Response Format
/// ```json
/// {
///   "success": true|false,
///   "error": null|"error message",
///   "changedFlags": ["flag1", "flag2", ...]
/// }
/// ```
///
/// The `changedFlags` array contains the keys of all flags that were:
/// - Added (present in new config but not in old)
/// - Removed (present in old config but not in new)
/// - Mutated (default variant, targeting rules, or metadata changed)
///
/// # Safety
/// The caller must ensure:
/// - `config_ptr` points to valid memory
/// - The memory region is valid UTF-8
/// - The caller will free the returned memory using `dealloc`
#[no_mangle]
pub extern "C" fn update_state(config_ptr: *const u8, config_len: u32) -> u64 {
    let response = update_state_internal(config_ptr, config_len);
    string_to_memory(&response)
}

/// Internal implementation of update_state.
fn update_state_internal(config_ptr: *const u8, config_len: u32) -> String {
    // Initialize panic hook for better error messages
    init_panic_hook();

    // Reject oversized payloads before touching memory
    if config_len as usize > MAX_CONFIG_BYTES {
        return serde_json::json!({
            "success": false,
            "error": format!(
                "Config size ({} bytes) exceeds the maximum allowed size of {} bytes (100 MB)",
                config_len, MAX_CONFIG_BYTES
            ),
            "changedFlags": null
        })
        .to_string();
    }

    // SAFETY: The caller guarantees valid memory regions
    let config_str = match unsafe { string_from_memory(config_ptr, config_len) } {
        Ok(s) => s,
        Err(e) => {
            return serde_json::json!({
                "success": false,
                "error": format!("Failed to read configuration: {}", e),
                "changedFlags": null
            })
            .to_string()
        }
    };

    // Auto-detect format: JSON starts with '{', everything else is treated as YAML.
    let method: fn(&mut evaluator::FlagEvaluator, &str) -> Result<_, String> =
        if config_str.trim_start().starts_with('{') {
            |eval, s| eval.update_state(s)
        } else {
            |eval, s| eval.update_state_from_yaml(s)
        };

    // Parse and store the configuration using the singleton evaluator
    wasm_evaluator::with_evaluator(|eval| {
        match method(eval, &config_str) {
            Ok(response) => {
                // Convert UpdateStateResponse to JSON
                serde_json::to_string(&response).unwrap_or_else(|e| {
                    serde_json::json!({
                        "success": false,
                        "error": format!("Failed to serialize response: {}", e),
                        "changedFlags": null
                    })
                    .to_string()
                })
            }
            Err(e) => serde_json::json!({
                "success": false,
                "error": e,
                "changedFlags": null
            })
            .to_string(),
        }
    })
}

thread_local! {
    /// The error message of the last binary result, read with
    /// [`binary_result_message`]. Kept until the next binary evaluation.
    static BINARY_MESSAGE: std::cell::RefCell<String> = const { std::cell::RefCell::new(String::new()) };
}

/// Runs a binary evaluation: `f` returns the code and writes the message, if
/// any, into the [`binary_result_message`] buffer (cleared first, reused
/// across calls). A panic becomes a GENERAL error.
fn run_binary(f: impl FnOnce(&mut String) -> u32) -> u32 {
    init_panic_hook();
    BINARY_MESSAGE.with(|m| {
        let mut m = m.borrow_mut();
        m.clear();
        let message = &mut *m;
        std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| f(message))).unwrap_or_else(|_| {
            let e = binary_result::BinaryResult::error(
                &ResolutionReason::Error,
                &ErrorCode::General,
                "Evaluation panic".to_string(),
            );
            emit_binary(&e, &mut m)
        })
    })
}

/// Writes a [`binary_result::BinaryResult`]: its message into `message`,
/// replacing what was written; returns its code.
fn emit_binary(result: &binary_result::BinaryResult, message: &mut String) -> u32 {
    message.clear();
    if let Some(m) = &result.message {
        message.push_str(m);
    }
    result.code
}

/// Evaluates a feature flag by numeric index and returns a binary result.
///
/// The evaluation of [`FlagEvaluator::evaluate_flag_by_index_str`] (the
/// context is used as given when it has `$flagd`, else filtered and enriched),
/// packed into one `i32`: no result memory is allocated and nothing has to be
/// freed. The bit layout is documented in [`binary_result`] and
/// ARCHITECTURE.md.
///
/// The host rebuilds the result from the code and the table it fetched with
/// [`variant_table`] after each `update_state`. When the code has bit 30
/// (`HAS_MESSAGE`) set, the host reads the error message with
/// [`binary_result_message`] before its next evaluation call.
///
/// # Safety
/// The caller must ensure `context_ptr` points to `context_len` readable bytes
/// (or is null with `context_len` = 0). Input buffers are not freed.
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn evaluate_by_index_bin(
    flag_index: u32,
    context_ptr: *const u8,
    context_len: u32,
) -> u32 {
    evaluate_by_index(flag_index, context_ptr, context_len, None)
}

/// [`evaluate_by_index_bin`] with `$flagd.timestamp` given by the host
/// (prototype, #135): the host sends the filtered context **without**
/// `$flagd` (and may leave out an empty `targetingKey`); the module adds
/// `$flagd.flagKey`, `$flagd.timestamp` = `timestamp` and, if absent,
/// `targetingKey: ""`, replacing a `$flagd` of the caller. No host import is
/// called.
///
/// # Safety
/// As [`evaluate_by_index_bin`].
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn evaluate_by_index_bin_ts(
    flag_index: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    evaluate_by_index(flag_index, context_ptr, context_len, Some(timestamp))
}

/// The body of [`evaluate_by_index_bin`] and [`evaluate_by_index_bin_ts`].
fn evaluate_by_index(
    flag_index: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: Option<i64>,
) -> u32 {
    run_binary(|message| {
        wasm_evaluator::with_evaluator(|eval| {
            if eval.get_state().is_none() {
                return emit_binary(
                    &binary_result::BinaryResult::error(
                        &ResolutionReason::Error,
                        &ErrorCode::FlagNotFound,
                        "Flag state not initialized. Call update_state first.".to_string(),
                    ),
                    message,
                );
            }
            // SAFETY: The caller guarantees valid memory regions
            let context = match unsafe { context_from_memory(context_ptr, context_len) } {
                Ok(v) => v,
                Err(e) => {
                    return emit_binary(&binary_result::BinaryResult::from_variantless(e), message)
                }
            };
            eval.evaluate_by_index_ts_into(flag_index, context, timestamp, message)
        })
    })
}

/// The error message of the last binary result (`evaluate_by_index_bin`,
/// `eval_cached_bin`, `eval_compile_bin`) whose code has bit 30
/// (`HAS_MESSAGE`) set.
///
/// # Returns
/// A packed u64 (pointer in the upper 32 bits, length in the lower 32 bits) of
/// the UTF-8 message, in a buffer the module owns: do **not** `dealloc` it.
/// It stays valid until the next binary evaluation call. Length 0 when the
/// last binary result had no message.
#[no_mangle]
pub extern "C" fn binary_result_message() -> u64 {
    BINARY_MESSAGE.with(|m| {
        let m = m.borrow();
        pack_ptr_len(m.as_ptr(), m.len() as u32)
    })
}

/// Returns the variant table of the current configuration, for hosts using
/// [`evaluate_by_index_bin`]: a JSON array with one entry per flag index,
///
/// ```json
/// [{"key": "my-flag", "variants": [["off", false], ["on", true]], "flagMetadata": {"team": "a"}}]
/// ```
///
/// with each flag's `[name, value]` pairs sorted by name (byte-wise over
/// UTF-8; variant index `i` is `variants[i]`) and the metadata of its results
/// without an error (absent when there is none). `[]` before the first
/// successful `update_state`. Call it once after every successful
/// `update_state`.
///
/// # Returns
/// A packed u64 (pointer in the upper 32 bits, length in the lower 32 bits) of
/// the JSON text. The caller must free it with `dealloc`.
#[no_mangle]
pub extern "C" fn variant_table() -> u64 {
    let json = wasm_evaluator::with_evaluator(|eval| {
        serde_json::to_string(&eval.variant_table()).unwrap_or_else(|_| "[]".to_string())
    });
    string_to_memory(&json)
}

// ============================================================================
// Spike: per-instance compile cache (see `compile_cache`)
// ============================================================================

/// Validates and parses a configuration once, returning the update_state
/// response plus `cacheFlags`: `{flagKey: {hash, payload}}` for every flag that
/// needs targeting. Keeps no state in this instance.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes.
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn prepare_flags(config_ptr: *const u8, config_len: u32) -> u64 {
    init_panic_hook();
    let response = std::panic::catch_unwind(|| {
        // SAFETY: The caller guarantees valid memory regions
        let config = match unsafe { memory::str_from_memory(config_ptr, config_len) } {
            Ok(s) => s,
            Err(e) => return serde_json::json!({"success": false, "error": e}).to_string(),
        };
        let mode = wasm_evaluator::with_evaluator(|e| e.validation_mode());
        serde_json::to_string(&compile_cache::prepare_flags(config, mode)).unwrap_or_else(|e| {
            serde_json::json!({"success": false, "error": e.to_string()}).to_string()
        })
    })
    .unwrap_or_else(|_| r#"{"success":false,"error":"prepare_flags panic"}"#.to_string());
    string_to_memory(&response)
}

/// Evaluates the cached flag `hash` (see [`compile_cache::eval_cached_bin`])
/// as a binary result (see [`evaluate_by_index_bin`]): returns `CACHE_MISS`
/// (`0x07FFFFFF`) when `hash` is not cached, else the code. The variant table entry of a cached flag comes from its payload
/// (see ARCHITECTURE.md).
///
/// # Safety
/// `context_ptr` must point to `context_len` readable bytes (or be null).
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_cached_bin(hash: u64, context_ptr: *const u8, context_len: u32) -> u32 {
    eval_cached(hash, context_ptr, context_len, None)
}

/// [`eval_cached_bin`] with the host's `$flagd.timestamp` (prototype, see
/// [`evaluate_by_index_bin_ts`]).
///
/// # Safety
/// As [`eval_cached_bin`].
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_cached_bin_ts(
    hash: u64,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    eval_cached(hash, context_ptr, context_len, Some(timestamp))
}

/// The body of [`eval_cached_bin`] and [`eval_cached_bin_ts`].
fn eval_cached(hash: u64, context_ptr: *const u8, context_len: u32, timestamp: Option<i64>) -> u32 {
    run_binary(|message| {
        // SAFETY: The caller guarantees valid memory regions
        let context = match unsafe { context_from_memory(context_ptr, context_len) } {
            Ok(v) => v,
            Err(e) => {
                return emit_binary(&binary_result::BinaryResult::from_variantless(e), message)
            }
        };
        compile_cache::eval_cached_ts_into(hash, context, timestamp, message)
            .unwrap_or(binary_result::CACHE_MISS)
    })
}

/// Compiles the flag payload, caches it under `hash` and evaluates it (see
/// [`compile_cache::eval_compile_bin`]), as a binary result (see
/// [`evaluate_by_index_bin`]).
///
/// # Safety
/// `flag_ptr` / `context_ptr` must point to readable bytes of the given lengths.
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_compile_bin(
    hash: u64,
    flag_ptr: *const u8,
    flag_len: u32,
    context_ptr: *const u8,
    context_len: u32,
) -> u32 {
    eval_compile(hash, flag_ptr, flag_len, context_ptr, context_len, None)
}

/// [`eval_compile_bin`] with the host's `$flagd.timestamp` (prototype, see
/// [`evaluate_by_index_bin_ts`]).
///
/// # Safety
/// As [`eval_compile_bin`].
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_compile_bin_ts(
    hash: u64,
    flag_ptr: *const u8,
    flag_len: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    eval_compile(
        hash,
        flag_ptr,
        flag_len,
        context_ptr,
        context_len,
        Some(timestamp),
    )
}

/// The body of [`eval_compile_bin`] and [`eval_compile_bin_ts`].
fn eval_compile(
    hash: u64,
    flag_ptr: *const u8,
    flag_len: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: Option<i64>,
) -> u32 {
    run_binary(|message| {
        // SAFETY: The caller guarantees valid memory regions
        let payload = match unsafe { memory::str_from_memory(flag_ptr, flag_len) } {
            Ok(s) => s,
            Err(e) => {
                return emit_binary(
                    &binary_result::BinaryResult::error(
                        &ResolutionReason::Error,
                        &ErrorCode::ParseError,
                        format!("Failed to read flag payload: {}", e),
                    ),
                    message,
                )
            }
        };
        // SAFETY: The caller guarantees valid memory regions
        let context = match unsafe { context_from_memory(context_ptr, context_len) } {
            Ok(v) => v,
            Err(e) => {
                return emit_binary(&binary_result::BinaryResult::from_variantless(e), message)
            }
        };
        compile_cache::eval_compile_ts_into(hash, payload, context, timestamp, message)
    })
}

/// Drops every cached flag in this instance; returns how many there were.
#[no_mangle]
pub extern "C" fn clear_cache() -> u32 {
    compile_cache::clear_cache() as u32
}

/// Number of flags cached in this instance.
#[no_mangle]
pub extern "C" fn cache_len() -> u32 {
    compile_cache::cache_len() as u32
}

/// Reads an evaluation context (JSON text) from a WASM memory pointer,
/// without copying it. The JSON is parsed later, straight into the
/// evaluation arena.
///
/// Returns `Ok("")` when the pointer is null or the length is zero (no context
/// provided). Returns `Err(EvaluationResult)` for a size or UTF-8 error.
///
/// # Safety
/// `context_ptr` must point to valid memory of at least `context_len` bytes, or be null,
/// and stay valid for the returned lifetime.
#[allow(clippy::result_large_err)]
unsafe fn context_from_memory<'a>(
    context_ptr: *const u8,
    context_len: u32,
) -> Result<&'a str, EvaluationResult> {
    if context_ptr.is_null() || context_len == 0 {
        return Ok("");
    }

    if context_len as usize > MAX_CONTEXT_BYTES {
        return Err(EvaluationResult::error(
            ErrorCode::ParseError,
            format!(
                "Context size ({} bytes) exceeds the maximum allowed size of {} bytes (1 MB)",
                context_len, MAX_CONTEXT_BYTES
            ),
        ));
    }

    // SAFETY: The caller guarantees valid memory regions
    unsafe { memory::str_from_memory(context_ptr, context_len) }.map_err(|e| {
        EvaluationResult::error(
            ErrorCode::ParseError,
            format!("Failed to read context: {}", e),
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    // ============================================================================
    // Library tests using FlagEvaluator directly
    // ============================================================================

    #[test]
    fn test_evaluator_update_state_and_evaluate() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "boolFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "on": true,
                        "off": false
                    },
                    "defaultVariant": "off"
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        assert!(response.success);

        let result = evaluator.evaluate_bool("boolFlag", json!({}));
        assert_eq!(result.value, json!(false));
        assert_eq!(result.variant, Some("off".to_string()));
        assert_eq!(result.reason, ResolutionReason::Static);
    }

    #[test]
    fn test_evaluator_int_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "intFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "small": 10,
                        "large": 100
                    },
                    "defaultVariant": "small"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_int("intFlag", json!({}));
        assert_eq!(result.value, json!(10));
        assert_eq!(result.variant, Some("small".to_string()));
    }

    #[test]
    fn test_evaluator_float_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "floatFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "pi": 2.5,
                        "e": 2.71
                    },
                    "defaultVariant": "pi"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_float("floatFlag", json!({}));
        assert_eq!(result.value, json!(2.5));
        assert_eq!(result.variant, Some("pi".to_string()));
    }

    #[test]
    fn test_evaluator_string_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "stringFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "hello": "Hello, World!",
                        "goodbye": "Goodbye!"
                    },
                    "defaultVariant": "hello"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_string("stringFlag", json!({}));
        assert_eq!(result.value, json!("Hello, World!"));
        assert_eq!(result.variant, Some("hello".to_string()));
    }

    #[test]
    fn test_evaluator_object_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "objectFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "config1": {"key": "value1"},
                        "config2": {"key": "value2"}
                    },
                    "defaultVariant": "config1"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_flag("objectFlag", json!({}));
        assert_eq!(result.value, json!({"key": "value1"}));
        assert_eq!(result.variant, Some("config1".to_string()));
    }

    #[test]
    fn test_evaluator_with_targeting() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "admin": "admin-value",
                        "user": "user-value"
                    },
                    "defaultVariant": "user",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "role"}, "admin"]},
                            "admin",
                            "user"
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Test admin role
        let result_admin = evaluator.evaluate_flag("targetedFlag", json!({"role": "admin"}));
        assert_eq!(result_admin.value, json!("admin-value"));
        assert_eq!(result_admin.variant, Some("admin".to_string()));
        assert_eq!(result_admin.reason, ResolutionReason::TargetingMatch);

        // Test user role
        let result_user = evaluator.evaluate_flag("targetedFlag", json!({"role": "user"}));
        assert_eq!(result_user.value, json!("user-value"));
        assert_eq!(result_user.variant, Some("user".to_string()));
        assert_eq!(result_user.reason, ResolutionReason::TargetingMatch);
    }

    #[test]
    fn test_evaluator_disabled_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "disabledFlag": {
                    "state": "DISABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_bool("disabledFlag", json!({}));
        assert_eq!(result.value, Value::Null);
        assert_eq!(result.reason, ResolutionReason::Disabled);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
    }

    #[test]
    fn test_evaluator_flag_not_found() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "existingFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_flag("nonexistentFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::FlagNotFound);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
    }

    #[test]
    fn test_evaluator_invalid_json_config() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let invalid_config = r#"{"flags": invalid}"#;
        let result = evaluator.update_state(invalid_config);
        assert!(result.is_ok()); // Returns Ok with error in response
        let response = result.unwrap();
        assert!(!response.success);
        assert!(response.error.is_some());
    }

    #[test]
    fn test_evaluator_fractional_targeting() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "abTestFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "control": "control-experience",
                        "treatment": "treatment-experience"
                    },
                    "defaultVariant": "control",
                    "targeting": {
                        "fractional": [
                            ["control", 50],
                            ["treatment", 50]
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_flag("abTestFlag", json!({"targetingKey": "user-123"}));
        assert!(
            result.value == json!("control-experience")
                || result.value == json!("treatment-experience")
        );
        assert_eq!(result.reason, ResolutionReason::TargetingMatch);
    }

    #[test]
    fn test_evaluator_missing_targeting_key() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "a": "variant-a",
                        "b": "variant-b"
                    },
                    "defaultVariant": "a",
                    "targeting": {
                        "fractional": [
                            ["a", 50],
                            ["b", 50]
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Missing (or empty) targetingKey: the fractional shorthand has no
        // bucketing input, returns null, and the default variant is used
        // (flagd ADR fractional-non-string-rand-units).
        let result = evaluator.evaluate_flag("testFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::Default);
        assert_eq!(result.value, json!("variant-a"));

        let result = evaluator.evaluate_flag("testFlag", json!({"targetingKey": ""}));
        assert_eq!(result.reason, ResolutionReason::Default);

        // A non-string targetingKey is rejected the same way.
        let result = evaluator.evaluate_flag("testFlag", json!({"targetingKey": 42}));
        assert_eq!(result.reason, ResolutionReason::Default);
    }

    #[test]
    fn test_evaluator_unknown_variant_from_targeting() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "brokenFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "valid": "valid-value"
                    },
                    "defaultVariant": "valid",
                    "targeting": {
                        "if": [
                            true,
                            "unknown-variant",
                            "valid"
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_flag("brokenFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::General));
    }

    #[test]
    fn test_evaluator_complex_targeting() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "complexFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "premium": "premium-tier",
                        "standard": "standard-tier",
                        "basic": "basic-tier"
                    },
                    "defaultVariant": "basic",
                    "targeting": {
                        "if": [
                            {"starts_with": [{"var": "email"}, "admin@"]},
                            "premium",
                            {
                                "if": [
                                    {"sem_ver": [{"var": "appVersion"}, ">=", "2.0.0"]},
                                    "standard",
                                    "basic"
                                ]
                            }
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Admin email
        let result_admin = evaluator.evaluate_flag(
            "complexFlag",
            json!({"email": "admin@example.com", "appVersion": "1.0.0"}),
        );
        assert_eq!(result_admin.value, json!("premium-tier"));

        // Non-admin with new version
        let result_standard = evaluator.evaluate_flag(
            "complexFlag",
            json!({"email": "user@example.com", "appVersion": "2.1.0"}),
        );
        assert_eq!(result_standard.value, json!("standard-tier"));

        // Non-admin with old version
        let result_basic = evaluator.evaluate_flag(
            "complexFlag",
            json!({"email": "user@example.com", "appVersion": "1.5.0"}),
        );
        assert_eq!(result_basic.value, json!("basic-tier"));
    }

    #[test]
    fn test_evaluator_flagd_properties() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "enrichedFlag": {
                    "state": "ENABLED",
                    "variants": {
                        "verified": "properties-present",
                        "failed": "properties-missing"
                    },
                    "defaultVariant": "failed",
                    "targeting": {
                        "if": [
                            {
                                "and": [
                                    {"==": [{"var": "$flagd.flagKey"}, "enrichedFlag"]},
                                    {">": [{"var": "$flagd.timestamp"}, 0]}
                                ]
                            },
                            "verified",
                            "failed"
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_flag("enrichedFlag", json!({}));
        assert_eq!(result.value, json!("properties-present"));
        assert_eq!(result.variant, Some("verified".to_string()));
    }

    #[test]
    fn test_evaluator_type_checking_bool() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "stringFlag": {
                    "state": "ENABLED",
                    "variants": {"val": "string-value", "alt": "alternative-value"},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_bool("stringFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::TypeMismatch));
    }

    #[test]
    fn test_evaluator_type_checking_string() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "boolFlag": {
                    "state": "ENABLED",
                    "variants": {"val": true, "alt": false},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_string("stringFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::FlagNotFound);
    }

    #[test]
    fn test_evaluator_type_checking_int() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "floatFlag": {
                    "state": "ENABLED",
                    "variants": {"val": 3.14, "alt": 2.71},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Integer evaluation should accept floats via coercion
        let result = evaluator.evaluate_int("floatFlag", json!({}));
        assert_eq!(result.value, json!(3));
    }

    #[test]
    fn test_evaluator_type_checking_float() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "intFlag": {
                    "state": "ENABLED",
                    "variants": {"val": 42, "alt": 100},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Float evaluation should accept integers via coercion
        let result = evaluator.evaluate_float("intFlag", json!({}));
        assert_eq!(result.value, json!(42.0));
    }

    #[test]
    fn test_evaluator_type_checking_object() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "stringFlag": {
                    "state": "ENABLED",
                    "variants": {"val": "string-value", "alt": "alternative-value"},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let result = evaluator.evaluate_object("stringFlag", json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::TypeMismatch));
    }

    #[test]
    fn test_evaluator_all_types_flag_not_found() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "existingFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let bool_result = evaluator.evaluate_bool("missingFlag", json!({}));
        assert_eq!(bool_result.reason, ResolutionReason::FlagNotFound);

        let string_result = evaluator.evaluate_string("missingFlag", json!({}));
        assert_eq!(string_result.reason, ResolutionReason::FlagNotFound);

        let int_result = evaluator.evaluate_int("missingFlag", json!({}));
        assert_eq!(int_result.reason, ResolutionReason::FlagNotFound);

        let float_result = evaluator.evaluate_float("missingFlag", json!({}));
        assert_eq!(float_result.reason, ResolutionReason::FlagNotFound);

        let object_result = evaluator.evaluate_object("missingFlag", json!({}));
        assert_eq!(object_result.reason, ResolutionReason::FlagNotFound);
    }

    #[test]
    fn test_evaluator_disabled_flags_all_types() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "disabledBool": {
                    "state": "DISABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                },
                "disabledString": {
                    "state": "DISABLED",
                    "variants": {"val": "text", "alt": "alternative"},
                    "defaultVariant": "val"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        let bool_result = evaluator.evaluate_bool("disabledBool", json!({}));
        assert_eq!(bool_result.value, Value::Null);
        assert_eq!(bool_result.reason, ResolutionReason::Disabled);

        let string_result = evaluator.evaluate_string("disabledString", json!({}));
        assert_eq!(string_result.value, Value::Null);
        assert_eq!(string_result.reason, ResolutionReason::Disabled);
    }

    #[test]
    fn test_evaluator_validation_modes() {
        // Strict mode
        let mut strict_eval = FlagEvaluator::new(ValidationMode::Strict);
        assert_eq!(strict_eval.validation_mode(), ValidationMode::Strict);

        // Permissive mode
        let permissive_eval = FlagEvaluator::new(ValidationMode::Permissive);
        assert_eq!(
            permissive_eval.validation_mode(),
            ValidationMode::Permissive
        );

        // Change mode
        strict_eval.set_validation_mode(ValidationMode::Permissive);
        assert_eq!(strict_eval.validation_mode(), ValidationMode::Permissive);
    }

    #[test]
    fn test_evaluator_clear_state() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();
        assert!(evaluator.get_state().is_some());

        evaluator.clear_state();
        assert!(evaluator.get_state().is_none());
    }

    #[test]
    fn test_evaluator_changed_flags_detection() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let config1 = r#"{
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        let response1 = evaluator.update_state(config1).unwrap();
        assert!(response1.changed_flags.is_some());
        assert_eq!(response1.changed_flags.unwrap(), vec!["flag1"]);

        let config2 = r#"{
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                },
                "flag2": {
                    "state": "ENABLED",
                    "variants": {"off": false, "on": true},
                    "defaultVariant": "off"
                }
            }
        }"#;

        let response2 = evaluator.update_state(config2).unwrap();
        assert!(response2.changed_flags.is_some());
        assert_eq!(response2.changed_flags.unwrap(), vec!["flag2"]);
    }
}

// ============================================================================
// WASM Integration Tests
// ============================================================================

#[cfg(test)]
mod wasm_tests {
    use super::*;
    use serde_json::{json, Value};
    use std::sync::Mutex;

    /// Serialize all WASM tests because they share a process-global evaluator.
    static TEST_LOCK: Mutex<()> = Mutex::new(());

    /// Helper function to reset the WASM singleton evaluator between tests.
    /// Returns the lock guard so the caller holds it for the test's duration.
    fn reset_wasm_evaluator() -> std::sync::MutexGuard<'static, ()> {
        let guard = TEST_LOCK.lock().unwrap();
        wasm_evaluator::with_evaluator(|eval| {
            eval.clear_state();
            eval.set_validation_mode(ValidationMode::Strict);
        });
        guard
    }

    /// Helper to call update_state WASM export
    fn update_state_wasm(config: &str) -> String {
        let config_bytes = config.as_bytes();
        update_state_internal(config_bytes.as_ptr(), config_bytes.len() as u32)
    }

    /// The error message of the last binary result. Packed pointers are
    /// 32-bit (WASM); natively, read the buffer directly.
    fn binary_message() -> String {
        BINARY_MESSAGE.with(|m| m.borrow().clone())
    }

    /// Calls `evaluate_by_index_bin` and rebuilds the result like a host:
    /// from the code, the variant table and the message.
    fn evaluate_index_wasm(index: u32, context: &str) -> EvaluationResult {
        let table = wasm_evaluator::with_evaluator(|eval| {
            serde_json::to_value(eval.variant_table()).unwrap()
        });
        let code = if context.is_empty() {
            evaluate_by_index_bin(index, std::ptr::null(), 0)
        } else {
            evaluate_by_index_bin(index, context.as_ptr(), context.len() as u32)
        };
        let message = binary_message();
        let empty = json!({"key": "", "variants": []});
        let entry = table.get(index as usize).unwrap_or(&empty);
        let variants: Vec<(&str, &Value)> = entry["variants"]
            .as_array()
            .unwrap()
            .iter()
            .map(|pair| (pair[0].as_str().unwrap(), &pair[1]))
            .collect();
        let entry = binary_result::VariantTableEntry {
            key: entry["key"].as_str().unwrap(),
            variants,
            flag_metadata: entry["flagMetadata"]
                .as_object()
                .map(|m| m.clone().into_iter().collect()),
        };
        binary_result::decode(code, Some(&message), &entry)
            .unwrap_or_else(|| panic!("code {code:#010x} does not decode"))
    }

    /// Evaluates a flag by key through the binary export, like a host: the
    /// index comes from the variant table (one entry per index, in order).
    fn evaluate_wasm(flag_key: &str, context: &str) -> EvaluationResult {
        let index = wasm_evaluator::with_evaluator(|eval| {
            eval.variant_table()
                .iter()
                .position(|entry| entry.key == flag_key)
                .expect("flag in the variant table")
        });
        evaluate_index_wasm(index as u32, context)
    }

    #[test]
    fn test_wasm_memory_allocation() {
        // Test alloc and dealloc
        let size = 100;
        let ptr = wasm_alloc(size);
        assert!(!ptr.is_null());

        // Write some data
        unsafe {
            std::ptr::write_bytes(ptr, 0x42, size as usize);
        }

        // Free the memory
        wasm_dealloc(ptr, size);
    }

    #[test]
    fn test_wasm_update_state_export() {
        let _guard = reset_wasm_evaluator();

        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        let response_json = update_state_wasm(config);
        let response: Value = serde_json::from_str(&response_json).unwrap();
        assert_eq!(response["success"], true);
    }

    #[test]
    fn test_wasm_evaluate_export() {
        let _guard = reset_wasm_evaluator();

        let config = r#"{
            "flags": {
                "boolFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "on"
                }
            }
        }"#;

        update_state_wasm(config);

        let result = evaluate_wasm("boolFlag", "{}");
        assert_eq!(result.value, json!(true));
        assert_eq!(result.reason, ResolutionReason::Static);
    }

    #[test]
    fn test_wasm_packed_pointer_format() {
        // Test pack and unpack utilities
        let ptr = 0x12345678 as *mut u8;
        let len = 42;

        let packed = pack_ptr_len(ptr, len);
        let (unpacked_ptr, unpacked_len) = unpack_ptr_len(packed);

        assert_eq!(unpacked_ptr, ptr);
        assert_eq!(unpacked_len, len);
    }

    #[test]
    fn test_wasm_utf8_handling() {
        let _guard = reset_wasm_evaluator();

        let config = r#"{
            "flags": {
                "unicodeFlag": {
                    "state": "ENABLED",
                    "variants": {"emoji": "Hello 👋 World 🌍"},
                    "defaultVariant": "emoji"
                }
            }
        }"#;

        update_state_wasm(config);

        let result = evaluate_wasm("unicodeFlag", "{}");
        assert_eq!(result.value, json!("Hello 👋 World 🌍"));
    }

    #[test]
    fn test_wasm_evaluate_by_index() {
        let _guard = reset_wasm_evaluator();

        let config = r#"{
            "flags": {
                "boolFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "role"}, "admin"]},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let response_json = update_state_wasm(config);
        let response: Value = serde_json::from_str(&response_json).unwrap();
        assert!(response["success"].as_bool().unwrap());

        // Get the flag index from the response
        let flag_indices = response["flagIndices"].as_object().unwrap();
        let bool_flag_index = flag_indices["boolFlag"].as_u64().unwrap() as u32;

        // Test with pre-enriched context (matching)
        let context = json!({
            "role": "admin",
            "targetingKey": "user-1",
            "$flagd": {
                "flagKey": "boolFlag",
                "timestamp": 1234567890
            }
        });
        let result = evaluate_index_wasm(bool_flag_index, &context.to_string());
        assert_eq!(result.value, json!(true));
        assert_eq!(result.reason, ResolutionReason::TargetingMatch);

        // Test with non-matching context
        let context2 = json!({
            "role": "user",
            "targetingKey": "user-2",
            "$flagd": {
                "flagKey": "boolFlag",
                "timestamp": 1234567890
            }
        });
        let result2 = evaluate_index_wasm(bool_flag_index, &context2.to_string());
        assert_eq!(result2.value, json!(false));
    }

    #[test]
    fn test_wasm_evaluate_by_index_bin_exports() {
        use crate::binary_result::{HAS_MESSAGE, NO_VARIANT, REASON_SHIFT, VARIANT_MASK};
        let _guard = reset_wasm_evaluator();

        // Packed pointers are 32-bit (WASM); natively, read the buffers the
        // exports return directly.
        let message = binary_message;
        let table_json = || {
            wasm_evaluator::with_evaluator(|eval| {
                serde_json::to_string(&eval.variant_table()).unwrap()
            })
        };

        // Before update_state: an error with a message, and an empty table.
        let code = evaluate_by_index_bin(0, std::ptr::null(), 0);
        assert_ne!(code & HAS_MESSAGE, 0);
        assert_eq!(
            message(),
            "Flag state not initialized. Call update_state first."
        );
        assert_eq!(
            code,
            HAS_MESSAGE
                | (binary_result::reason_code(&ResolutionReason::Error) << REASON_SHIFT)
                | (binary_result::error_code(Some(&ErrorCode::FlagNotFound))
                    << binary_result::ERROR_SHIFT)
                | NO_VARIANT
        );
        assert_eq!(table_json(), "[]");

        let config = r#"{"flags": {"f": {
            "state": "ENABLED",
            "variants": {"on": true, "off": false},
            "defaultVariant": "off",
            "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", null]}
        }}}"#;
        let response: Value = serde_json::from_str(&update_state_wasm(config)).unwrap();
        let index = response["flagIndices"]["f"].as_u64().unwrap() as u32;

        let table: Value = serde_json::from_str(&table_json()).unwrap();
        assert_eq!(
            table,
            json!([{"key": "f", "variants": [["off", false], ["on", true]]}])
        );

        let ctx =
            r#"{"role": "admin", "targetingKey": "", "$flagd": {"flagKey": "f", "timestamp": 1}}"#;
        let code = evaluate_by_index_bin(index, ctx.as_ptr(), ctx.len() as u32);
        assert_eq!(
            code,
            1 | (2 << REASON_SHIFT),
            "TARGETING_MATCH, variant 'on'"
        );
        assert_eq!(message(), "", "no message after a success");

        let ctx = r#"{"role": "user"}"#;
        let code = evaluate_by_index_bin(index, ctx.as_ptr(), ctx.len() as u32);
        assert_eq!(code, (1 << REASON_SHIFT), "DEFAULT, variant 'off'");

        let bad = "{nope";
        let code = evaluate_by_index_bin(index, bad.as_ptr(), bad.len() as u32);
        assert_eq!(code & VARIANT_MASK, NO_VARIANT);
        assert_ne!(code & HAS_MESSAGE, 0);
        let expected =
            wasm_evaluator::with_evaluator(|eval| eval.evaluate_flag_by_index_str(index, bad));
        assert_eq!(message(), expected.error_message.unwrap());
    }

    #[test]
    fn test_wasm_evaluate_by_index_invalid_index() {
        let _guard = reset_wasm_evaluator();

        let config = r#"{
            "flags": {
                "flag1": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                }
            }
        }"#;

        update_state_wasm(config);

        let result = evaluate_index_wasm(999, "");
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
    }
}

// ============================================================================
// Context Key Extraction and Index Mapping Tests
// ============================================================================

#[cfg(test)]
mod optimization_tests {
    use super::*;
    use crate::evaluator::extract_required_context_keys;
    use serde_json::json;

    #[test]
    fn test_extract_keys_simple_var() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true, "off": false},
                    "defaultVariant": "off",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "email"}, "admin@example.com"]},
                            "on",
                            "off"
                        ]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let keys = response.required_context_keys.unwrap();
        let flag_keys = keys.get("testFlag").unwrap();
        assert!(flag_keys.contains(&"email".to_string()));
        assert!(flag_keys.contains(&"targetingKey".to_string()));
    }

    #[test]
    fn test_extract_keys_multiple_vars() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "complexFlag": {
                    "state": "ENABLED",
                    "variants": {"premium": true, "standard": false, "basic": false},
                    "defaultVariant": "basic",
                    "targeting": {
                        "if": [
                            {"starts_with": [{"var": "email"}, "admin@"]},
                            "premium",
                            {
                                "if": [
                                    {"sem_ver": [{"var": "appVersion"}, ">=", "2.0.0"]},
                                    "standard",
                                    "basic"
                                ]
                            }
                        ]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let keys = response.required_context_keys.unwrap();
        let flag_keys = keys.get("complexFlag").unwrap();
        assert!(flag_keys.contains(&"email".to_string()));
        assert!(flag_keys.contains(&"appVersion".to_string()));
        assert!(flag_keys.contains(&"targetingKey".to_string()));
    }

    #[test]
    fn test_extract_keys_ignores_flagd_paths() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "enrichedFlag": {
                    "state": "ENABLED",
                    "variants": {"yes": true, "no": false},
                    "defaultVariant": "no",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "$flagd.flagKey"}, "enrichedFlag"]},
                            "yes",
                            "no"
                        ]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let keys = response.required_context_keys.unwrap();
        let flag_keys = keys.get("enrichedFlag").unwrap();
        // Should only have targetingKey, not $flagd
        assert!(!flag_keys.contains(&"$flagd".to_string()));
        assert!(flag_keys.contains(&"targetingKey".to_string()));
    }

    #[test]
    fn test_extract_keys_empty_var_returns_none() {
        // When a rule uses {"var": ""}, it accesses the entire context
        // so we can't filter keys
        let engine = create_evaluator();
        let rule = json!({"var": ""});
        let compiled = engine.compile(&rule).unwrap();
        let result = extract_required_context_keys(&compiled);
        assert!(result.is_none());
    }

    #[test]
    fn test_extract_keys_dynamic_var_returns_none() {
        // A var path computed at evaluation time may read any key: send all.
        let engine = create_evaluator();
        let rule = json!({"==": [{"var": {"cat": ["ro", "le"]}}, "admin"]});
        let compiled = engine.compile(&rule).unwrap();
        assert!(extract_required_context_keys(&compiled).is_none());
    }

    #[test]
    fn test_extract_keys_missing_paths() {
        // `missing` reads its literal paths (datalogic 4 extraction skipped them).
        let engine = create_evaluator();
        let rule = json!({"if": [{"missing": ["email", "user.id"]}, "off", "on"]});
        let compiled = engine.compile(&rule).unwrap();
        let keys = extract_required_context_keys(&compiled).unwrap();
        assert!(keys.contains("email"));
        assert!(keys.contains("user"));
    }

    #[test]
    fn test_str_context_matches_value_context() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
        let config = r#"{"flags": {
            "t": {"state": "ENABLED", "defaultVariant": "off",
                  "variants": {"on": true, "off": false},
                  "targeting": {"if": [{"and": [{"==": [{"var": "role"}, "admin"]},
                      {"sem_ver": [{"var": "v"}, ">=", "1.2.0"]},
                      {"starts_with": [{"var": "email"}, "a@"]}]}, "on", null]}},
            "ab": {"state": "ENABLED", "defaultVariant": "a",
                  "variants": {"a": "a", "b": "b"},
                  "targeting": {"fractional": [["a", 50], ["b", 50]]}}}}"#;
        let response = evaluator.update_state(config).unwrap();
        let indices = response.flag_indices.unwrap();
        for ctx in [
            json!({"role": "admin", "v": "1.3.0", "email": "a@x", "targetingKey": "u1"}),
            json!({"role": "user", "targetingKey": "u2"}),
            json!({}),
            json!({"targetingKey": "u3", "$flagd": {"flagKey": "ab", "timestamp": 1}}),
        ] {
            for key in ["t", "ab"] {
                let by_value = evaluator.evaluate_flag_pre_enriched(key, ctx.clone());
                let by_str = evaluator.evaluate_flag_by_index_str(indices[key], &ctx.to_string());
                assert_eq!(by_value.value, by_str.value, "{key} {ctx}");
                assert_eq!(by_value.variant, by_str.variant, "{key} {ctx}");
                assert_eq!(by_value.reason, by_str.reason, "{key} {ctx}");
                let always = evaluator.evaluate_flag(key, ctx.clone());
                let always_str = evaluator.evaluate_flag_str(key, &ctx.to_string(), true);
                assert_eq!(always.variant, always_str.variant, "{key} {ctx}");
            }
        }
        let bad = evaluator.evaluate_flag_by_index_str(indices["t"], "{not json");
        assert_eq!(bad.error_code, Some(ErrorCode::ParseError));
    }

    #[test]
    fn test_flag_indices_assigned() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "flagB": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                },
                "flagA": {
                    "state": "ENABLED",
                    "variants": {"off": false},
                    "defaultVariant": "off"
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let indices = response.flag_indices.unwrap();

        // Indices should be assigned in sorted order
        assert_eq!(*indices.get("flagA").unwrap(), 0);
        assert_eq!(*indices.get("flagB").unwrap(), 1);
    }

    #[test]
    fn test_evaluate_by_index_matches_evaluate_flag() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {"admin": "admin-value", "user": "user-value"},
                    "defaultVariant": "user",
                    "targeting": {
                        "if": [
                            {"==": [{"var": "role"}, "admin"]},
                            "admin",
                            "user"
                        ]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let indices = response.flag_indices.unwrap();
        let index = *indices.get("targetedFlag").unwrap();

        // Create pre-enriched context
        let context = json!({
            "role": "admin",
            "targetingKey": "user-1",
            "$flagd": {
                "flagKey": "targetedFlag",
                "timestamp": 1234567890
            }
        });

        let result_by_index = evaluator.evaluate_flag_by_index(index, context);
        let result_by_key = evaluator.evaluate_flag("targetedFlag", json!({"role": "admin"}));

        assert_eq!(result_by_index.value, result_by_key.value);
        assert_eq!(result_by_index.variant, result_by_key.variant);
        assert_eq!(result_by_index.reason, result_by_key.reason);
    }

    #[test]
    fn test_evaluate_flag_pre_enriched() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {"yes": "found-key", "no": "no-key"},
                    "defaultVariant": "no",
                    "targeting": {
                        "if": [
                            {"!=": [{"var": "targetingKey"}, ""]},
                            "yes",
                            "no"
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Pre-enriched context (has $flagd)
        let context = json!({
            "targetingKey": "user-123",
            "$flagd": {
                "flagKey": "myFlag",
                "timestamp": 1234567890
            }
        });

        let result = evaluator.evaluate_flag_pre_enriched("myFlag", context);
        assert_eq!(result.value, json!("found-key"));
        assert_eq!(result.reason, ResolutionReason::TargetingMatch);
    }

    #[test]
    fn test_evaluate_flag_pre_enriched_falls_back_to_normal() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "myFlag": {
                    "state": "ENABLED",
                    "variants": {"yes": "found-key", "no": "no-key"},
                    "defaultVariant": "no",
                    "targeting": {
                        "if": [
                            {"!=": [{"var": "targetingKey"}, ""]},
                            "yes",
                            "no"
                        ]
                    }
                }
            }
        }"#;

        evaluator.update_state(config).unwrap();

        // Context without $flagd — should fall back to normal enrichment
        let context = json!({"targetingKey": "user-456"});
        let result = evaluator.evaluate_flag_pre_enriched("myFlag", context);
        assert_eq!(result.value, json!("found-key"));
        assert_eq!(result.reason, ResolutionReason::TargetingMatch);
    }

    #[test]
    fn test_static_flags_not_in_required_context_keys() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "staticFlag": {
                    "state": "ENABLED",
                    "variants": {"on": true},
                    "defaultVariant": "on"
                },
                "targetedFlag": {
                    "state": "ENABLED",
                    "variants": {"a": "val-a", "b": "val-b"},
                    "defaultVariant": "a",
                    "targeting": {
                        "if": [{"==": [{"var": "tier"}, "premium"]}, "b", "a"]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let keys = response.required_context_keys.unwrap();

        // Static flags should not appear in required_context_keys
        assert!(!keys.contains_key("staticFlag"));
        // Targeted flags should
        assert!(keys.contains_key("targetedFlag"));
        let targeted_keys = keys.get("targetedFlag").unwrap();
        assert!(targeted_keys.contains(&"tier".to_string()));
    }

    #[test]
    fn test_fractional_operator_includes_targeting_key() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);

        let config = r#"{
            "flags": {
                "abTestFlag": {
                    "state": "ENABLED",
                    "variants": {"control": "control", "treatment": "treatment"},
                    "defaultVariant": "control",
                    "targeting": {
                        "fractional": [
                            ["control", 50],
                            ["treatment", 50]
                        ]
                    }
                }
            }
        }"#;

        let response = evaluator.update_state(config).unwrap();
        let keys = response.required_context_keys.unwrap();
        let flag_keys = keys.get("abTestFlag").unwrap();
        // targetingKey is always included
        assert!(flag_keys.contains(&"targetingKey".to_string()));
    }
}

// ============================================================================
// Adversarial WASM-boundary tests
//
// These tests call update_state_internal / evaluate_by_index_bin directly to avoid
// the packed-u64 pointer mechanism, which truncates 64-bit native heap addresses
// to 32 bits and is not suitable for native integration tests.
// ============================================================================

#[cfg(test)]
mod adversarial_wasm_tests {
    use super::*;
    use std::sync::Mutex;

    // Serialize adversarial tests because they share the process-global WASM evaluator.
    static TEST_LOCK: Mutex<()> = Mutex::new(());

    /// Verifies that a config payload length exceeding `MAX_CONFIG_BYTES` (100 MB)
    /// is rejected before any memory is read, returning a deterministic JSON error.
    ///
    /// Passes only the raw pointer to the first byte plus a claimed length above the
    /// limit. The size check fires before `string_from_memory` is ever called.
    #[test]
    fn test_oversized_config_rejected() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let tiny_config = b"{";
        let over_limit = (limits::MAX_CONFIG_BYTES + 1) as u32;
        let response_str = update_state_internal(tiny_config.as_ptr(), over_limit);
        let response: serde_json::Value = serde_json::from_str(&response_str)
            .expect("update_state_internal must return valid JSON");

        assert_eq!(
            response["success"].as_bool(),
            Some(false),
            "Expected success=false for oversized config, got: {response}"
        );
        let error = response["error"].as_str().expect("Expected error message");
        assert!(
            error.contains("exceeds") || error.contains("size"),
            "Error should describe size limit: {error}"
        );
    }

    /// Verifies that a context payload length exceeding `MAX_CONTEXT_BYTES` (1 MB)
    /// is rejected during flag evaluation with a deterministic PARSE_ERROR.
    ///
    /// Passes a valid flag key and a tiny context allocation with a claimed length
    /// above the limit. The size check fires before the context bytes are read.
    #[test]
    fn test_oversized_context_rejected() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());

        // Load a valid flag with targeting so the context path is taken
        let config = r#"{
            "flags": {
                "testFlag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false },
                    "targeting": { "var": ["email"] }
                }
            }
        }"#;
        update_state_internal(config.as_bytes().as_ptr(), config.len() as u32);

        let tiny_ctx = b"{";
        let over_limit = (limits::MAX_CONTEXT_BYTES + 1) as u32;

        // The only flag has index 0.
        let code = evaluate_by_index_bin(0, tiny_ctx.as_ptr(), over_limit);
        let message = BINARY_MESSAGE.with(|m| m.borrow().clone());

        assert_eq!(
            (code >> binary_result::REASON_SHIFT) & binary_result::FIELD_MASK,
            binary_result::reason_code(&types::ResolutionReason::Error),
            "Expected ERROR reason for oversized context, got: {code:#010x} {message}"
        );
        assert_eq!(
            (code >> binary_result::ERROR_SHIFT) & binary_result::FIELD_MASK,
            binary_result::error_code(Some(&types::ErrorCode::ParseError)),
            "Expected PARSE_ERROR for oversized context, got: {code:#010x} {message}"
        );
        assert!(message.contains("exceeds"), "{message}");
    }
}

//! # flagd-evaluator
//!
//! A feature flag evaluation engine for flagd flag definitions, built on JSON Logic with custom operators.
//!
//! This library is designed to work with Endive (pure Java WebAssembly runtime) and other
//! WASM runtimes. It provides a minimal API for evaluating JSON Logic rules with support for
//! custom operators like `fractional` for A/B testing.
//!
//! ## Features
//!
//! - **JSON Logic Evaluation**: Full support for standard JSON Logic operations via `datalogic-rs`
//! - **Custom Operators**: Support for feature-flag specific operators like `fractional` and
//!   `sem_ver`, plus `starts_with`, `ends_with` and `resolve` - all implemented in this crate
//!   (`src/operators/`) through the `datalogic_rs::CustomOperator` trait.
//! - **Feature Flag Evaluation**: State-based flag evaluation following the flagd provider specification
//! - **Memory Safe**: Clean memory management with explicit alloc/dealloc functions
//! - **Zero JNI**: Works with pure Java WASM runtimes like Endive
//!
//! ## Exported Functions
//!
//! The WASM ABI is documented in ARCHITECTURE.md:
//!
//! - `alloc` / `dealloc`: allocate and free WASM linear memory
//! - `load_flags`, `load_flags_since`, `set_validation_mode`: load the flag configuration
//! - `validate_flags`: validate a configuration against the flagd schema without loading it
//!   (a Strict host's check of a load, a Permissive host's background validation)
//! - `take_load_reduced`: the configuration an incremental load or prepare loaded (the changed
//!   flags and everything that is not a flag), which a Strict host validates (#362)
//!
//! The crate builds two WASM modules (#348, `scripts/build-wasm.sh`): `flagd_evaluator.wasm`
//! (feature `evaluator`: every export but the validation ones, and no `set_validation_mode`)
//! and `flagd_validator.wasm` (feature `validation`: `alloc`, `dealloc`, `validate_flags`). A
//! Strict host validates with the second what the first loaded, before it publishes the load.
//! - `evaluate_by_index_bin`, `variant_table`, `binary_result_message`: evaluate a flag by the
//!   index from `flagIndices` and rebuild the result on the host
//! - `prepare_flags`, `prepare_flags_since`, `eval_cached_bin`, `eval_compile_bin`, `clear_cache`,
//!   `forget_cached`, `cache_len`, `cache_bytes`: the per-instance compile cache
//!
//! Evaluation results as JSON ([`EvaluationResult`]) are part of the Rust API only.
//!
//! The WASM module is built with `panic = "abort"`: a panic is a trap that fails the call, and the
//! host retires the instance. In the WASM module nothing catches a panic, so exports return errors.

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
        // Mutex poisoning only occurs if a thread panicked while holding the lock.
        // That needs an unwinding build (native tests): one thread's panic must
        // not fail every later test that uses the evaluator.
        let mut guard = mutex.lock().unwrap_or_else(|e| e.into_inner());
        f(&mut guard)
    }
}

pub mod alloc_stats;
pub mod binary_result;
pub mod compile_cache;
pub mod evaluator;
pub(crate) mod memory;
pub mod model;
pub mod operators;
pub mod types;
#[cfg(feature = "validation")]
pub mod validation;
pub mod yaml;

/// Gets the current Unix timestamp in seconds, for `$flagd.timestamp` on the
/// Rust API paths that enrich the context themselves (`evaluate_flag`, ...).
///
/// The WASM module has no clock: its evaluation exports take the timestamp
/// from the host as an argument, so this returns 0 in a WASM build (reached
/// only by `prepare_flags` folding rules that read no data).
pub fn get_current_time() -> u64 {
    #[cfg(target_family = "wasm")]
    {
        0
    }
    #[cfg(not(target_family = "wasm"))]
    {
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map(|d| d.as_secs())
            .unwrap_or(0)
    }
}

pub mod limits;

pub use evaluator::{FlagEvaluator, StateDelta, ValidationMode};
use memory::{
    json_to_memory, pack_ptr_len, string_to_memory, vec_to_memory, wasm_alloc, wasm_dealloc,
};
pub use model::{FeatureFlag, ParsingResult, UpdateStateResponse};
pub use operators::create_evaluator;
pub use types::{as_lossless_i64, ErrorCode, EvaluationResult, ResolutionReason};
#[cfg(feature = "validation")]
pub use validation::{validate_config, validate_flags_config, ValidationError, ValidationResult};

/// Allocates `len` bytes in WASM linear memory for the host to write into.
///
/// Together with [`dealloc`], the memory management functions a host runtime
/// (e.g., Java via Endive) uses to pass strings in and read results out.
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
/// This function controls whether a load validates the configuration against
/// the flagd schema (see [`ValidationMode`]).
///
/// # Arguments
/// * `mode` - Validation mode: 0 = Strict (validate, reject invalid configs),
///   1 = Permissive (load without validation; the host validates with
///   `validate_flags` afterwards and reports warnings), 2 = Off (load
///   without validation)
///
/// # Returns
/// A status code: `0` when the mode is set, `1` when `mode` is not a valid
/// mode (the current mode is left unchanged). Nothing is allocated.
///
/// # Example (from Java via Endive)
/// ```java
/// // Set to permissive mode (1)
/// long status = instance.export("set_validation_mode").apply(1L)[0];
/// if (status != 0) throw new IllegalStateException("invalid validation mode");
/// ```
#[cfg_attr(
    all(feature = "evaluator", feature = "validation"),
    export_name = "set_validation_mode"
)]
pub extern "C" fn set_validation_mode_wasm(mode: u32) -> u32 {
    let validation_mode = match mode {
        0 => ValidationMode::Strict,
        1 => ValidationMode::Permissive,
        2 => ValidationMode::Off,
        _ => return 1,
    };

    // Update validation mode on the singleton evaluator
    wasm_evaluator::with_evaluator(|eval| {
        eval.set_validation_mode(validation_mode);
    });

    0
}

/// Loads a configuration (JSON, or YAML when it does not start with `{`)
/// into this instance's evaluator for the binary evaluations (#309).
///
/// The instance keeps only what evaluating needs (a binary plan per flag);
/// everything the host needs about a flag is in the response, written flag
/// by flag as the configuration is parsed:
///
/// ```json
/// {
///   "success": true,
///   "flags": [
///     {"key": "my-flag", "hash": "8c3f…", "variants": [["off", false], ["on", true]],
///      "flagMetadata": {"team": "a"}, "preEvaluated": {...}, "requiredContextKeys": ["targetingKey"]}
///   ],
///   "flagSetMetadata": {...}
/// }
/// ```
///
/// - `flags` is in flag index order (keys sorted): a flag's index for
///   [`evaluate_by_index_bin`] is its position.
/// - `hash`: the definition hash of the flag in hex, as `prepare_flags`
///   reports it. The host computes `changedFlags` (added, removed, or the
///   hash differs) against the configuration it loaded before.
/// - `variants`: `[name, value]` pairs sorted by name (byte-wise over UTF-8;
///   variant index `i` of a binary result is `variants[i]`).
/// - `flagMetadata`: the metadata of the flag's results without an error
///   (flag-set metadata without `$` keys, then the flag's own); absent when
///   there is none.
/// - `preEvaluated`: the result of a static or disabled flag, which the host
///   answers without the module.
/// - `requiredContextKeys`: the sorted top-level context keys the flag's rule
///   reads; absent when it reads the whole context or has no rule.
/// - `flagSetMetadata`: absent when empty.
///
/// A rejected configuration returns `{"success": false, "error": "..."}`, and
/// the configuration loaded before keeps serving.
///
/// # Safety
/// The caller must ensure:
/// - `config_ptr` points to valid memory
/// - The memory region is valid UTF-8
/// - The caller will free the returned memory using `dealloc`
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn load_flags(config_ptr: *const u8, config_len: u32) -> u64 {
    alloc_stats::phase("entry");
    let packed = load_flags_to(ToMemory, config_ptr, config_len);
    alloc_stats::phase("export");
    packed
}

/// [`load_flags`] for a host that holds the reuse tokens of the loaded flags
/// (#330): only the flags that changed are loaded.
///
/// `known_ptr` holds `known_len` bytes of 24-byte records, one per flag the
/// instance holds, in index order: the records [`take_load_tokens`] gave
/// after the loads (trailing bytes short of a record are ignored).
///
/// - No records: [`load_flags`]' load and response; [`take_load_tokens`]
///   then hands over each flag's token record in index order (none for a
///   configuration no later load can reuse).
/// - Records: only the flags without a known token are loaded, in this
///   instance, which must hold the configuration the tokens are of (a copy
///   of the current generation). The response holds their entries, plus
///   `"incremental": true`, `"stale"` (indices of the flags held that are
///   not kept), `"at"` (the new index of each entry) and `"count"` (the
///   number of flags), and a token record per entry ([`take_load_tokens`]).
///   The kept flags take the other indices, in their order; the flag-set
///   metadata is unchanged. [`load_flags_since_possible`] tells beforehand,
///   in any instance, whether it would load or refuse for the first reasons.
///   When the load cannot be incremental (no flag reused, most of the
///   configuration changed, the changed flags rejected, ...), nothing is
///   loaded and the response is
///   `{"success": false, "reload": true, "error": "..."}`: the host loads
///   the whole configuration, without records, in a fresh instance.
///
/// A rejected configuration returns `{"success": false, "error": "..."}`
/// (without records only), and the loaded configuration keeps serving.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes, and `known_ptr`
/// to `known_len` (or be null with a length of 0).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn load_flags_since(
    config_ptr: *const u8,
    config_len: u32,
    known_ptr: *const u8,
    known_len: u32,
) -> u64 {
    alloc_stats::phase("entry");
    let packed = load_flags_since_to(ToMemory, config_ptr, config_len, known_ptr, known_len);
    alloc_stats::phase("export");
    packed
}

/// Whether [`load_flags_since`] with these records, in an instance that
/// holds the flags they are of, would load incrementally rather than refuse
/// at once (#330): 1 when a flag is reused and the changed flags are at most
/// half of the configuration, 0 otherwise (or when the configuration does
/// not read or split). It may still refuse after loading (the changed
/// flags rejected, the `$ref` budget). Changes nothing; any instance answers
/// it, so a host asks the small instance a whole load would run in before
/// it copies the current generation for an incremental load, and on 0
/// loads the whole configuration in that instance.
///
/// # Safety
/// As [`load_flags_since`].
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn load_flags_since_possible(
    config_ptr: *const u8,
    config_len: u32,
    known_ptr: *const u8,
    known_len: u32,
) -> i32 {
    if known_len == 0 || limits::check_config_size("Config", config_len as usize).is_err() {
        return 0;
    }
    // SAFETY: The caller guarantees known_len readable bytes at known_ptr.
    let known: Vec<compile_cache::ReuseToken> =
        unsafe { words_from_memory(known_ptr, known_len, compile_cache::ReuseToken::RECORD) }
            .map(compile_cache::ReuseToken::from_record)
            .collect();
    // SAFETY: as in load_flags: borrowed for the call only.
    let Ok(config) = (unsafe { memory::str_from_memory(config_ptr, config_len) }) else {
        return 0;
    };
    let json: std::borrow::Cow<str> = if yaml::is_json(config) {
        config.into()
    } else {
        match yaml::yaml_to_json(config) {
            Ok(json) => json.into(),
            Err(_) => return 0,
        }
    };
    wasm_evaluator::with_evaluator(|eval| eval.load_since_possible(&json, &known)) as i32
}

/// Internal implementation of [`load_flags_since`], writing its JSON to `sink`.
fn load_flags_since_to<S: JsonSink>(
    sink: S,
    config_ptr: *const u8,
    config_len: u32,
    known_ptr: *const u8,
    known_len: u32,
) -> S::Out {
    // Tokens and the reduced configuration of an earlier load that the
    // host did not take are dropped, whatever this load does.
    LOAD_TOKENS.with(|t| *t.borrow_mut() = Vec::new());
    LOAD_REDUCED.with(|r| *r.borrow_mut() = String::new());
    if let Err(error) = limits::check_config_size("Config", config_len as usize) {
        return sink.text(&rejected_json(error));
    }
    // SAFETY: The caller guarantees known_len readable bytes at known_ptr
    // (or a null pointer).
    let known: Vec<compile_cache::ReuseToken> =
        unsafe { words_from_memory(known_ptr, known_len, compile_cache::ReuseToken::RECORD) }
            .map(compile_cache::ReuseToken::from_record)
            .collect();
    // SAFETY: as in load_flags: borrowed for the call only.
    let config = match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(s) => s,
        Err(e) => {
            return sink.text(&rejected_json(format!(
                "Failed to read configuration: {}",
                e
            )))
        }
    };
    let json: std::borrow::Cow<str> = if yaml::is_json(config) {
        config.into()
    } else {
        match yaml::yaml_to_json(config) {
            Ok(json) => json.into(),
            Err(e) => return sink.text(&rejected_json(e)),
        }
    };
    let outcome = wasm_evaluator::with_evaluator(|eval| eval.load_lean_since(&json, &known));
    drop(known);
    match outcome {
        evaluator::LoadSince::Loaded {
            response,
            tokens,
            reduced,
        } => {
            LOAD_TOKENS.with(|t| *t.borrow_mut() = tokens);
            if let Some(reduced) = reduced {
                LOAD_REDUCED.with(|r| *r.borrow_mut() = reduced);
            }
            sink.bytes(response)
        }
        evaluator::LoadSince::Rejected(rejected) => sink
            .json(&rejected)
            .unwrap_or_else(|e| sink.text(&rejected_json(e.to_string()))),
        evaluator::LoadSince::Reload(reason) => sink.text(&format!(
            r#"{{"success":false,"reload":true,"error":"incremental load not possible: {reason}"}}"#
        )),
    }
}

thread_local! {
    /// The reuse token records of the last successful [`load_flags_since`],
    /// until the host takes them ([`take_load_tokens`]).
    static LOAD_TOKENS: std::cell::RefCell<Vec<u8>> = const { std::cell::RefCell::new(Vec::new()) };
    /// The configuration the last successful incremental
    /// [`load_flags_since`] or [`prepare_flags_since`] loaded, until the
    /// host takes it ([`take_load_reduced`]); empty after a whole one.
    static LOAD_REDUCED: std::cell::RefCell<String> = const { std::cell::RefCell::new(String::new()) };
}

/// Hands the host the reuse token records of the last successful
/// [`load_flags_since`] (#330): 24 bytes per flag of its response, in the
/// response's order, as a packed pointer and length the host frees with
/// `dealloc` (0 when there are none). Kept apart from the response so its
/// buffer stays the size `load_flags` gives it. A host takes them before it
/// snapshots the instance, so the instance holds none.
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn take_load_tokens() -> u64 {
    let tokens = LOAD_TOKENS.with(|t| std::mem::take(&mut *t.borrow_mut()));
    if tokens.is_empty() {
        return 0;
    }
    vec_to_memory(tokens)
}

/// Hands the host the configuration the last successful incremental
/// [`load_flags_since`] or [`prepare_flags_since`] loaded (#362): the
/// changed flags and everything that is not a flag (`$evaluators`, the
/// flag-set `metadata`), as JSON text in a packed pointer and length the
/// host frees with `dealloc`; 0 after a whole load or prepare, a rejection
/// or a refusal. A Strict host validates it (`validate_flags` on the
/// validator module) instead of the whole configuration: the flags it does
/// not hold passed that validation when they were loaded. Every host takes
/// it, with the tokens, before it snapshots the instance, so the instance
/// holds none.
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn take_load_reduced() -> u64 {
    let reduced = LOAD_REDUCED.with(|r| std::mem::take(&mut *r.borrow_mut()));
    if reduced.is_empty() {
        return 0;
    }
    vec_to_memory(reduced.into_bytes())
}

/// [`load_flags_since`] as text (tests).
#[cfg(test)]
fn load_flags_since_internal(config: &str, known: &[compile_cache::ReuseToken]) -> String {
    let bytes: Vec<u8> = known.iter().flat_map(|t| t.record()).collect();
    load_flags_since_to(
        ToText,
        config.as_ptr(),
        config.len() as u32,
        bytes.as_ptr(),
        bytes.len() as u32,
    )
}

/// Where an export's JSON goes: into memory the host takes over
/// ([`ToMemory`], the exports) or a `String` (`ToText`, the tests).
trait JsonSink {
    type Out;
    /// `value` as JSON.
    fn json<T: serde::Serialize + ?Sized>(&self, value: &T)
        -> Result<Self::Out, serde_json::Error>;
    /// JSON text as is.
    fn text(&self, text: &str) -> Self::Out;
    /// JSON text in a buffer, taken over.
    fn bytes(&self, bytes: Vec<u8>) -> Self::Out;
}

/// Into host memory: the packed pointer and length.
struct ToMemory;

impl JsonSink for ToMemory {
    type Out = u64;
    fn json<T: serde::Serialize + ?Sized>(&self, value: &T) -> Result<u64, serde_json::Error> {
        json_to_memory(value)
    }
    fn text(&self, text: &str) -> u64 {
        string_to_memory(text)
    }
    fn bytes(&self, bytes: Vec<u8>) -> u64 {
        vec_to_memory(bytes)
    }
}

/// Into a `String` (tests).
#[cfg(test)]
struct ToText;

#[cfg(test)]
impl JsonSink for ToText {
    type Out = String;
    fn json<T: serde::Serialize + ?Sized>(&self, value: &T) -> Result<String, serde_json::Error> {
        serde_json::to_string(value)
    }
    fn text(&self, text: &str) -> String {
        text.to_string()
    }
    fn bytes(&self, bytes: Vec<u8>) -> String {
        String::from_utf8(bytes).expect("JSON is UTF-8")
    }
}

/// [`load_flags`] as text (tests).
#[cfg(test)]
fn load_flags_internal(config_ptr: *const u8, config_len: u32) -> String {
    load_flags_to(ToText, config_ptr, config_len)
}

/// Internal implementation of [`load_flags`], writing its JSON to `sink`.
fn load_flags_to<S: JsonSink>(sink: S, config_ptr: *const u8, config_len: u32) -> S::Out {
    // Reject oversized payloads before touching memory
    if let Err(error) = limits::check_config_size("Config", config_len as usize) {
        return sink.text(&rejected_json(error));
    }

    // Borrowed, not copied: a copy would add the configuration's size to the
    // load's high-water mark.
    // SAFETY: the caller guarantees `config_len` readable bytes at
    // `config_ptr`, and the host neither frees nor writes that buffer until
    // `load_flags` returns. Nothing borrowed from it outlives the call: the
    // binary plans own their data, and the response is built before
    // returning.
    let config_str = match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(s) => s,
        Err(e) => {
            return sink.text(&rejected_json(format!(
                "Failed to read configuration: {}",
                e
            )))
        }
    };

    // Parse and store the configuration (JSON or YAML) using the singleton evaluator
    wasm_evaluator::with_evaluator(|eval| match eval.load_lean_json_or_yaml(config_str) {
        Ok(response) => sink.bytes(response),
        Err(rejected) => sink
            .json(&rejected)
            .unwrap_or_else(|e| sink.text(&rejected_json(e.to_string()))),
    })
}

/// The JSON of a rejected update, the one error shape of `update_state` and
/// `prepare_flags`: [`UpdateStateResponse::rejected`] serialized, so
/// `{"success": false, "error": "..."}` with no other key.
fn rejected_json(error: impl Into<String>) -> String {
    let response = UpdateStateResponse::rejected(error);
    // A struct of a bool and a string cannot fail to serialize; the fallback
    // keeps this function free of a panic path.
    serde_json::to_string(&response)
        .unwrap_or_else(|_| r#"{"success":false,"error":"Failed to serialize error"}"#.to_string())
}

thread_local! {
    /// The error message of the last binary result, read with
    /// [`binary_result_message`]. Kept until the next binary evaluation.
    static BINARY_MESSAGE: std::cell::RefCell<String> = const { std::cell::RefCell::new(String::new()) };
}

/// Runs a binary evaluation: `f` returns the code and writes the message, if
/// any, into the [`binary_result_message`] buffer (cleared first, reused
/// across calls).
fn run_binary(f: impl FnOnce(&mut String) -> u32) -> u32 {
    BINARY_MESSAGE.with(|m| {
        let mut m = m.borrow_mut();
        m.clear();
        f(&mut m)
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
/// The evaluation of [`FlagEvaluator::evaluate_flag_by_index_bin`], packed
/// into one `i32`: no result memory is allocated and nothing has to be
/// freed. The bit layout is documented in [`binary_result`] and
/// ARCHITECTURE.md.
///
/// The host rebuilds the result from the code and the table it fetched with
/// `variant_table` after each `update_state`. When the code has bit 30
/// (`HAS_MESSAGE`) set, the host reads the error message with
/// [`binary_result_message`] before its next evaluation call.
///
/// The host sends the context **without** `$flagd` (a caller's `$flagd` is
/// replaced anyway) and passes the current Unix time in seconds as
/// `timestamp`: the module adds `$flagd.flagKey` and `$flagd.timestamp` (no
/// default `targetingKey`: an absent one stays absent). The module has no clock import.
///
/// # Safety
/// The caller must ensure `context_ptr` points to `context_len` readable bytes
/// (or is null with `context_len` = 0). Input buffers are not freed.
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn evaluate_by_index_bin(
    flag_index: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    run_binary(|message| {
        wasm_evaluator::with_evaluator(|eval| {
            if !eval.is_loaded() {
                return emit_binary(
                    &binary_result::BinaryResult::error(
                        &ResolutionReason::Error,
                        &ErrorCode::FlagNotFound,
                        evaluator::NO_STATE_MESSAGE.to_string(),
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
            eval.evaluate_by_index_into(flag_index, context, timestamp, message)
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
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn binary_result_message() -> u64 {
    BINARY_MESSAGE.with(|m| {
        let m = m.borrow();
        pack_ptr_len(m.as_ptr(), m.len() as u32)
    })
}

// ============================================================================
// Per-instance compile cache (see `compile_cache`)
// ============================================================================

/// Validates and parses a configuration (JSON, or YAML when it does not start
/// with `{`, as in `update_state`) once, returning the update_state
/// response plus `cacheFlags`: `{flagKey: {hash, payload}}` for every flag that
/// needs targeting. Keeps no state in this instance.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes.
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn prepare_flags(config_ptr: *const u8, config_len: u32) -> u64 {
    alloc_stats::phase("entry");
    let packed = prepare_flags_to(ToMemory, config_ptr, config_len);
    alloc_stats::phase("export");
    packed
}

/// [`prepare_flags`] for a host that holds earlier results (#274): only the
/// flags that changed are prepared again. `known_ptr` holds `known_len`
/// bytes of 24-byte records, one per flag the host holds: the `reuse` token
/// an earlier response gave it, hex-decoded (tokens are opaque to the host;
/// trailing bytes short of a record are ignored).
///
/// Returns the [`prepare_flags`] response plus `incremental` (the response
/// holds only the changed and new flags), `stale` (indices of the records
/// that matched no flag: drop those flags) and `reuse` (`{flagKey: token}`,
/// each token a string of 48 hex digits, for the flags in the response). See
/// [`compile_cache::prepare_flags_since`]. Keeps no state in this instance.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes, and `known_ptr`
/// to `known_len` (or be null with a length of 0).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn prepare_flags_since(
    config_ptr: *const u8,
    config_len: u32,
    known_ptr: *const u8,
    known_len: u32,
) -> u64 {
    alloc_stats::phase("entry");
    let packed = prepare_flags_since_to(ToMemory, config_ptr, config_len, known_ptr, known_len);
    alloc_stats::phase("export");
    packed
}

/// Internal implementation of prepare_flags_since, writing its JSON to `sink`.
fn prepare_flags_since_to<S: JsonSink>(
    sink: S,
    config_ptr: *const u8,
    config_len: u32,
    known_ptr: *const u8,
    known_len: u32,
) -> S::Out {
    // The reduced configuration of an earlier call that the host did not
    // take is dropped.
    LOAD_REDUCED.with(|r| *r.borrow_mut() = String::new());
    if let Err(error) = limits::check_config_size("Config", config_len as usize) {
        return sink.text(&rejected_json(error));
    }
    // SAFETY: The caller guarantees known_len readable bytes at known_ptr
    // (or a null pointer).
    let known: Vec<compile_cache::ReuseToken> =
        unsafe { words_from_memory(known_ptr, known_len, compile_cache::ReuseToken::RECORD) }
            .map(compile_cache::ReuseToken::from_record)
            .collect();
    // SAFETY: The caller guarantees valid memory regions
    match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(config) => {
            let mode = wasm_evaluator::with_evaluator(|e| e.validation_mode());
            let mut response = compile_cache::prepare_flags_since(config, mode, &known);
            drop(known);
            if let Some(reduced) = response.reduced.take() {
                LOAD_REDUCED.with(|r| *r.borrow_mut() = reduced);
            }
            alloc_stats::phase("prep_payloads");
            sink.json(&response)
                .unwrap_or_else(|e| sink.text(&rejected_json(e.to_string())))
        }
        Err(e) => sink.text(&rejected_json(e)),
    }
}

/// [`prepare_flags_since`] as text (tests).
#[cfg(test)]
fn prepare_flags_since_internal(config: &str, known: &[compile_cache::ReuseToken]) -> String {
    let bytes: Vec<u8> = known.iter().flat_map(|t| t.record()).collect();
    prepare_flags_since_to(
        ToText,
        config.as_ptr(),
        config.len() as u32,
        bytes.as_ptr(),
        bytes.len() as u32,
    )
}

/// [`prepare_flags`] as text (tests).
#[cfg(test)]
fn prepare_flags_internal(config_ptr: *const u8, config_len: u32) -> String {
    prepare_flags_to(ToText, config_ptr, config_len)
}

/// Internal implementation of prepare_flags, writing its JSON to `sink`.
fn prepare_flags_to<S: JsonSink>(sink: S, config_ptr: *const u8, config_len: u32) -> S::Out {
    // Reject oversized payloads before touching memory
    if let Err(error) = limits::check_config_size("Config", config_len as usize) {
        return sink.text(&rejected_json(error));
    }
    // SAFETY: The caller guarantees valid memory regions
    match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(config) => {
            let mode = wasm_evaluator::with_evaluator(|e| e.validation_mode());
            let response = compile_cache::prepare_flags(config, mode);
            alloc_stats::phase("prep_payloads");
            sink.json(&response)
                .unwrap_or_else(|e| sink.text(&rejected_json(e.to_string())))
        }
        Err(e) => sink.text(&rejected_json(e)),
    }
}

/// Evaluates the cached flag `hash` (see [`compile_cache::eval_cached_bin`])
/// as a binary result (see [`evaluate_by_index_bin`]): returns `CACHE_MISS`
/// (`0x07FFFFFF`) when `hash` is not cached, else the code. The variant table entry of a cached flag comes from its payload
/// (see ARCHITECTURE.md).
///
/// # Safety
/// `context_ptr` must point to `context_len` readable bytes (or be null).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_cached_bin(
    hash: u64,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    run_binary(|message| {
        // SAFETY: The caller guarantees valid memory regions
        let context = match unsafe { context_from_memory(context_ptr, context_len) } {
            Ok(v) => v,
            Err(e) => {
                return emit_binary(&binary_result::BinaryResult::from_variantless(e), message)
            }
        };
        compile_cache::eval_cached_into(hash, context, timestamp, message)
            .unwrap_or(binary_result::CACHE_MISS)
    })
}

/// Compiles the flag payload, caches it under `hash` and evaluates it (see
/// [`compile_cache::eval_compile_bin`]), as a binary result (see
/// [`evaluate_by_index_bin`]).
///
/// # Safety
/// `flag_ptr` / `context_ptr` must point to readable bytes of the given lengths.
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_compile_bin(
    hash: u64,
    flag_ptr: *const u8,
    flag_len: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u32 {
    run_binary(|message| {
        // Reject oversized payloads before touching memory
        if let Err(error) = limits::check_config_size("Flag payload", flag_len as usize) {
            return emit_binary(
                &binary_result::BinaryResult::error(
                    &ResolutionReason::Error,
                    &ErrorCode::ParseError,
                    error,
                ),
                message,
            );
        }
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
        compile_cache::eval_compile_into(hash, payload, context, timestamp, message)
    })
}

thread_local! {
    /// The output of the last batch evaluation, read by the host from the
    /// pointer the batch export returns. Kept until the next batch call.
    static BATCH_OUT: std::cell::RefCell<Vec<u8>> = const { std::cell::RefCell::new(Vec::new()) };
}

/// Runs a batch evaluation writing into the [`BATCH_OUT`] buffer and returns
/// it packed (pointer upper 32 bits, length lower 32 bits).
fn run_batch(f: impl FnOnce(&mut Vec<u8>)) -> u64 {
    BATCH_OUT.with(|out| {
        let mut out = out.borrow_mut();
        f(&mut out);
        pack_ptr_len(out.as_ptr(), out.len() as u32)
    })
}

/// Reads `len` bytes at `ptr` as words of `size` bytes (trailing bytes short
/// of a word are ignored); none for a null pointer.
///
/// # Safety
/// `ptr` must point to `len` readable bytes, or be null.
unsafe fn words_from_memory<'a>(
    ptr: *const u8,
    len: u32,
    size: usize,
) -> std::slice::ChunksExact<'a, u8> {
    if ptr.is_null() {
        return [].chunks_exact(size);
    }
    // SAFETY: The caller guarantees len readable bytes at ptr, not null.
    unsafe { std::slice::from_raw_parts(ptr, len as usize) }.chunks_exact(size)
}

/// A little-endian u64 of an 8-byte word.
fn le_u64(word: &[u8]) -> u64 {
    u64::from_le_bytes(word.try_into().unwrap_or_default())
}

/// A little-endian u32 of a 4-byte word.
fn le_u32(word: &[u8]) -> u32 {
    u32::from_le_bytes(word.try_into().unwrap_or_default())
}

/// Evaluates a batch of cached flags against one context: the flags whose
/// hashes are at `hashes_ptr` (`hashes_len` bytes of little-endian u64
/// hashes, as for [`forget_cached`]), each as [`eval_cached_bin`] would, the
/// context read and parsed once.
///
/// # Returns
/// A packed u64 (pointer upper 32 bits, length lower 32 bits) of the batch
/// output, in a buffer the module owns (do **not** `dealloc` it; valid until
/// the next batch call): a little-endian u32 status (`BATCH_OK` = 0, or
/// `BATCH_CONTEXT_REJECTED` = 1 when the context could not be read or
/// parsed: retry per flag with filtered contexts), one little-endian u32
/// code per hash, in order (`CACHE_MISS` for a hash not cached: compile it
/// with [`eval_compile_bin`]), then, for each code with bit 30
/// (`HAS_MESSAGE`) set, in order, the message's byte length (little-endian
/// u32) and its UTF-8 bytes. With a rejected context each item holds what
/// its single evaluation gives (see `FlagEvaluator::evaluate_batch_into`).
/// See ARCHITECTURE.md.
///
/// # Safety
/// `hashes_ptr` / `context_ptr` must point to readable bytes of the given
/// lengths (or be null with a length of 0).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn eval_cached_batch_bin(
    hashes_ptr: *const u8,
    hashes_len: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u64 {
    // SAFETY: The caller guarantees hashes_len readable bytes at hashes_ptr.
    let hashes = unsafe { words_from_memory(hashes_ptr, hashes_len, 8) };
    run_batch(|out| {
        // SAFETY: The caller guarantees valid memory regions
        let context = unsafe { context_from_memory(context_ptr, context_len) };
        compile_cache::eval_cached_batch_into(
            hashes.clone().map(le_u64),
            hashes.len(),
            context,
            timestamp,
            out,
        )
    })
}

/// Evaluates a batch of flags by index against one context, each as
/// [`evaluate_by_index_bin`] would, the context read and parsed once: the
/// indices at `indices_ptr` are `indices_len` bytes of little-endian u32.
///
/// # Returns
/// The batch output as for [`eval_cached_batch_bin`] (module-owned, valid
/// until the next batch call; no `CACHE_MISS` codes).
///
/// # Safety
/// `indices_ptr` / `context_ptr` must point to readable bytes of the given
/// lengths (or be null with a length of 0).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn evaluate_by_index_batch_bin(
    indices_ptr: *const u8,
    indices_len: u32,
    context_ptr: *const u8,
    context_len: u32,
    timestamp: i64,
) -> u64 {
    // SAFETY: The caller guarantees indices_len readable bytes at indices_ptr.
    let words = unsafe { words_from_memory(indices_ptr, indices_len, 4) };
    let indices: Vec<u32> = words.map(le_u32).collect();
    run_batch(|out| {
        wasm_evaluator::with_evaluator(|eval| {
            // Without state, the single export answers before reading the
            // context: every item is the no-state error.
            if !eval.is_loaded() {
                return broadcast_error(
                    EvaluationResult::error(
                        ErrorCode::FlagNotFound,
                        evaluator::NO_STATE_MESSAGE.to_string(),
                    ),
                    indices.len(),
                    out,
                );
            }
            // SAFETY: The caller guarantees valid memory regions
            let context = unsafe { context_from_memory(context_ptr, context_len) };
            eval.evaluate_by_index_batch_into(&indices, context, timestamp, out)
        })
    })
}

/// Writes a batch output (status [`binary_result::BATCH_OK`]) of `n` items
/// that all have the result `e`.
fn broadcast_error(e: EvaluationResult, n: usize, out: &mut Vec<u8>) {
    let result = binary_result::BinaryResult::from_variantless(e);
    out.clear();
    out.extend_from_slice(&binary_result::BATCH_OK.to_le_bytes());
    for _ in 0..n {
        out.extend_from_slice(&result.code.to_le_bytes());
    }
    if let Some(m) = &result.message {
        for _ in 0..n {
            out.extend_from_slice(&(m.len() as u32).to_le_bytes());
            out.extend_from_slice(m.as_bytes());
        }
    }
}

/// Drops every cached flag in this instance; returns how many there were.
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn clear_cache() -> u32 {
    compile_cache::clear_cache() as u32
}

/// Drops the cached flags whose hashes are at `hashes_ptr`: `hashes_len`
/// bytes of little-endian u64 hashes (trailing bytes short of a hash are
/// ignored). Returns how many were cached and are dropped now.
///
/// # Safety
/// `hashes_ptr` must point to `hashes_len` readable bytes (or be null with
/// a length of 0).
#[cfg_attr(feature = "evaluator", no_mangle)]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn forget_cached(hashes_ptr: *const u8, hashes_len: u32) -> u32 {
    // SAFETY: The caller guarantees hashes_len readable bytes at hashes_ptr
    // (or a null pointer).
    let hashes = unsafe { words_from_memory(hashes_ptr, hashes_len, 8) };
    compile_cache::forget(hashes.map(le_u64)) as u32
}

/// Number of flags cached in this instance.
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn cache_len() -> u32 {
    compile_cache::cache_len() as u32
}

/// Estimated compiled size in bytes of this instance's compile cache (each
/// cached flag plus each distinct rule once, see
/// [`compile_cache::cache_bytes`]), saturating at `u32::MAX`.
#[cfg_attr(feature = "evaluator", no_mangle)]
pub extern "C" fn cache_bytes() -> u32 {
    u32::try_from(compile_cache::cache_bytes()).unwrap_or(u32::MAX)
}

/// The allocation statistics since the last [`alloc_stats_reset`] as JSON
/// (see [`alloc_stats::snapshot_json`]). Only in a build with the
/// `alloc-stats` feature (footprint harness, #309); the caller frees the
/// result with `dealloc`.
#[cfg(feature = "alloc-stats")]
#[no_mangle]
pub extern "C" fn alloc_stats() -> u64 {
    string_to_memory(&alloc_stats::snapshot_json())
}

/// Clears the recorded phases; the peak restarts at the live bytes.
#[cfg(feature = "alloc-stats")]
#[no_mangle]
pub extern "C" fn alloc_stats_reset() {
    alloc_stats::reset()
}

/// Validates a configuration (JSON, or YAML when it does not start with `{`)
/// against the flagd schema without loading it (#341): the background
/// validation of a Permissive-mode host. Leaves this instance's state alone.
///
/// # Returns
/// A packed pointer/length of `{"valid":bool,"errors":[{"path","message"}]}`
/// ([`validation::validate_config`]); the host frees it with `dealloc`. A
/// configuration over a load limit, or that is not UTF-8, is one error with
/// an empty path.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes.
#[cfg(feature = "validation")]
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn validate_flags(config_ptr: *const u8, config_len: u32) -> u64 {
    string_to_memory(&validate_flags_internal(config_ptr, config_len))
}

#[cfg(feature = "validation")]
fn validate_flags_internal(config_ptr: *const u8, config_len: u32) -> String {
    let failure = |message: String| {
        ValidationResult::failure(vec![ValidationError::new("", message)]).to_json_string()
    };
    // Reject oversized payloads before touching memory.
    if let Err(e) = limits::check_config_size("Config", config_len as usize) {
        return failure(e);
    }
    // SAFETY: the caller guarantees `config_len` readable bytes at
    // `config_ptr`, unchanged until `validate_flags` returns; nothing
    // borrowed from them outlives the call.
    match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(config) => validation::validate_config(config).to_json_string(),
        Err(e) => failure(format!("Failed to read configuration: {e}")),
    }
}

/// The retained bytes of `config` by component as a JSON object (see
/// [`evaluator::footprint_breakdown`]). Leaves this instance's state alone.
///
/// # Safety
/// `config_ptr` must point to `config_len` readable bytes.
#[cfg(feature = "alloc-stats")]
#[no_mangle]
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub extern "C" fn footprint_breakdown(config_ptr: *const u8, config_len: u32) -> u64 {
    // SAFETY: the caller guarantees `config_len` readable bytes at `config_ptr`.
    let json = match unsafe { memory::str_from_memory(config_ptr, config_len) } {
        Ok(config) => {
            let parts: Vec<String> = evaluator::footprint_breakdown(config)
                .iter()
                .map(|(name, bytes)| format!(r#""{name}":{bytes}"#))
                .collect();
            format!("{{{}}}", parts.join(","))
        }
        Err(e) => serde_json::json!({ "error": e }).to_string(),
    };
    string_to_memory(&json)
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

    // The limit applies to the bytes the host sends: the context after
    // filtering to the flag's required keys, serialized.
    // Checked before reading memory; the evaluator checks the text again.
    if let Err(e) = limits::check_context_size(context_len as usize) {
        return Err(EvaluationResult::error(ErrorCode::InvalidContext, e));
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

        let response = evaluator.update_state(config);
        assert!(response.success);

        let result = evaluator.evaluate_bool("boolFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_int("intFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_float("floatFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_string("stringFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_flag("objectFlag", &json!({}));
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

        evaluator.update_state(config);

        // Test admin role
        let result_admin = evaluator.evaluate_flag("targetedFlag", &json!({"role": "admin"}));
        assert_eq!(result_admin.value, json!("admin-value"));
        assert_eq!(result_admin.variant, Some("admin".to_string()));
        assert_eq!(result_admin.reason, ResolutionReason::TargetingMatch);

        // Test user role
        let result_user = evaluator.evaluate_flag("targetedFlag", &json!({"role": "user"}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_bool("disabledFlag", &json!({}));
        assert_eq!(result.value, Value::Null);
        assert_eq!(result.variant, None);
        assert_eq!(result.reason, ResolutionReason::Disabled);
        assert_eq!(result.error_code, None);
        assert_eq!(result.error_message, None);
    }

    #[test]
    fn test_evaluator_without_configuration_is_flag_not_found() {
        let evaluator = FlagEvaluator::new(ValidationMode::Strict);
        let result = evaluator.evaluate_flag("anyFlag", &json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
        assert_eq!(result.variant, None);
        assert_eq!(result.value, Value::Null);
        assert_eq!(
            result.error_message.as_deref(),
            Some(evaluator::NO_STATE_MESSAGE)
        );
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_flag("nonexistentFlag", &json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
        assert_eq!(result.error_code, Some(ErrorCode::FlagNotFound));
    }

    #[test]
    fn test_evaluator_invalid_json_config() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);

        let invalid_config = r#"{"flags": invalid}"#;
        let result = evaluator.update_state(invalid_config);
        let response = result; // a rejected update, not an error value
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_flag("abTestFlag", &json!({"targetingKey": "user-123"}));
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

        evaluator.update_state(config);

        // Missing (or empty) targetingKey: the fractional shorthand has no
        // bucketing input, returns null, and the default variant is used
        // (flagd ADR fractional-non-string-rand-units).
        let result = evaluator.evaluate_flag("testFlag", &json!({}));
        assert_eq!(result.reason, ResolutionReason::Default);
        assert_eq!(result.value, json!("variant-a"));

        let result = evaluator.evaluate_flag("testFlag", &json!({"targetingKey": ""}));
        assert_eq!(result.reason, ResolutionReason::Default);

        // A non-string targetingKey is rejected the same way.
        let result = evaluator.evaluate_flag("testFlag", &json!({"targetingKey": 42}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_flag("brokenFlag", &json!({}));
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

        evaluator.update_state(config);

        // Admin email
        let result_admin = evaluator.evaluate_flag(
            "complexFlag",
            &json!({"email": "admin@example.com", "appVersion": "1.0.0"}),
        );
        assert_eq!(result_admin.value, json!("premium-tier"));

        // Non-admin with new version
        let result_standard = evaluator.evaluate_flag(
            "complexFlag",
            &json!({"email": "user@example.com", "appVersion": "2.1.0"}),
        );
        assert_eq!(result_standard.value, json!("standard-tier"));

        // Non-admin with old version
        let result_basic = evaluator.evaluate_flag(
            "complexFlag",
            &json!({"email": "user@example.com", "appVersion": "1.5.0"}),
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_flag("enrichedFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_bool("stringFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_string("stringFlag", &json!({}));
        assert_eq!(result.reason, ResolutionReason::Error);
    }

    /// An evaluator with one static flag per value: flag `f<i>` resolves to
    /// `values[i]` (given as JSON text, so number forms like `2.0` stay as written).
    fn evaluator_with_values(values: &[&str]) -> FlagEvaluator {
        let flags: Vec<String> = values
            .iter()
            .enumerate()
            .map(|(i, v)| {
                format!(
                    r#""f{i}": {{"state": "ENABLED", "variants": {{"v": {v}}}, "defaultVariant": "v",
                        "metadata": {{"team": "core"}}}}"#
                )
            })
            .collect();
        let config = format!(r#"{{"flags": {{{}}}}}"#, flags.join(","));
        // Permissive: the schema does not allow every value tested here (arrays).
        let mut evaluator = FlagEvaluator::new(ValidationMode::Permissive);
        let response = evaluator.update_state(&config);
        assert!(response.success, "{:?}", response.error);
        evaluator
    }

    /// Integers convert losslessly or not at all (ARCHITECTURE.md, "Coercion rule").
    #[test]
    fn test_evaluator_type_checking_int_lossless() {
        let accepted = [
            ("2", json!(2)),
            ("2.0", json!(2)),
            ("-3.0", json!(-3)),
            ("9223372036854775807", json!(i64::MAX)),
            ("-9223372036854775808", json!(i64::MIN)),
            // -2^63 as a float is exactly i64::MIN.
            ("-9.223372036854775808e18", json!(i64::MIN)),
            ("-0.0", json!(0)),
            // The largest f64 below 2^63.
            ("9.223372036854775e18", json!(9223372036854774784i64)),
        ];
        let rejected = [
            "1.5",
            "3.14",
            "-0.5",
            // 2^63: just past i64::MAX.
            "9.223372036854775808e18",
            // i64::MAX as f64 rounds to 2^63: rejected too.
            "9.223372036854775807e18",
            // The next f64 below -2^63.
            "-9.223372036854777e18",
            "1e19",
            "18446744073709551615",
            "true",
            "\"2\"",
            "[1]",
            "{\"a\": 1}",
        ];
        let values: Vec<&str> = accepted
            .iter()
            .map(|(v, _)| *v)
            .chain(rejected.iter().copied())
            .collect();
        let evaluator = evaluator_with_values(&values);

        for (i, (text, expected)) in accepted.iter().enumerate() {
            let result = evaluator.evaluate_int(&format!("f{i}"), &json!({}));
            assert_eq!(
                result.error_code, None,
                "{text}: {:?}",
                result.error_message
            );
            assert_eq!(&result.value, expected, "{text}");
            assert_eq!(result.variant.as_deref(), Some("v"), "{text}");
            assert_eq!(result.reason, ResolutionReason::Static, "{text}");
        }
        for (j, text) in rejected.iter().enumerate() {
            let i = accepted.len() + j;
            let result = evaluator.evaluate_int(&format!("f{i}"), &json!({}));
            assert_eq!(result.error_code, Some(ErrorCode::TypeMismatch), "{text}");
            assert_eq!(result.reason, ResolutionReason::Error, "{text}");
            assert_eq!(result.value, Value::Null, "{text}");
            assert_eq!(result.variant, None, "{text}");
            // A mismatch keeps the flag's metadata.
            assert_eq!(
                result.flag_metadata.as_ref().and_then(|m| m.get("team")),
                Some(&json!("core")),
                "{text}"
            );
        }
    }

    /// Floats accept any number; objects only a JSON object.
    #[test]
    fn test_evaluator_type_checking_float_and_object_rule() {
        let evaluator = evaluator_with_values(&[
            "2",
            "18446744073709551615",
            "true",
            "[1, 2]",
            "{\"a\": 1}",
            "\"x\"",
        ]);

        assert_eq!(evaluator.evaluate_float("f0", &json!({})).value, json!(2.0));
        assert_eq!(
            evaluator.evaluate_float("f1", &json!({})).value,
            json!(18446744073709551615u64 as f64)
        );
        let not_a_number = evaluator.evaluate_float("f2", &json!({}));
        assert_eq!(not_a_number.error_code, Some(ErrorCode::TypeMismatch));

        let array = evaluator.evaluate_object("f3", &json!({}));
        assert_eq!(array.error_code, Some(ErrorCode::TypeMismatch));
        assert!(array.flag_metadata.is_some());
        assert_eq!(
            evaluator.evaluate_object("f4", &json!({})).value,
            json!({"a": 1})
        );
        assert_eq!(
            evaluator.evaluate_object("f5", &json!({})).error_code,
            Some(ErrorCode::TypeMismatch)
        );
        // No conversion between strings and booleans.
        assert_eq!(
            evaluator.evaluate_bool("f5", &json!({})).error_code,
            Some(ErrorCode::TypeMismatch)
        );
        assert_eq!(
            evaluator.evaluate_string("f0", &json!({})).error_code,
            Some(ErrorCode::TypeMismatch)
        );
    }

    /// The Rust API rejects a configuration over `MAX_CONFIG_BYTES`, JSON or
    /// YAML, with `success: false`, and keeps serving the loaded state.
    #[test]
    fn test_rust_api_rejects_oversized_config() {
        let mut evaluator = evaluator_with_values(&["1"]);
        let padding = " ".repeat(limits::MAX_CONFIG_BYTES);

        let json = format!(r#"{{"flags": {{}}}}{padding}"#);
        let response = evaluator.update_state(&json);
        assert!(!response.success);
        assert!(response.error.unwrap().contains("exceeds the maximum"));

        let yaml = format!("flags: {{}}\n{padding}");
        let response = evaluator.update_state_from_yaml(&yaml);
        assert!(!response.success);

        let response = evaluator.update_state_json_or_yaml(&yaml);
        assert!(!response.success);

        // The loaded state is unchanged.
        assert_eq!(evaluator.evaluate_int("f0", &json!({})).value, json!(1));
    }

    /// The Rust API answers a context over `MAX_CONTEXT_BYTES` with
    /// INVALID_CONTEXT, measured on what the targeting rule is evaluated
    /// against: keys the rule does not read are filtered out first.
    #[test]
    fn test_rust_api_rejects_oversized_context() {
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);
        let config = r#"{"flags": {
            "targeted": {"state": "ENABLED", "variants": {"on": true, "off": false},
                "defaultVariant": "off",
                "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", "off"]}},
            "static": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"}
        }}"#;
        evaluator.update_state(config);

        let big = "x".repeat(limits::MAX_CONTEXT_BYTES);

        // The large value is read by the rule: rejected.
        let result = evaluator.evaluate_flag("targeted", &json!({"role": big}));
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));
        assert_eq!(result.reason, ResolutionReason::Error);
        let result = evaluator.evaluate_flag("targeted", &json!({"role": big}));
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));
        // A pre-enriched context was measured by its host; a context without
        // `$flagd` is measured like in evaluate_flag.
        let result = evaluator.evaluate_flag_pre_enriched("targeted", &json!({"role": big}));
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));

        // Too deeply nested: INVALID_CONTEXT, without recursing past the limit.
        let deep = (0..limits::MAX_JSON_DEPTH).fold(json!(null), |v, _| json!([v]));
        let result = evaluator.evaluate_flag("targeted", &json!({"role": deep}));
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));
        assert!(result.error_message.unwrap().contains("depth"));

        // Over the limit only after escaping: the exact length decides.
        let escaped = "\n".repeat(limits::MAX_CONTEXT_BYTES / 2 + 1);
        let result = evaluator.evaluate_flag("targeted", &json!({"role": escaped}));
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));

        // Within the limit even though the upper bound is not: evaluated.
        let near = "\n".repeat(limits::MAX_CONTEXT_BYTES / 4);
        let result = evaluator.evaluate_flag("targeted", &json!({"role": near}));
        assert_eq!(result.error_code, None, "{:?}", result.error_message);

        // The large value is filtered out: evaluated.
        let result = evaluator.evaluate_flag("targeted", &json!({"role": "admin", "other": big}));
        assert_eq!(result.error_code, None, "{:?}", result.error_message);
        assert_eq!(result.value, json!(true));

        // A static flag never reads the context.
        let result = evaluator.evaluate_flag("static", &json!({"role": big}));
        assert_eq!(result.error_code, None);

        // The text form is checked on its length.
        let text = format!(r#"{{"role": "{big}"}}"#);
        let result = evaluator.evaluate_flag_str("targeted", &text, true);
        assert_eq!(result.error_code, Some(ErrorCode::InvalidContext));
    }

    /// The Rust API and the WASM path agree at the boundary: both measure the
    /// filtered context before `$flagd` is
    /// added, so a context of exactly `MAX_CONTEXT_BYTES` is evaluated by both
    /// and one byte more is INVALID_CONTEXT in both.
    #[test]
    fn test_context_limit_boundary_matches_wasm() {
        let config = r#"{"flags": {"a-flag-with-a-long-key-name": {"state": "ENABLED",
            "variants": {"on": true, "off": false}, "defaultVariant": "off",
            "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", "off"]}}}}"#;
        let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);
        evaluator.update_state(config);
        // {"role":"…"} is 11 bytes plus the string.
        for (len, expected) in [
            (limits::MAX_CONTEXT_BYTES - 11, None),
            (
                limits::MAX_CONTEXT_BYTES - 9,
                Some(ErrorCode::InvalidContext),
            ),
        ] {
            let context = json!({"role": "x".repeat(len)});
            let text = serde_json::to_string(&context).unwrap();
            let native = evaluator.evaluate_flag("a-flag-with-a-long-key-name", &context);
            let wasm = evaluator.evaluate_flag_str("a-flag-with-a-long-key-name", &text, true);
            assert_eq!(native.error_code, expected, "native, {} bytes", text.len());
            assert_eq!(wasm.error_code, expected, "text, {} bytes", text.len());
        }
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

        evaluator.update_state(config);

        // Float evaluation should accept integers via coercion
        let result = evaluator.evaluate_float("intFlag", &json!({}));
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

        evaluator.update_state(config);

        let result = evaluator.evaluate_object("stringFlag", &json!({}));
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

        evaluator.update_state(config);

        let bool_result = evaluator.evaluate_bool("missingFlag", &json!({}));
        assert_eq!(bool_result.reason, ResolutionReason::Error);

        let string_result = evaluator.evaluate_string("missingFlag", &json!({}));
        assert_eq!(string_result.reason, ResolutionReason::Error);

        let int_result = evaluator.evaluate_int("missingFlag", &json!({}));
        assert_eq!(int_result.reason, ResolutionReason::Error);

        let float_result = evaluator.evaluate_float("missingFlag", &json!({}));
        assert_eq!(float_result.reason, ResolutionReason::Error);

        let object_result = evaluator.evaluate_object("missingFlag", &json!({}));
        assert_eq!(object_result.reason, ResolutionReason::Error);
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

        evaluator.update_state(config);

        let bool_result = evaluator.evaluate_bool("disabledBool", &json!({}));
        assert_eq!(bool_result.value, Value::Null);
        assert_eq!(bool_result.reason, ResolutionReason::Disabled);

        let string_result = evaluator.evaluate_string("disabledString", &json!({}));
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

        evaluator.update_state(config);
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

        let response1 = evaluator.update_state(config1);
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

        let response2 = evaluator.update_state(config2);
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
    use crate::memory::unpack_ptr_len;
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
        LOADED_FLAGS.with(|f| f.borrow_mut().clear());
        guard
    }

    thread_local! {
        /// The `flags` of the last successful `load_flags`, kept as a host
        /// keeps them: the variant table, by flag index.
        static LOADED_FLAGS: std::cell::RefCell<Vec<Value>> = const { std::cell::RefCell::new(Vec::new()) };
    }

    /// Calls the `load_flags` export, and keeps the flags of a successful
    /// load for [`loaded_table`].
    fn load_flags_wasm(config: &str) -> String {
        let config_bytes = config.as_bytes();
        let response = load_flags_internal(config_bytes.as_ptr(), config_bytes.len() as u32);
        let parsed: Value = serde_json::from_str(&response).unwrap();
        if parsed["success"] == true {
            let flags = parsed["flags"].as_array().unwrap().clone();
            LOADED_FLAGS.with(|f| *f.borrow_mut() = flags);
        }
        response
    }

    /// The variant table of the last load: `{key, variants, flagMetadata?}`
    /// per flag index.
    fn loaded_table() -> Value {
        LOADED_FLAGS.with(|f| {
            f.borrow()
                .iter()
                .map(|flag| {
                    let mut entry = json!({"key": flag["key"], "variants": flag["variants"]});
                    if let Some(metadata) = flag.get("flagMetadata") {
                        entry["flagMetadata"] = metadata.clone();
                    }
                    entry
                })
                .collect()
        })
    }

    /// The index of `flag_key` in the last load.
    fn loaded_index(flag_key: &str) -> u32 {
        LOADED_FLAGS.with(|f| {
            f.borrow()
                .iter()
                .position(|flag| flag["key"] == flag_key)
                .expect("flag in the last load") as u32
        })
    }

    /// The error message of the last binary result. Packed pointers are
    /// 32-bit (WASM); natively, read the buffer directly.
    fn binary_message() -> String {
        BINARY_MESSAGE.with(|m| m.borrow().clone())
    }

    /// Calls `evaluate_by_index_bin` and rebuilds the result like a host:
    /// from the code, the variant table and the message.
    fn evaluate_index_wasm(index: u32, context: &str) -> EvaluationResult {
        let table = loaded_table();
        let code = if context.is_empty() {
            evaluate_by_index_bin(index, std::ptr::null(), 0, crate::get_current_time() as i64)
        } else {
            evaluate_by_index_bin(
                index,
                context.as_ptr(),
                context.len() as u32,
                crate::get_current_time() as i64,
            )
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
        evaluate_index_wasm(loaded_index(flag_key), context)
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

        let response_json = load_flags_wasm(config);
        let response: Value = serde_json::from_str(&response_json).unwrap();
        assert_eq!(response["success"], true);
    }

    #[test]
    fn test_wasm_set_validation_mode_status() {
        let _guard = reset_wasm_evaluator();
        let mode = || wasm_evaluator::with_evaluator(|e| e.validation_mode());

        assert_eq!(set_validation_mode_wasm(1), 0);
        assert_eq!(mode(), ValidationMode::Permissive);
        assert_eq!(set_validation_mode_wasm(2), 0);
        assert_eq!(mode(), ValidationMode::Off);
        assert_eq!(set_validation_mode_wasm(0), 0);
        assert_eq!(mode(), ValidationMode::Strict);

        // An invalid mode is rejected and leaves the mode unchanged.
        assert_eq!(set_validation_mode_wasm(3), 1);
        assert_eq!(set_validation_mode_wasm(u32::MAX), 1);
        assert_eq!(mode(), ValidationMode::Strict);
    }

    /// `prepare_flags_since` leaves the configuration of an incremental
    /// prepare for `take_load_reduced` (#362): only the changed flags, which
    /// a Strict host validates; nothing after a whole prepare.
    #[test]
    fn test_prepare_flags_since_leaves_the_reduced_configuration() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let flag = |k: &str, state: &str| {
            format!(r#""{k}":{{"state":"{state}","variants":{{"on":true}},"defaultVariant":"on"}}"#)
        };
        let config = |state: &str| {
            format!(
                r#"{{"flags":{{{},{},{}}},"metadata":{{"v":1}}}}"#,
                flag("a", "ENABLED"),
                flag("b", state),
                flag("c", "ENABLED")
            )
        };
        let prepare = |c: &str, known: &[u8]| -> Value {
            serde_json::from_str(&prepare_flags_since_to(
                ToText,
                c.as_ptr(),
                c.len() as u32,
                known.as_ptr(),
                known.len() as u32,
            ))
            .unwrap()
        };
        let take = || LOAD_REDUCED.with(|r| std::mem::take(&mut *r.borrow_mut()));

        let before = config("ENABLED");
        assert_eq!(prepare(&before, &[])["success"], true);
        assert!(take().is_empty(), "a whole prepare leaves none");
        let known: Vec<u8> =
            compile_cache::prepare_flags_since(&before, ValidationMode::Strict, &[])
                .reuse
                .values()
                .flat_map(|t| t.record())
                .collect();

        // b changed: the reduced configuration has b and the metadata.
        let after = config("DISABLED");
        let r = prepare(&after, &known);
        assert_eq!(r["incremental"], true, "{r}");
        let text = take();
        let reduced: Value = serde_json::from_str(&text).unwrap();
        assert_eq!(
            reduced["flags"]
                .as_object()
                .unwrap()
                .keys()
                .collect::<Vec<_>>(),
            ["b"]
        );
        assert_eq!(reduced["metadata"], serde_json::json!({"v": 1}));
        #[cfg(feature = "validation")]
        assert!(validation::validate_config(&text).valid);
        assert!(take().is_empty(), "taken once");
    }

    /// `validate_flags` validates without loading, in every mode (#341),
    /// and an Off- or Permissive-mode `load_flags` loads what it would reject.
    #[test]
    #[cfg(feature = "validation")]
    fn test_wasm_validate_flags_export() {
        let _guard = reset_wasm_evaluator();
        let validate = |config: &str| -> Value {
            let b = config.as_bytes();
            serde_json::from_str(&validate_flags_internal(b.as_ptr(), b.len() as u32)).unwrap()
        };
        let invalid =
            r#"{"flags":{"f":{"state":"ON","variants":{"a":true},"defaultVariant":"a"}}}"#;

        assert_eq!(
            validate(r#"{"flags":{}}"#),
            json!({"valid": true, "errors": []})
        );
        let result = validate(invalid);
        assert_eq!(result["valid"], false);
        assert!(result["errors"]
            .as_array()
            .unwrap()
            .iter()
            .any(|e| e["path"].as_str().unwrap().starts_with("/flags")));
        // YAML is converted in the core, as by a load.
        let yaml = "flags:\n  f:\n    state: ON\n    variants:\n      a: true\n";
        assert_eq!(validate(yaml)["valid"], false);
        // Limits are one error with an empty path; nothing traps.
        let deep = format!("{}{}", "[".repeat(200), "]".repeat(200));
        let r = validate(&deep);
        assert_eq!(
            (r["valid"].clone(), r["errors"][0]["path"].clone()),
            (json!(false), json!(""))
        );
        assert_eq!(validate("{not json")["valid"], false);

        for mode in [0, 1, 2] {
            assert_eq!(set_validation_mode_wasm(mode), 0);
            let r: Value = serde_json::from_str(&load_flags_wasm(invalid)).unwrap();
            assert_eq!(r["success"], mode != 0, "mode {mode}: {r}");
            // Validation leaves the loaded state alone.
            assert_eq!(validate(r#"{"flags":{}}"#)["valid"], true);
        }
        // Off still rejects what does not parse.
        let r: Value =
            serde_json::from_str(&load_flags_wasm(r#"{"flags":{"f":{"variants":{}}}}"#)).unwrap();
        assert_eq!(r["success"], false);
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

        load_flags_wasm(config);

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

        load_flags_wasm(config);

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

        let response_json = load_flags_wasm(config);
        let response: Value = serde_json::from_str(&response_json).unwrap();
        assert!(response["success"].as_bool().unwrap());

        // The flag's index is its position in the response
        assert_eq!(response["flags"][0]["key"], "boolFlag");
        let bool_flag_index = 0;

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

    /// The output of the last batch export. Packed pointers are 32-bit
    /// (WASM); natively, read the buffer directly.
    fn batch_out(n: usize) -> Vec<binary_result::BinaryResult> {
        BATCH_OUT.with(|o| binary_result::decode_batch(&o.borrow(), n))
    }

    #[test]
    fn test_wasm_batch_exports() {
        let _guard = reset_wasm_evaluator();
        let ts = 1_700_000_000;
        let ctx = r#"{"role": "admin"}"#;
        let indices: Vec<u8> = [0u32, 1, 9].iter().flat_map(|i| i.to_le_bytes()).collect();

        // Before update_state: every item is the no-state error.
        evaluate_by_index_batch_bin(indices.as_ptr(), 12, ctx.as_ptr(), ctx.len() as u32, ts);
        for got in batch_out(3) {
            assert_eq!(got.message.as_deref(), Some(evaluator::NO_STATE_MESSAGE));
            assert_eq!(got.code, evaluate_by_index_bin(0, std::ptr::null(), 0, ts));
        }

        let config = r#"{"flags": {
            "f": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
                  "targeting": {"if": [{"==": [{"var": "role"}, "admin"]}, "on", null]}},
            "g": {"state": "ENABLED", "variants": {"a": "a", "b": "b"}, "defaultVariant": "a",
                  "targeting": {"if": [{"var": "role"}, "missing-variant", null]}}
        }}"#;
        load_flags_wasm(config);
        // A trailing partial word is ignored.
        evaluate_by_index_batch_bin(indices.as_ptr(), 13, ctx.as_ptr(), ctx.len() as u32, ts);
        let got = batch_out(3);
        for (i, index) in [0u32, 1, 9].into_iter().enumerate() {
            let code = evaluate_by_index_bin(index, ctx.as_ptr(), ctx.len() as u32, ts);
            assert_eq!(got[i].code, code, "index {index}");
            assert_eq!(
                got[i].message.clone().unwrap_or_default(),
                if code & binary_result::HAS_MESSAGE != 0 {
                    binary_message()
                } else {
                    String::new()
                }
            );
        }
        assert!(got[2].message.is_some(), "index 9 has no flag");

        let status = || BATCH_OUT.with(|o| binary_result::batch_status(&o.borrow()));
        assert_eq!(status(), Some(binary_result::BATCH_OK));

        // An oversized context is read before the lookup: its error reaches
        // every item, as for single evaluation, and the batch is rejected.
        let big = format!(r#"{{"k": "{}"}}"#, "x".repeat(limits::MAX_CONTEXT_BYTES));
        evaluate_by_index_batch_bin(indices.as_ptr(), 12, big.as_ptr(), big.len() as u32, ts);
        assert_eq!(status(), Some(binary_result::BATCH_CONTEXT_REJECTED));
        for (got, index) in batch_out(3).into_iter().zip([0u32, 1, 9]) {
            let single = evaluate_by_index_bin(index, big.as_ptr(), big.len() as u32, ts);
            assert_eq!(got.code, single);
            assert_eq!(got.message.unwrap(), binary_message());
        }

        // A context that does not parse (too deep) is parsed after the
        // lookup: an index without a flag keeps its own error.
        let deep = format!(r#"{{"k": {}1{}}}"#, "[".repeat(5000), "]".repeat(5000));
        evaluate_by_index_batch_bin(indices.as_ptr(), 12, deep.as_ptr(), deep.len() as u32, ts);
        assert_eq!(status(), Some(binary_result::BATCH_CONTEXT_REJECTED));
        for (got, index) in batch_out(3).into_iter().zip([0u32, 1, 9]) {
            let single = evaluate_by_index_bin(index, deep.as_ptr(), deep.len() as u32, ts);
            assert_eq!(got.code, single, "index {index}");
            assert_eq!(got.message.unwrap(), binary_message());
        }

        // The compile cache: misses in place, hits as eval_cached_bin.
        compile_cache::clear_cache();
        let prepared = compile_cache::prepare_flags(config, ValidationMode::Strict);
        let f = &prepared.cache_flags.unwrap()["f"];
        compile_cache::eval_compile_bin(f.hash, &f.payload, "", ts);
        let hashes: Vec<u8> = [f.hash, 42].iter().flat_map(|h| h.to_le_bytes()).collect();
        eval_cached_batch_bin(hashes.as_ptr(), 16, ctx.as_ptr(), ctx.len() as u32, ts);
        let got = batch_out(2);
        assert_eq!(
            got[0].code,
            eval_cached_bin(f.hash, ctx.as_ptr(), ctx.len() as u32, ts)
        );
        assert_eq!(got[1].code, binary_result::CACHE_MISS);
        // A miss stays a miss with a context that does not parse.
        eval_cached_batch_bin(hashes.as_ptr(), 16, deep.as_ptr(), deep.len() as u32, ts);
        assert_eq!(status(), Some(binary_result::BATCH_CONTEXT_REJECTED));
        let got = batch_out(2);
        assert_eq!(
            got[0].code,
            eval_cached_bin(f.hash, deep.as_ptr(), deep.len() as u32, ts)
        );
        assert_eq!(got[1].code, binary_result::CACHE_MISS);
        eval_cached_batch_bin(std::ptr::null(), 0, std::ptr::null(), 0, ts);
        assert_eq!(BATCH_OUT.with(|o| o.borrow().len()), 4, "status only");
        compile_cache::clear_cache();
    }

    #[test]
    fn test_wasm_evaluate_by_index_bin_exports() {
        use crate::binary_result::{HAS_MESSAGE, NO_VARIANT, REASON_SHIFT, VARIANT_MASK};
        let _guard = reset_wasm_evaluator();

        // Packed pointers are 32-bit (WASM); natively, read the buffers the
        // exports return directly.
        let message = binary_message;
        let table_json = || loaded_table().to_string();

        // Before update_state: an error with a message, and an empty table.
        let code = evaluate_by_index_bin(0, std::ptr::null(), 0, crate::get_current_time() as i64);
        assert_ne!(code & HAS_MESSAGE, 0);
        assert_eq!(
            message(),
            "Flag state not initialized. Load a flag configuration first."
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
        load_flags_wasm(config);
        let index = loaded_index("f");

        let table: Value = serde_json::from_str(&table_json()).unwrap();
        assert_eq!(
            table,
            json!([{"key": "f", "variants": [["off", false], ["on", true]]}])
        );

        let ctx =
            r#"{"role": "admin", "targetingKey": "", "$flagd": {"flagKey": "f", "timestamp": 1}}"#;
        let code = evaluate_by_index_bin(
            index,
            ctx.as_ptr(),
            ctx.len() as u32,
            crate::get_current_time() as i64,
        );
        assert_eq!(
            code,
            1 | (2 << REASON_SHIFT),
            "TARGETING_MATCH, variant 'on'"
        );
        assert_eq!(message(), "", "no message after a success");

        let ctx = r#"{"role": "user"}"#;
        let code = evaluate_by_index_bin(
            index,
            ctx.as_ptr(),
            ctx.len() as u32,
            crate::get_current_time() as i64,
        );
        assert_eq!(code, (1 << REASON_SHIFT), "DEFAULT, variant 'off'");

        let bad = "{nope";
        let code = evaluate_by_index_bin(
            index,
            bad.as_ptr(),
            bad.len() as u32,
            crate::get_current_time() as i64,
        );
        assert_eq!(code & VARIANT_MASK, NO_VARIANT);
        assert_ne!(code & HAS_MESSAGE, 0);
        // The native API's message (the WASM load keeps no flags for it).
        let mut native = evaluator::FlagEvaluator::new(ValidationMode::Strict);
        assert!(native.update_state(config).success);
        let expected = native.evaluate_flag_by_index_str(index, bad);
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

        load_flags_wasm(config);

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

        let response = evaluator.update_state(config);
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

        let response = evaluator.update_state(config);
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

        let response = evaluator.update_state(config);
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
        let response = evaluator.update_state(config);
        let indices = response.flag_indices.unwrap();
        for ctx in [
            json!({"role": "admin", "v": "1.3.0", "email": "a@x", "targetingKey": "u1"}),
            json!({"role": "user", "targetingKey": "u2"}),
            json!({}),
            json!({"targetingKey": "u3", "$flagd": {"flagKey": "ab", "timestamp": 1}}),
        ] {
            for key in ["t", "ab"] {
                let by_value = evaluator.evaluate_flag_pre_enriched(key, &ctx);
                let by_str = evaluator.evaluate_flag_by_index_str(indices[key], &ctx.to_string());
                assert_eq!(by_value.value, by_str.value, "{key} {ctx}");
                assert_eq!(by_value.variant, by_str.variant, "{key} {ctx}");
                assert_eq!(by_value.reason, by_str.reason, "{key} {ctx}");
                let always = evaluator.evaluate_flag(key, &ctx);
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

        let response = evaluator.update_state(config);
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

        let response = evaluator.update_state(config);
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

        let result_by_index = evaluator.evaluate_flag_by_index(index, &context);
        let result_by_key = evaluator.evaluate_flag("targetedFlag", &json!({"role": "admin"}));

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

        evaluator.update_state(config);

        // Pre-enriched context (has $flagd)
        let context = json!({
            "targetingKey": "user-123",
            "$flagd": {
                "flagKey": "myFlag",
                "timestamp": 1234567890
            }
        });

        let result = evaluator.evaluate_flag_pre_enriched("myFlag", &context);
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

        evaluator.update_state(config);

        // Context without $flagd — should fall back to normal enrichment
        let context = json!({"targetingKey": "user-456"});
        let result = evaluator.evaluate_flag_pre_enriched("myFlag", &context);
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

        let response = evaluator.update_state(config);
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

        let response = evaluator.update_state(config);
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
    /// limit. The size check fires before `str_from_memory` is ever called.
    #[test]
    fn test_oversized_config_rejected() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let tiny_config = b"{";
        let over_limit = (limits::MAX_CONFIG_BYTES + 1) as u32;
        let response_str = load_flags_internal(tiny_config.as_ptr(), over_limit);
        let response: serde_json::Value = serde_json::from_str(&response_str)
            .expect("load_flags_internal must return valid JSON");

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

    /// `forget_cached` reads little-endian u64 hashes, ignores trailing bytes
    /// short of a hash, and does nothing for a null pointer or a length under 8.
    #[test]
    fn test_forget_cached_export() {
        let config = r#"{"flags": {
            "a": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                  "targeting": {"if": [{"var": "x"}, "on", "off"]}},
            "b": {"state": "ENABLED", "defaultVariant": "off", "variants": {"on": true, "off": false},
                  "targeting": {"if": [{"var": "y"}, "on", "off"]}}}}"#;
        let flags = compile_cache::prepare_flags(config, ValidationMode::Strict)
            .cache_flags
            .expect("prepared");
        compile_cache::clear_cache();
        for pf in flags.values() {
            compile_cache::eval_compile_bin(pf.hash, &pf.payload, "{}", 0);
        }
        assert_eq!(compile_cache::cache_len(), 2);

        assert_eq!(forget_cached(std::ptr::null(), 0), 0);
        let a = flags["a"].hash.to_le_bytes();
        assert_eq!(forget_cached(a.as_ptr(), 7), 0, "under 8 bytes");
        assert_eq!(compile_cache::cache_len(), 2);

        // Hash a, then 5 trailing bytes that are not a whole hash.
        let mut bytes = a.to_vec();
        bytes.extend_from_slice(&flags["b"].hash.to_le_bytes()[..5]);
        assert_eq!(forget_cached(bytes.as_ptr(), bytes.len() as u32), 1);
        assert_eq!(compile_cache::cache_len(), 1);
        assert!(compile_cache::eval_cached_bin(flags["a"].hash, "{}", 0).is_none());
        assert!(compile_cache::eval_cached_bin(flags["b"].hash, "{}", 0).is_some());
        compile_cache::clear_cache();
    }

    /// Verifies that `prepare_flags` applies the same `MAX_CONFIG_BYTES` check as
    /// `update_state`: a claimed length above the limit is rejected before the
    /// one-byte buffer behind the pointer is read.
    #[test]
    fn test_oversized_config_rejected_by_prepare_flags() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let tiny_config = b"{";
        let over_limit = (limits::MAX_CONFIG_BYTES + 1) as u32;
        let response_str = prepare_flags_internal(tiny_config.as_ptr(), over_limit);
        let response: serde_json::Value = serde_json::from_str(&response_str)
            .expect("prepare_flags_internal must return valid JSON");

        assert_eq!(
            response["success"].as_bool(),
            Some(false),
            "Expected success=false for oversized config, got: {response}"
        );
        let error = response["error"].as_str().expect("Expected error message");
        assert!(error.contains("Config size"), "{error}");
    }

    /// `update_state` and `prepare_flags` report a rejected configuration with
    /// the same JSON: `success: false` and `error`, no `changedFlags`.
    #[test]
    fn test_rejected_update_has_one_json_shape() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let tiny_config = b"{";
        let over_limit = (limits::MAX_CONFIG_BYTES + 1) as u32;
        let update = load_flags_internal(tiny_config.as_ptr(), over_limit);
        let prepare = prepare_flags_internal(tiny_config.as_ptr(), over_limit);
        assert_eq!(update, prepare);
        let parsed: serde_json::Value = serde_json::from_str(&update).unwrap();
        assert_eq!(parsed.as_object().unwrap().len(), 2, "{update}");
        assert_eq!(parsed["success"], false);
        assert!(parsed["error"].as_str().unwrap().contains("Config size"));

        // YAML that does not parse: the same shape from both exports.
        let bad_yaml = b"flags:\n  bad: [unclosed";
        let update = load_flags_internal(bad_yaml.as_ptr(), bad_yaml.len() as u32);
        let prepare = prepare_flags_internal(bad_yaml.as_ptr(), bad_yaml.len() as u32);
        assert_eq!(update, prepare);
        let parsed: serde_json::Value = serde_json::from_str(&update).unwrap();
        assert_eq!(parsed.as_object().unwrap().len(), 2, "{update}");
        assert!(parsed["error"]
            .as_str()
            .unwrap()
            .contains("Failed to parse YAML"));
    }

    /// `prepare_flags_since` reads the host's tokens as 24-byte records and
    /// answers with the indices of the stale ones; a rejection has the shape
    /// of `prepare_flags`'.
    #[test]
    fn test_prepare_flags_since_export() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let flag = |k: &str, v: &str| {
            format!(
                r#""{k}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v},"off":0}},"targeting":{{"if":[{{"var":"x"}},"on","off"]}}}}"#
            )
        };
        let config = |b: &str| {
            format!(
                r#"{{"flags":{{{},{},{}}}}}"#,
                flag("a", "1"),
                flag("b", b),
                flag("c", "3")
            )
        };
        let first: serde_json::Value =
            serde_json::from_str(&prepare_flags_since_internal(&config("2"), &[])).unwrap();
        assert!(first.get("incremental").is_none(), "{first}");
        assert_eq!(
            first["cacheFlags"].as_object().map(|m| m.len()),
            Some(3),
            "{first}"
        );
        // A token is a string of 48 hex digits: its record, hex-encoded.
        let token = |k: &str| {
            let hex = first["reuse"][k].as_str().unwrap();
            assert_eq!(hex.len(), 2 * compile_cache::ReuseToken::RECORD, "{hex}");
            let bytes: Vec<u8> = (0..hex.len())
                .step_by(2)
                .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
                .collect();
            compile_cache::ReuseToken::from_record(&bytes)
        };
        let known = [token("c"), token("b"), token("a")];
        let next: serde_json::Value =
            serde_json::from_str(&prepare_flags_since_internal(&config("9"), &known)).unwrap();
        assert_eq!(next["incremental"], true, "{next}");
        assert_eq!(next["stale"], serde_json::json!([1]));
        let prepared: Vec<&String> = next["cacheFlags"].as_object().unwrap().keys().collect();
        assert_eq!(prepared, ["b"]);
        assert!(next["reuse"]["b"].is_string());

        // A rejection: the shape of prepare_flags', no stale tokens.
        let bad_yaml = "flags:\n  bad: [unclosed";
        let since = prepare_flags_since_internal(bad_yaml, &known);
        let prepare = prepare_flags_internal(bad_yaml.as_ptr(), bad_yaml.len() as u32);
        assert_eq!(since, prepare);
    }

    /// Schema-invalid configurations reach the evaluator module's loader in
    /// Strict since #362 (it loads, then the host validates), as they reach
    /// it in Permissive and Off: `load_flags_since` and `prepare_flags_since`,
    /// whole and incremental, answer each with JSON (loaded, or an error),
    /// and never panic, which traps in the WASM build (`panic = "abort"`).
    /// Run in Off, which loads without the schema as the evaluator module
    /// does.
    #[test]
    fn schema_invalid_input_is_an_answer_not_a_trap() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        assert_eq!(set_validation_mode_wasm(2), 0);
        const OK: &str =
            r#"{"state":"ENABLED","variants":{"on":true,"off":false},"defaultVariant":"on"}"#;
        let flags: &[&str] = &[
            r#"{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}"#,
            r#"{"variants":{"a":true},"defaultVariant":"a"}"#,
            r#"{"state":"ENABLED","defaultVariant":"a"}"#,
            r#"{"state":"ENABLED","variants":{},"defaultVariant":"a"}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"missing"}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":7}"#,
            r#"{"state":"ENABLED","variants":[true,false],"defaultVariant":"a"}"#,
            r#"{"state":"ENABLED","variants":{"a":true,"b":"x","c":1},"defaultVariant":"a"}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":"a"}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":[1,2]}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"bogus":1}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"if":[]}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"var":{}}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"fractional":"x"}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"fractional":[["a",-5],["b","x"]]}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"sem_ver":1}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"starts_with":[]}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"cat":[[{"bogus":1}]]}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","targeting":{"$ref":"missing"}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","metadata":{"x":{"y":1}}}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","metadata":[1]}"#,
            r#"{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a","unknown":1}"#,
            r#"[1,2]"#,
            r#""flag""#,
            r#"7"#,
            r#"null"#,
        ];
        let config = |f: &str, rest: &str| {
            format!(r#"{{"flags":{{"a":{OK},"b":{OK},"c":{OK},"f":{f}}}{rest}}}"#)
        };
        let mut configs: Vec<String> = flags.iter().map(|f| config(f, "")).collect();
        for rest in [
            r#","$evaluators":[]"#,
            r#","$evaluators":{"e":"x"}"#,
            r#","metadata":{"x":[1]}"#,
            r#","unknown":true"#,
        ] {
            configs.push(config(OK, rest));
        }
        configs.extend(
            [r#"{"flags":[]}"#, r#"{}"#, r#"[]"#, r#"{"flags":{"":{}}}"#].map(String::from),
        );

        let answer = |what: &str, c: &str, text: String| -> serde_json::Value {
            serde_json::from_str(&text).unwrap_or_else(|e| panic!("{what} {c}: {e}: {text}"))
        };
        let tokens = || LOAD_TOKENS.with(|t| std::mem::take(&mut *t.borrow_mut()));
        let prepare = |c: &str, known: &[u8]| {
            prepare_flags_since_to(
                ToText,
                c.as_ptr(),
                c.len() as u32,
                known.as_ptr(),
                known.len() as u32,
            )
        };
        let base = config(OK, "");
        for c in &configs {
            // Whole.
            answer("load", c, load_flags_since_internal(c, &[]));
            answer("prepare", c, prepare(c, &[]));
            // Incremental, from a valid configuration's tokens.
            let r = answer("load", &base, load_flags_since_internal(&base, &[]));
            assert_eq!(r["success"], true);
            let known: Vec<compile_cache::ReuseToken> = tokens()
                .as_chunks::<{ compile_cache::ReuseToken::RECORD }>()
                .0
                .iter()
                .map(|record| compile_cache::ReuseToken::from_record(record))
                .collect();
            answer("incremental load", c, load_flags_since_internal(c, &known));
            let records: Vec<u8> =
                compile_cache::prepare_flags_since(&base, ValidationMode::Off, &[])
                    .reuse
                    .values()
                    .flat_map(|t| t.record())
                    .collect();
            answer("incremental prepare", c, prepare(c, &records));
            LOAD_REDUCED.with(|r| r.borrow_mut().clear());
            tokens();
        }
        assert_eq!(set_validation_mode_wasm(0), 0);
    }

    /// After an incremental `load_flags_since`, `take_load_reduced` hands
    /// the host the configuration it loaded: the changed flag only, which a
    /// Strict host validates (#362); nothing after a whole load or a
    /// refusal.
    #[test]
    fn test_load_flags_since_leaves_the_reduced_configuration() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let flag = |k: &str, v: &str| {
            format!(
                r#""{k}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v},"off":0}},"targeting":{{"if":[{{"var":"x"}},"on","off"]}}}}"#
            )
        };
        let config = |b: &str| {
            let flags: Vec<String> = (0..12)
                .map(|i| flag(&format!("k{i:02}"), if i == 5 { b } else { "1" }))
                .collect();
            format!(
                r#"{{"$evaluators":{{"e":{{"in":[{{"var":"x"}},["a"]]}}}},"flags":{{{}}}}}"#,
                flags.join(",")
            )
        };
        let take = || -> Vec<compile_cache::ReuseToken> {
            let bytes = LOAD_TOKENS.with(|t| std::mem::take(&mut *t.borrow_mut()));
            bytes
                .as_chunks::<{ compile_cache::ReuseToken::RECORD }>()
                .0
                .iter()
                .map(|record| compile_cache::ReuseToken::from_record(record))
                .collect()
        };
        let reduced = || LOAD_REDUCED.with(|r| std::mem::take(&mut *r.borrow_mut()));

        let whole: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&config("2"), &[])).unwrap();
        assert_eq!(whole["success"], true);
        assert!(reduced().is_empty(), "a whole load leaves none");
        let known = take();
        assert_eq!(known.len(), 12);

        let incremental: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&config("9"), &known)).unwrap();
        assert_eq!(incremental["success"], true);
        assert_eq!(incremental["incremental"], true, "{incremental}");
        let text = reduced();
        let v: serde_json::Value = serde_json::from_str(&text).unwrap();
        assert_eq!(
            v["flags"].as_object().unwrap().keys().collect::<Vec<_>>(),
            ["k05"]
        );
        assert!(v["$evaluators"]["e"].is_object());
        #[cfg(feature = "validation")]
        assert!(validation::validate_config(&text).valid);
        assert!(reduced().is_empty(), "taken once");

        // A refusal (tokens of another configuration) leaves none, nor does
        // a load that drops an untaken one.
        let loaded = take();
        let _ = load_flags_since_internal(&config("7"), &loaded);
        assert!(reduced().is_empty(), "a refusal leaves none");
    }

    /// `load_flags_since` (#330): without records, `load_flags`' response
    /// plus the tokens (JSON or YAML); with them, an incremental response in
    /// the instance that holds those flags, or the reload shape, which a
    /// host that does not know it reads as a rejection.
    #[test]
    fn test_load_flags_since_export() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let flag = |k: &str, v: &str| {
            format!(
                r#""{k}":{{"state":"ENABLED","defaultVariant":"on","variants":{{"on":{v},"off":0}},"targeting":{{"if":[{{"var":"x"}},"on","off"]}}}}"#
            )
        };
        let config = |b: &str| {
            let flags: Vec<String> = (0..12)
                .map(|i| flag(&format!("k{i:02}"), if i == 5 { b } else { "1" }))
                .collect();
            format!(r#"{{"flags":{{{}}}}}"#, flags.join(","))
        };
        // The records the last load left for the host, taken once.
        // (Read from the thread-local: `take_load_tokens` packs a 32-bit
        // pointer, which a native test cannot follow.)
        let take = || -> Vec<compile_cache::ReuseToken> {
            let bytes = LOAD_TOKENS.with(|t| std::mem::take(&mut *t.borrow_mut()));
            bytes
                .as_chunks::<{ compile_cache::ReuseToken::RECORD }>()
                .0
                .iter()
                .map(|record| compile_cache::ReuseToken::from_record(record))
                .collect()
        };
        let first: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&config("2"), &[])).unwrap();
        let known = take();
        assert_eq!(known.len(), 12);
        assert!(take().is_empty(), "taken once");
        let plain: serde_json::Value = serde_json::from_str(&load_flags_internal(
            config("2").as_ptr(),
            config("2").len() as u32,
        ))
        .unwrap();
        assert_eq!(first, plain);

        // YAML: the same tokens as its JSON.
        let yaml = serde_yaml::to_string(
            &serde_json::from_str::<serde_json::Value>(&config("2")).unwrap(),
        )
        .unwrap();
        let from_yaml: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&yaml, &[])).unwrap();
        assert_eq!(from_yaml["flags"], first["flags"]);
        assert_eq!(take().len(), 12);

        // The probe: k05 changed (1), no records or every flag changed (0).
        let records: Vec<u8> = known.iter().flat_map(|t| t.record()).collect();
        let probe = |c: &str, r: &[u8]| {
            load_flags_since_possible(c.as_ptr(), c.len() as u32, r.as_ptr(), r.len() as u32)
        };
        assert_eq!(probe(&config("9"), &records), 1);
        assert_eq!(probe(&config("9"), &[]), 0);
        assert_eq!(probe(&config("2").replace("k", "j"), &records), 0);
        assert_eq!(probe("{", &records), 0);

        // The instance holds config("2") (loaded last from YAML): k05
        // changed.
        let next: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&config("9"), &known)).unwrap();
        assert_eq!(next["incremental"], true, "{next}");
        assert_eq!(next["stale"], serde_json::json!([5]));
        assert_eq!(next["at"], serde_json::json!([5]));
        assert_eq!(next["count"], 12);
        assert_eq!(next["flags"][0]["key"], "k05");
        assert_eq!(take().len(), 1);

        // Tokens of another configuration: reload, nothing loaded.
        let reload: serde_json::Value =
            serde_json::from_str(&load_flags_since_internal(&config("9"), &known[1..])).unwrap();
        assert_eq!(reload["success"], false);
        assert_eq!(reload["reload"], true);
        assert!(reload["error"].as_str().unwrap().contains("incremental"));

        // A rejection without records: load_flags' rejection.
        let bad = "flags:\n  bad: [unclosed";
        assert_eq!(
            load_flags_since_internal(bad, &[]),
            load_flags_internal(bad.as_ptr(), bad.len() as u32)
        );
    }

    /// Verifies that `eval_compile_bin` rejects a flag payload length exceeding
    /// `MAX_CONFIG_BYTES` with a deterministic PARSE_ERROR, before the one-byte
    /// buffer behind the pointer is read.
    #[test]
    fn test_oversized_flag_payload_rejected() {
        let _guard = TEST_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let tiny_payload = b"{";
        let over_limit = (limits::MAX_CONFIG_BYTES + 1) as u32;

        let code = eval_compile_bin(
            1,
            tiny_payload.as_ptr(),
            over_limit,
            std::ptr::null(),
            0,
            crate::get_current_time() as i64,
        );
        let message = BINARY_MESSAGE.with(|m| m.borrow().clone());

        assert_eq!(
            (code >> binary_result::REASON_SHIFT) & binary_result::FIELD_MASK,
            binary_result::reason_code(&types::ResolutionReason::Error),
            "Expected ERROR reason for oversized flag payload, got: {code:#010x} {message}"
        );
        assert_eq!(
            (code >> binary_result::ERROR_SHIFT) & binary_result::FIELD_MASK,
            binary_result::error_code(Some(&types::ErrorCode::ParseError)),
            "Expected PARSE_ERROR for oversized flag payload, got: {code:#010x} {message}"
        );
        assert!(message.contains("Flag payload size"), "{message}");
        assert_eq!(compile_cache::cache_len(), 0, "nothing may be cached");
    }

    /// Verifies that a context payload length exceeding `MAX_CONTEXT_BYTES` (1 MB)
    /// is rejected during flag evaluation with a deterministic INVALID_CONTEXT.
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
        load_flags_internal(config.as_bytes().as_ptr(), config.len() as u32);

        let tiny_ctx = b"{";
        let over_limit = (limits::MAX_CONTEXT_BYTES + 1) as u32;

        // The only flag has index 0.
        let code = evaluate_by_index_bin(
            0,
            tiny_ctx.as_ptr(),
            over_limit,
            crate::get_current_time() as i64,
        );
        let message = BINARY_MESSAGE.with(|m| m.borrow().clone());

        assert_eq!(
            (code >> binary_result::REASON_SHIFT) & binary_result::FIELD_MASK,
            binary_result::reason_code(&types::ResolutionReason::Error),
            "Expected ERROR reason for oversized context, got: {code:#010x} {message}"
        );
        assert_eq!(
            (code >> binary_result::ERROR_SHIFT) & binary_result::FIELD_MASK,
            binary_result::error_code(Some(&types::ErrorCode::InvalidContext)),
            "Expected INVALID_CONTEXT for oversized context, got: {code:#010x} {message}"
        );
        assert!(message.contains("exceeds"), "{message}");
    }
}

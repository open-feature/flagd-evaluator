// pythonize::depythonize returns errors that auto-convert to PyErr via Into,
// which clippy flags as "useless conversion" when used with the ? operator.
#![allow(clippy::useless_conversion)]

use ::flagd_evaluator::{
    as_lossless_i64, ErrorCode, EvaluationResult, ResolutionReason, ValidationMode,
};
use pyo3::gc::PyVisit;
use pyo3::prelude::*;
use pyo3::types::{PyDict, PyList, PyTuple, PyWeakrefReference};
use pyo3::PyTraverseError;
use serde_json::{Map, Value};
use std::collections::hash_map::DefaultHasher;
use std::collections::{HashMap, HashSet};
use std::hash::{Hash, Hasher};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Condvar, Mutex, MutexGuard};
use std::thread::{JoinHandle, ThreadId};

/// The binding reports the core's FALLBACK (no variant, no value: the
/// caller's default applies) as DEFAULT, the reason flagd providers report.
fn report_fallback_as_default(mut result: EvaluationResult) -> EvaluationResult {
    if result.reason == ResolutionReason::Fallback {
        result.reason = ResolutionReason::Default;
    }
    result
}

/// The type a typed method asks for.
#[derive(Clone, Copy, PartialEq)]
enum ExpectedType {
    Boolean,
    String,
    Integer,
    Float,
    Object,
}

impl ExpectedType {
    fn name(self) -> &'static str {
        match self {
            ExpectedType::Boolean => "boolean",
            ExpectedType::String => "string",
            ExpectedType::Integer => "integer",
            ExpectedType::Float => "float",
            ExpectedType::Object => "object",
        }
    }
}

fn json_type_name(value: &Value) -> &'static str {
    match value {
        Value::Null => "null",
        Value::Bool(_) => "boolean",
        Value::Number(n) if n.is_f64() => "float",
        Value::Number(_) => "integer",
        Value::String(_) => "string",
        Value::Array(_) => "array",
        Value::Object(_) => "object",
    }
}

fn error_code_name(code: &ErrorCode) -> &'static str {
    match code {
        ErrorCode::FlagNotFound => "FLAG_NOT_FOUND",
        ErrorCode::ParseError => "PARSE_ERROR",
        ErrorCode::TypeMismatch => "TYPE_MISMATCH",
        ErrorCode::General => "GENERAL",
        ErrorCode::InvalidContext => "INVALID_CONTEXT",
    }
}

/// The contract's coercion rule (ARCHITECTURE.md, "Coercion rule"): a result
/// with an error code or without a value is returned as is; a value of the
/// requested type is converted (integer: losslessly; float: an integer
/// becomes a float); any other value is a TYPE_MISMATCH that keeps the
/// flag's metadata.
fn coerce(mut result: EvaluationResult, expected: ExpectedType) -> EvaluationResult {
    if result.error_code.is_some() || result.value.is_null() {
        return result;
    }
    let accepted = match expected {
        ExpectedType::Boolean => result.value.is_boolean(),
        ExpectedType::String => result.value.is_string(),
        ExpectedType::Integer => match as_lossless_i64(&result.value) {
            Some(i) => {
                result.value = Value::Number(i.into());
                true
            }
            None => false,
        },
        ExpectedType::Float => {
            if let Some(number) = result
                .value
                .as_f64()
                .filter(|_| !result.value.is_f64())
                .and_then(serde_json::Number::from_f64)
            {
                result.value = Value::Number(number);
            }
            result.value.is_number()
        }
        ExpectedType::Object => result.value.is_object(),
    };
    if accepted {
        return result;
    }
    let message = if expected == ExpectedType::Integer && result.value.is_number() {
        format!(
            "Flag value has incorrect type. Expected integer, got {} (not an integer in the i64 range)",
            result.value
        )
    } else {
        format!(
            "Flag value has incorrect type. Expected {}, got {}",
            expected.name(),
            json_type_name(&result.value)
        )
    };
    EvaluationResult {
        value: Value::Null,
        variant: None,
        reason: ResolutionReason::Error,
        error_code: Some(ErrorCode::TypeMismatch),
        error_message: Some(message),
        flag_metadata: result.flag_metadata,
    }
}

/// The details dict of a typed method: `value`, `variant`, `reason`,
/// `errorCode`, `errorMessage` and `flagMetadata`, always all six. The
/// caller's default is the value on an error or when there is no value.
fn details(
    py: Python<'_>,
    result: EvaluationResult,
    default_value: Py<PyAny>,
) -> PyResult<Py<PyAny>> {
    let dict = PyDict::new(py);
    if result.error_code.is_some() || result.value.is_null() {
        dict.set_item("value", default_value)?;
        dict.set_item("variant", py.None())?;
    } else {
        dict.set_item("value", to_python(py, &result.value)?)?;
        dict.set_item("variant", result.variant)?;
    }
    dict.set_item("reason", result.reason.as_str())?;
    dict.set_item("errorCode", result.error_code.as_ref().map(error_code_name))?;
    dict.set_item("errorMessage", result.error_message)?;
    let metadata: Map<String, Value> = result
        .flag_metadata
        .unwrap_or_default()
        .into_iter()
        .collect();
    dict.set_item("flagMetadata", to_python(py, &Value::Object(metadata))?)?;
    Ok(dict.into_any().unbind())
}

fn to_python(py: Python<'_>, value: &Value) -> PyResult<Py<PyAny>> {
    pythonize::pythonize(py, value)
        .map(|bound| bound.unbind())
        .map_err(|e| {
            PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                "Failed to convert result: {}",
                e
            ))
        })
}

fn closed_error() -> PyErr {
    PyErr::new::<pyo3::exceptions::PyRuntimeError, _>("evaluator is closed")
}

/// The logger of the default warnings handler and of a failing handler.
fn logger(py: Python<'_>) -> PyResult<Bound<'_, PyAny>> {
    py.import("logging")?
        .getattr("getLogger")?
        .call1(("flagd_evaluator",))
}

/// The state the background validator (#341) shares with its worker thread.
#[derive(Default)]
struct ValidatorState {
    /// The latest successful update not taken by the worker yet: latest wins.
    pending: Option<(u64, String)>,
    /// The sequence number of the latest successful update.
    latest: u64,
    /// The worker is validating (or reporting) an update.
    busy: bool,
    /// Set by close() or drop: the worker exits, nothing is reported.
    stop: bool,
    /// A worker thread runs (set when it is spawned, cleared as it exits).
    running: bool,
    /// The worker thread's id: a handler that closes the evaluator does not
    /// wait for itself.
    worker_id: Option<ThreadId>,
}

/// Clears `running` as the worker exits, also by a panic.
struct Exiting<'a>(&'a ValidatorShared);

impl Drop for Exiting<'_> {
    fn drop(&mut self) {
        self.0.lock().running = false;
        self.0.changed.notify_all();
    }
}

/// The `on_validation_warnings` callable (None logs a warning), owned by the
/// evaluator. The worker reaches it through a weak reference only, so a
/// handler that refers to its evaluator does not keep the evaluator (and the
/// thread) alive: the cycle runs through Python objects the collector sees.
#[pyclass(frozen, weakref)]
struct HandlerHolder {
    handler: Option<Py<PyAny>>,
}

#[pymethods]
impl HandlerHolder {
    fn __traverse__(&self, visit: PyVisit<'_>) -> Result<(), PyTraverseError> {
        visit.call(&self.handler)
    }
}

struct ValidatorShared {
    state: Mutex<ValidatorState>,
    changed: Condvar,
    /// A weak reference to the evaluator's HandlerHolder.
    holder: Py<PyWeakrefReference>,
}

impl ValidatorShared {
    fn new(holder: Py<PyWeakrefReference>) -> Self {
        ValidatorShared {
            state: Mutex::new(ValidatorState::default()),
            changed: Condvar::new(),
            holder,
        }
    }

    /// The state, also after a panic elsewhere poisoned the lock.
    fn lock(&self) -> MutexGuard<'_, ValidatorState> {
        self.state.lock().unwrap_or_else(|e| e.into_inner())
    }

    /// The worker: takes the pending update, validates it with the GIL
    /// released, and reports errors only if the update is still the latest
    /// and the evaluator is open. One thread per evaluator, kept until close,
    /// so the schema compiled into its thread-local cache is reused. A panic
    /// in a validation or report is caught and logged; the worker goes on.
    fn run(&self) {
        let _exiting = Exiting(self);
        loop {
            let (seq, config) = {
                let mut state = self.lock();
                loop {
                    if state.stop {
                        return;
                    }
                    if let Some(job) = state.pending.take() {
                        state.busy = true;
                        break job;
                    }
                    state = self.changed.wait(state).unwrap_or_else(|e| e.into_inner());
                }
            };
            let outcome = catch_unwind(AssertUnwindSafe(|| self.validate(seq, config)));
            if outcome.is_err() {
                Python::try_attach(|py| {
                    if let Err(e) = logger(py)
                        .and_then(|l| l.call_method1("error", ("background validation panicked",)))
                    {
                        e.write_unraisable(py, None);
                    }
                });
            }
            self.lock().busy = false;
            self.changed.notify_all();
        }
    }

    /// Waits until nothing is pending or validating, or the worker stopped
    /// or died (test hook). Called with the GIL released.
    fn wait_idle(&self) {
        let mut state = self.lock();
        while state.running && !state.stop && (state.pending.is_some() || state.busy) {
            state = self.changed.wait(state).unwrap_or_else(|e| e.into_inner());
        }
    }

    /// Waits until the worker thread exited, unless called from it (a
    /// handler that closes the evaluator). Called with the GIL released.
    fn wait_exited(&self) {
        let mut state = self.lock();
        if state.worker_id == Some(std::thread::current().id()) {
            return;
        }
        while state.running {
            state = self.changed.wait(state).unwrap_or_else(|e| e.into_inner());
        }
    }

    /// Validates one update and reports its errors if it is still current.
    fn validate(&self, seq: u64, config: String) {
        let result = ::flagd_evaluator::validate_config(&config);
        drop(config);
        if result.valid || self.lock().stop {
            return;
        }
        // The GIL is taken without holding the lock, and the check is
        // repeated under it: close() sets stop with the GIL held.
        Python::try_attach(|py| {
            let current = {
                let state = self.lock();
                !state.stop && state.latest == seq
            };
            if current {
                self.report(py, &result.errors);
            }
        });
    }

    /// Calls the handler (or logs) with the errors; a handler that raises is
    /// logged, never propagated. Nothing is reported once the evaluator (the
    /// holder's owner) is gone.
    fn report(&self, py: Python<'_>, errors: &[::flagd_evaluator::ValidationError]) {
        let Some(holder) = self.holder.bind(py).upgrade() else {
            self.lock().stop = true;
            return;
        };
        let Ok(holder) = holder.cast_into::<HandlerHolder>() else {
            return;
        };
        let outcome = (|| -> PyResult<()> {
            let list = PyList::empty(py);
            for error in errors {
                let item = PyDict::new(py);
                item.set_item("path", &error.path)?;
                item.set_item("message", &error.message)?;
                list.append(item)?;
            }
            match &holder.get().handler {
                Some(handler) => {
                    handler.call1(py, (list,))?;
                }
                None => {
                    let text = errors
                        .iter()
                        .map(|e| format!("{}: {}", e.path, e.message))
                        .collect::<Vec<_>>()
                        .join("; ");
                    logger(py)?.call_method1(
                        "warning",
                        (
                            "flag configuration is invalid (loaded in permissive mode): %s",
                            text,
                        ),
                    )?;
                }
            }
            Ok(())
        })();
        if let Err(error) = outcome {
            let logged = logger(py).and_then(|logger| {
                let kwargs = PyDict::new(py);
                kwargs.set_item("exc_info", error.value(py))?;
                logger.call_method(
                    "error",
                    ("on_validation_warnings handler failed",),
                    Some(&kwargs),
                )
            });
            if let Err(e) = logged {
                e.write_unraisable(py, None);
            }
        }
    }
}

/// The hash of a configuration's bytes: an identical update is not
/// validated (or reported) again.
fn config_hash(config: &str) -> u64 {
    let mut hasher = DefaultHasher::new();
    config.as_bytes().hash(&mut hasher);
    hasher.finish()
}

/// Background schema validation of Permissive mode (#341): one worker
/// thread, started on the first update, and one latest-wins pending slot.
struct Validator {
    shared: Arc<ValidatorShared>,
    worker: Option<JoinHandle<()>>,
    /// The hash of the latest submitted configuration.
    last_hash: Option<u64>,
    /// The process that owns the worker: after a fork the child has no
    /// worker thread, and the lock may have been held at the fork.
    pid: u32,
}

impl Validator {
    fn new(holder: Py<PyWeakrefReference>) -> Self {
        Validator {
            shared: Arc::new(ValidatorShared::new(holder)),
            worker: None,
            last_hash: None,
            pid: std::process::id(),
        }
    }

    /// Whether this is a forked child of the process that set the validator up.
    fn forked(&self) -> bool {
        self.pid != std::process::id()
    }

    /// In a forked child, discards the parent's worker (never joined: the
    /// thread does not exist here) and its state (never locked: the lock may
    /// have been held at the fork), and starts afresh.
    fn after_fork(&mut self, py: Python<'_>) {
        if !self.forked() {
            return;
        }
        self.pid = std::process::id();
        std::mem::forget(self.worker.take());
        self.last_hash = None;
        self.shared = Arc::new(ValidatorShared::new(self.shared.holder.clone_ref(py)));
    }

    /// Queues the configuration of a successful update, replacing a pending
    /// one; a validation in flight becomes stale. An update identical to the
    /// latest one is skipped: a pending or running validation of the same
    /// bytes still reports.
    fn submit(&mut self, py: Python<'_>, config: &str) {
        self.after_fork(py);
        let hash = config_hash(config);
        if self.last_hash == Some(hash) {
            return;
        }
        {
            let mut state = self.shared.lock();
            if state.stop {
                return;
            }
            state.latest += 1;
            state.pending = Some((state.latest, config.to_owned()));
            if self.worker.as_ref().is_none_or(JoinHandle::is_finished) {
                // None yet, or it died (busy may be left set): start one.
                state.busy = false;
                let shared = Arc::clone(&self.shared);
                // A thread that cannot start leaves the update unvalidated.
                self.worker = std::thread::Builder::new()
                    .name("flagd-validator".into())
                    .spawn(move || shared.run())
                    .ok();
                state.running = self.worker.is_some();
                state.worker_id = self.worker.as_ref().map(|w| w.thread().id());
            }
            // Remembered only once a worker will validate it: after a failed
            // spawn, the same configuration sent again tries again.
            if self.worker.is_some() {
                self.last_hash = Some(hash);
            } else {
                state.pending = None;
                self.last_hash = None;
            }
        }
        self.shared.changed.notify_all();
    }

    /// Drops the pending update and tells the worker to exit.
    fn signal_stop(&self) {
        {
            let mut state = self.shared.lock();
            state.stop = true;
            state.pending = None;
        }
        self.shared.changed.notify_all();
    }

    /// Tells the worker to exit; the shared state to wait on for it.
    fn begin_stop(&mut self, py: Python<'_>) -> Arc<ValidatorShared> {
        self.after_fork(py);
        self.signal_stop();
        // The handle is not joined: every closer waits for `running`.
        self.worker = None;
        Arc::clone(&self.shared)
    }
}

impl Drop for Validator {
    /// Joining here could deadlock (drop runs with the GIL held and the
    /// worker may be waiting for it), so the worker is only told to exit; it
    /// holds its own reference to the shared state. In a forked child the
    /// parent's worker and state are left alone.
    fn drop(&mut self) {
        if self.forked() {
            std::mem::forget(self.worker.take());
            return;
        }
        self.signal_stop();
    }
}

/// FlagEvaluator - Stateful feature flag evaluator with host-side optimizations
///
/// This class maintains an internal state of feature flag configurations
/// and provides methods to evaluate flags against context data.
///
/// After `update_state()`, the evaluator caches:
/// - Pre-evaluated results for static/disabled flags (returned without calling Rust)
/// - Required context keys per flag (for filtered context serialization)
/// - Flag indices (for index-based evaluation that avoids flag key serialization)
///
/// Example:
///     >>> evaluator = FlagEvaluator()
///     >>> evaluator.update_state('{"flags": {"myFlag": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "on"}}}')
///     >>> details = evaluator.evaluate_boolean("myFlag", {}, False)
///     >>> print(details["value"], details["reason"])
///     True STATIC
#[pyclass]
struct FlagEvaluator {
    /// Wrap the Rust FlagEvaluator directly
    inner: ::flagd_evaluator::FlagEvaluator,

    /// Cache of pre-evaluated results for static/disabled flags.
    /// These flags always return the same result regardless of context,
    /// so we skip the Rust evaluation call entirely.
    pre_evaluated_cache: HashMap<String, EvaluationResult>,

    /// Per-flag required context keys for host-side filtering.
    /// When present, only serialize these keys (plus $flagd enrichment and targetingKey)
    /// instead of the full context dict.
    /// Flags whose rules read the same keys share one set (the core shares
    /// their lists).
    required_context_keys: HashMap<String, Arc<HashSet<String>>>,

    /// Flag key to numeric index mapping for evaluate_by_index_bin.
    /// Allows using O(1) Vec lookup on the Rust side instead of HashMap lookup.
    flag_indices: HashMap<String, u32>,

    /// Flag-set level metadata from the top-level "metadata" key in the config.
    flag_set_metadata: HashMap<String, serde_json::Value>,

    /// Set by close(): every later call raises RuntimeError.
    closed: bool,
    /// The background validator; Permissive mode only.
    validator: Option<Validator>,
    /// The validator's handler, held here (the worker holds it weakly).
    handler_holder: Option<Py<HandlerHolder>>,
    /// Batches redone per flag because the context was rejected (a test hook).
    batch_fallbacks: AtomicU64,
}

/// Work prepared (while holding the GIL) for a single flag evaluation.
enum PreparedEvaluation {
    /// Result is already known (pre-evaluated static/disabled flag).
    Done(EvaluationResult),
    /// The converted context: only the flag's required keys when they are
    /// known, the full context otherwise. The core filters, measures and
    /// enriches it.
    Context(Value),
}

/// The ERROR/INVALID_CONTEXT result for a context that cannot be converted to JSON.
fn invalid_context_result(message: String) -> EvaluationResult {
    EvaluationResult::error(
        ErrorCode::InvalidContext,
        format!("Context cannot be converted to JSON: {}", message),
    )
}

fn invalid_context(message: String) -> PreparedEvaluation {
    PreparedEvaluation::Done(invalid_context_result(message))
}

/// A failure to read the context dict (a key's `__hash__` or `__eq__`
/// raising) is a context that cannot be converted.
fn conversion_error(error: PyErr) -> Box<EvaluationResult> {
    Box::new(invalid_context_result(error.to_string()))
}

/// A context value converted to JSON under the context rule both Python
/// evaluators apply, or the reason it breaks the rule (INVALID_CONTEXT):
///
/// - containers are `dict`, `list` and `tuple` (and their subclasses) only;
///   dict keys are `str`;
/// - scalars are `None`, `bool`, `str` (encodable as UTF-8), `int` in the
///   range `[-2^63, 2^64)` and finite `float`s;
/// - containers nest at most `MAX_JSON_DEPTH` deep, counting the context
///   itself as depth 1 (a value directly in it is at depth 2), as the core's
///   `ContextSize` counts.
///
/// One walk validates and converts. pythonize is not used here: it descends
/// any mapping or sequence without a depth limit (a cycle overflows the stack)
/// and turns NaN into null.
fn context_to_json(value: &Bound<'_, PyAny>, depth: usize) -> Result<Value, String> {
    use pyo3::types::{PyBool, PyFloat, PyInt, PyString};
    const MAX_DEPTH: usize = ::flagd_evaluator::limits::MAX_JSON_DEPTH;
    if value.is_none() {
        return Ok(Value::Null);
    }
    if let Ok(b) = value.cast::<PyBool>() {
        return Ok(Value::Bool(b.is_true()));
    }
    if let Ok(s) = value.cast::<PyString>() {
        return s
            .to_str()
            .map(|s| Value::String(s.to_owned()))
            .map_err(|_| "a string that is not valid UTF-8".to_string());
    }
    if value.is_instance_of::<PyInt>() {
        if let Ok(i) = value.extract::<i64>() {
            return Ok(Value::Number(i.into()));
        }
        return value
            .extract::<u64>()
            .map(|u| Value::Number(u.into()))
            .map_err(|_| "an integer outside [-2^63, 2^64)".to_string());
    }
    if let Ok(f) = value.cast::<PyFloat>() {
        return serde_json::Number::from_f64(f.value())
            .map(Value::Number)
            .ok_or_else(|| "a float that is not finite (NaN or Infinity)".to_string());
    }
    let container = value.is_instance_of::<PyDict>()
        || value.is_instance_of::<PyList>()
        || value.is_instance_of::<PyTuple>();
    if !container {
        let type_name = value
            .get_type()
            .name()
            .map(|n| n.to_string())
            .unwrap_or_else(|_| "?".to_string());
        return Err(format!("unsupported type {}", type_name));
    }
    if depth > MAX_DEPTH {
        return Err(format!(
            "nesting deeper than {} levels (or a cycle)",
            MAX_DEPTH
        ));
    }
    if let Ok(dict) = value.cast::<PyDict>() {
        return dict_to_json(dict, depth + 1, None).map(Value::Object);
    }
    let items: Vec<Bound<'_, PyAny>> = match value.cast::<PyList>() {
        Ok(list) => list.iter().collect(),
        Err(_) => value
            .cast::<PyTuple>()
            .map_err(|e| e.to_string())?
            .iter()
            .collect(),
    };
    items
        .iter()
        .map(|item| context_to_json(item, depth + 1))
        .collect::<Result<Vec<_>, _>>()
        .map(Value::Array)
}

/// The entries of a dict whose values are at `depth`, under the context rule
/// of [`context_to_json`]; the key `skip` is left out.
fn dict_to_json(
    dict: &Bound<'_, PyDict>,
    depth: usize,
    skip: Option<&str>,
) -> Result<Map<String, Value>, String> {
    let mut map = Map::new();
    for (key, item) in dict.iter() {
        let key = key
            .cast::<pyo3::types::PyString>()
            .map_err(|_| "a dict key that is not a str".to_string())?
            .to_str()
            .map_err(|_| "a string that is not valid UTF-8".to_string())?
            .to_owned();
        if skip == Some(key.as_str()) {
            continue;
        }
        let value = context_to_json(&item, depth)?;
        map.insert(key, value);
    }
    Ok(map)
}

/// Pairs each flag key of a batch with its result.
fn batched_pairs(
    batch: &[(&String, u32)],
    evaluated: Vec<EvaluationResult>,
) -> Vec<(String, EvaluationResult)> {
    batch
        .iter()
        .zip(evaluated)
        .map(|((key, _), result)| ((*key).clone(), result))
        .collect()
}

/// The fewest required keys for which the context dict is ever walked
/// instead of the keys (#343): under it, the key walk costs well under a
/// microsecond.
const MIN_WALK_PLAN: usize = 32;

/// Walk the context dict when it has at most 1/CONTEXT_WALK_FACTOR of the
/// required keys (#343): each context key costs a snapshot entry, a str
/// extraction and a set lookup where each required key costs a Python
/// string and a dict lookup.
const CONTEXT_WALK_FACTOR: usize = 2;

impl FlagEvaluator {
    /// Converts only the required keys of the Python dict, so the cost is
    /// independent of the total context size. The core measures the context
    /// against the limits and adds `$flagd`, as for any native caller.
    /// `Err` holds the ERROR/INVALID_CONTEXT result for a value that cannot
    /// be converted to JSON (see `prepare`).
    fn build_filtered_context(
        context: &Bound<'_, PyDict>,
        required_keys: &HashSet<String>,
    ) -> Result<Value, Box<EvaluationResult>> {
        // The evaluator's own $flagd (a user key like `$flagdUser` is read).
        fn is_flagd(key: &str) -> bool {
            key == "$flagd" || key.starts_with("$flagd.")
        }
        let convert = |val: &Bound<'_, PyAny>| {
            context_to_json(val, 2).map_err(|e| Box::new(invalid_context_result(e)))
        };
        let mut filtered = Map::new();
        let walk_context = required_keys.len() >= MIN_WALK_PLAN
            && context.len() * CONTEXT_WALK_FACTOR <= required_keys.len();
        if walk_context {
            // Walk the context instead of the keys (#343): a rule may read
            // thousands of keys of a context that has two. The map is sorted,
            // so the result is the same. `items()` is a snapshot (a new
            // list), so converting a value cannot change what is walked; it
            // and the lookup below both bypass a subclass's overrides, so
            // they agree on the keys. A key that is not a str is not one the
            // rule reads.
            for item in context.items().iter() {
                let (key, val): (Bound<'_, PyAny>, Bound<'_, PyAny>) =
                    item.extract().map_err(conversion_error)?;
                let Ok(key) = key.extract::<&str>() else {
                    continue;
                };
                if !is_flagd(key) && required_keys.contains(key) {
                    filtered.insert(key.to_owned(), convert(&val)?);
                }
            }
        } else {
            for key in required_keys {
                if is_flagd(key) {
                    continue;
                }
                if let Some(val) = context.get_item(key.as_str()).map_err(conversion_error)? {
                    filtered.insert(key.clone(), convert(&val)?);
                }
            }
        }
        Ok(Value::Object(filtered))
    }

    /// Prepares an evaluation: checks the pre-evaluated cache first, then converts
    /// only the required context keys when they are known, falling back to a full
    /// context conversion otherwise. Requires the GIL (reads the Python dict).
    ///
    /// A context that cannot be converted to JSON (cycles, unsupported types)
    /// is an ERROR/INVALID_CONTEXT result, not an exception.
    fn prepare(&self, flag_key: &str, context: &Bound<'_, PyDict>) -> PyResult<PreparedEvaluation> {
        if self.closed {
            return Err(closed_error());
        }
        // Fast path: return cached result for static/disabled flags
        // without touching the context at all.
        if let Some(cached) = self.pre_evaluated_cache.get(flag_key) {
            return Ok(PreparedEvaluation::Done(cached.clone()));
        }

        // Filtered path: only convert the context keys the targeting rule references
        if let Some(required_keys) = self.required_context_keys.get(flag_key) {
            return Ok(match Self::build_filtered_context(context, required_keys) {
                Ok(context) => PreparedEvaluation::Context(context),
                Err(result) => PreparedEvaluation::Done(*result),
            });
        }

        // Full path (no optimization data available for this flag)
        // A caller's $flagd is left out: the core replaces it anyway.
        Ok(match dict_to_json(context, 2, Some("$flagd")) {
            Ok(context) => PreparedEvaluation::Context(Value::Object(context)),
            Err(e) => invalid_context(e),
        })
    }

    /// Evaluates with the typed coercion rule and returns the details dict.
    fn evaluate_typed(
        &self,
        py: Python<'_>,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        expected: ExpectedType,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        let result = coerce(self.evaluate_optimized(flag_key, context)?, expected);
        details(py, result, default_value)
    }

    /// Runs the Rust evaluation for a prepared evaluation. Does not touch Python objects.
    fn run(&self, flag_key: &str, prepared: PreparedEvaluation) -> EvaluationResult {
        match prepared {
            PreparedEvaluation::Done(result) => result,
            PreparedEvaluation::Context(context) => self.inner.evaluate_flag(flag_key, &context),
        }
    }

    /// Evaluates a flag using the optimized path: pre-evaluated cache, filtered context,
    /// and index-based evaluation when possible. Falls back to full evaluation otherwise.
    fn evaluate_optimized(
        &self,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
    ) -> PyResult<EvaluationResult> {
        let prepared = self.prepare(flag_key, context)?;
        Ok(report_fallback_as_default(self.run(flag_key, prepared)))
    }

    /// Evaluates every flag of the current configuration against one
    /// context (see `evaluate_all`), results sorted by flag key.
    ///
    /// Static and disabled flags come from the host cache. The others are
    /// evaluated with the core's batch export: the context is converted
    /// and parsed once, in full. A full context can fail where every
    /// filtered one succeeds (a bad value under a key no rule reads), and
    /// the public batch API reports no status word, so a context error in
    /// any item (or a context that cannot be converted) sends the whole
    /// batch through the per-flag path instead, as `evaluate` does.
    fn evaluate_all_results(
        &self,
        context: &Bound<'_, PyDict>,
    ) -> PyResult<Vec<(String, EvaluationResult)>> {
        if self.closed {
            return Err(closed_error());
        }
        let mut batch: Vec<(&String, u32)> = self
            .flag_indices
            .iter()
            .filter(|(key, _)| !self.pre_evaluated_cache.contains_key(*key))
            .map(|(key, index)| (key, *index))
            .collect();
        batch.sort_by_key(|(_, index)| *index);

        let mut results: Vec<(String, EvaluationResult)> = self
            .pre_evaluated_cache
            .iter()
            .map(|(key, result)| (key.clone(), result.clone()))
            .collect();

        let batched = if batch.is_empty() {
            Some(Vec::new())
        } else {
            self.run_batch(&batch, context)
        };
        match batched {
            Some(evaluated) => results.extend(batched_pairs(&batch, evaluated)),
            None => {
                self.batch_fallbacks.fetch_add(1, Ordering::Relaxed);
                for (key, _) in &batch {
                    results.push(((*key).clone(), self.evaluate_optimized(key, context)?));
                }
            }
        }
        results.sort_by(|a, b| a.0.cmp(&b.0));
        Ok(results)
    }

    /// The batch export for `batch` against the full context; `None` when
    /// the batch must be evaluated per flag instead.
    fn run_batch(
        &self,
        batch: &[(&String, u32)],
        context: &Bound<'_, PyDict>,
    ) -> Option<Vec<EvaluationResult>> {
        let context = dict_to_json(context, 2, Some("$flagd")).ok()?;
        let text = serde_json::to_string(&Value::Object(context)).ok()?;
        let indices: Vec<u32> = batch.iter().map(|(_, index)| *index).collect();
        let timestamp = ::flagd_evaluator::get_current_time() as i64;
        let outputs = self
            .inner
            .evaluate_by_index_batch_bin(&indices, &text, timestamp);
        let table = self.inner.variant_table();
        let mut evaluated = Vec::with_capacity(outputs.len());
        for (output, (_, index)) in outputs.iter().zip(batch) {
            let result = table.get(*index as usize).and_then(|entry| {
                ::flagd_evaluator::binary_result::decode(
                    output.code,
                    output.message.as_deref(),
                    entry,
                )
            })?;
            evaluated.push(result);
        }
        // The public batch API drops the status word. A rejected context (one
        // the module cannot read or parse) gives EVERY item the same error,
        // since every item has a flag; a rule's own error (also reported as
        // PARSE_ERROR) reaches only its flag. So redo the batch per flag only
        // when all items are one and the same context error. The test can say
        // "rejected" for a batch of identical rule errors: that costs speed,
        // never correctness, as the redo gives the per-flag results.
        let same_error = outputs
            .windows(2)
            .all(|w| w[0].code == w[1].code && w[0].message == w[1].message);
        if same_error
            && !evaluated.is_empty()
            && matches!(
                evaluated[0].error_code,
                Some(ErrorCode::InvalidContext) | Some(ErrorCode::ParseError)
            )
        {
            return None;
        }
        let evaluated = evaluated
            .into_iter()
            .map(report_fallback_as_default)
            .collect();
        Some(evaluated)
    }

    /// Updates the host-side caches from an `UpdateStateResponse`.
    /// Takes the response's caches: all of them, or after an incremental
    /// update (#330) only those of the flags it loaded or removed.
    fn update_caches_from_response(
        &mut self,
        response: &mut ::flagd_evaluator::UpdateStateResponse,
        delta: Option<&::flagd_evaluator::StateDelta>,
    ) {
        let pre_evaluated = response.pre_evaluated.take().unwrap_or_default();
        // One set per list the core shares, not one per flag. The memo holds
        // each list's Arc, so its address stays its own while the memo lives.
        #[allow(clippy::type_complexity)]
        let mut sets: HashMap<*const [String], (Arc<[String]>, Arc<HashSet<String>>)> =
            HashMap::new();
        let required: Vec<(String, Arc<HashSet<String>>)> = response
            .required_context_keys
            .take()
            .unwrap_or_default()
            .into_iter()
            .map(|(k, v)| {
                let (_, set) = sets
                    .entry(Arc::as_ptr(&v))
                    .or_insert_with(|| (Arc::clone(&v), Arc::new(v.iter().cloned().collect())));
                (k, Arc::clone(set))
            })
            .collect();
        drop(sets);
        let required = required.into_iter();
        let Some(delta) = delta else {
            self.pre_evaluated_cache = pre_evaluated;
            self.required_context_keys = required.collect();
            self.flag_indices = response.flag_indices.take().unwrap_or_default();
            return;
        };
        for key in delta.loaded.iter().chain(&delta.removed) {
            self.pre_evaluated_cache.remove(key);
            self.required_context_keys.remove(key);
        }
        self.pre_evaluated_cache.extend(pre_evaluated);
        self.required_context_keys.extend(required);
        if delta.keys_changed {
            self.flag_indices = response.flag_indices.take().unwrap_or_default();
        }
    }
}

#[pymethods]
impl FlagEvaluator {
    /// Create a new FlagEvaluator instance
    ///
    /// Args:
    ///     permissive (bool, optional): An alias for validation_mode="permissive".
    ///     validation_mode (str, optional): "strict" (the default) validates
    ///         against the flagd schema and rejects invalid configurations;
    ///         "permissive" loads without the schema and validates in the
    ///         background, reporting errors to on_validation_warnings; "off"
    ///         does not validate against the schema.
    ///     on_validation_warnings (callable, optional): Called (Permissive
    ///         only, from a background thread) with a list of
    ///         {"path", "message"} dicts when the latest successful update
    ///         failed the schema. Defaults to a warning on the
    ///         "flagd_evaluator" logger.
    ///
    /// Raises:
    ///     ValueError: An unknown mode, or permissive=True with another mode
    ///     TypeError: on_validation_warnings is not callable
    #[new]
    #[pyo3(signature = (permissive=false, *, validation_mode=None, on_validation_warnings=None))]
    fn new(
        py: Python<'_>,
        permissive: bool,
        validation_mode: Option<&str>,
        on_validation_warnings: Option<Bound<'_, PyAny>>,
    ) -> PyResult<Self> {
        let value_error =
            |message: String| PyErr::new::<pyo3::exceptions::PyValueError, _>(message);
        let mode = match validation_mode {
            None if permissive => ValidationMode::Permissive,
            None | Some("strict") => ValidationMode::Strict,
            Some("permissive") => ValidationMode::Permissive,
            Some("off") => ValidationMode::Off,
            Some(other) => {
                return Err(value_error(format!(
                    "validation_mode must be \"strict\", \"permissive\" or \"off\", not {:?}",
                    other
                )))
            }
        };
        if permissive && mode != ValidationMode::Permissive {
            return Err(value_error(format!(
                "permissive=True conflicts with validation_mode={:?}",
                validation_mode.unwrap_or_default()
            )));
        }
        if let Some(handler) = &on_validation_warnings {
            if !handler.is_callable() {
                return Err(PyErr::new::<pyo3::exceptions::PyTypeError, _>(
                    "on_validation_warnings must be callable",
                ));
            }
        }
        let (validator, handler_holder) = if mode == ValidationMode::Permissive {
            let holder = Bound::new(
                py,
                HandlerHolder {
                    handler: on_validation_warnings.map(Bound::unbind),
                },
            )?;
            let weak = PyWeakrefReference::new(&holder)?.unbind();
            (Some(Validator::new(weak)), Some(holder.unbind()))
        } else {
            (None, None)
        };

        Ok(FlagEvaluator {
            inner: ::flagd_evaluator::FlagEvaluator::new(mode),
            pre_evaluated_cache: HashMap::new(),
            required_context_keys: HashMap::new(),
            flag_indices: HashMap::new(),
            flag_set_metadata: HashMap::new(),
            closed: false,
            validator,
            handler_holder,
            batch_fallbacks: AtomicU64::new(0),
        })
    }

    /// Update the flag configuration state.
    ///
    /// Accepts a JSON or YAML string. Format is auto-detected: strings starting
    /// with `{` are treated as JSON, everything else as YAML.
    ///
    /// Args:
    ///     config (str): Flag configuration in JSON or YAML format
    ///
    /// Returns:
    ///     dict: `success`, `error` (None on success) and `changedFlags` (a
    ///           list, empty when the configuration is rejected). An invalid
    ///           configuration does not raise: `success` is False and `error`
    ///           holds the message; the current configuration, host caches and
    ///           flag-set metadata keep serving. This includes YAML that does
    ///           not parse.
    ///
    /// Raises:
    ///     RuntimeError: After close()
    fn update_state(
        &mut self,
        py: Python,
        config: &Bound<'_, pyo3::types::PyString>,
    ) -> PyResult<Py<PyAny>> {
        if self.closed {
            return Err(closed_error());
        }
        let rejected = |error: String| -> PyResult<Py<PyAny>> {
            let result = PyDict::new(py);
            result.set_item("success", false)?;
            result.set_item("error", format!("Failed to update state: {}", error))?;
            result.set_item("changedFlags", Vec::<String>::new())?;
            Ok(result.into_any().unbind())
        };
        // A str that is not valid UTF-8 (lone surrogates) is bad data, not misuse.
        let config = match config.to_str() {
            Ok(config) => config,
            Err(e) => return rejected(e.to_string()),
        };
        // Auto-detect format: JSON starts with '{', everything else is treated as YAML.
        // With an incremental load, the response holds the caches of the
        // flags it loaded only (#330).
        let (mut response, delta) = self.inner.update_state_delta(config);
        // YAML that does not parse is a rejected update; the core kept its
        // state, and so do we. The error keeps the text it always had.
        if let Some(error) = response.error.as_mut() {
            if error.starts_with("Failed to parse YAML") {
                *error = format!("Failed to update state: {}", error);
            }
        }

        // Only a successful update replaces the host caches and the flag-set
        // metadata: after a rejected one the core keeps its state, and so do we.
        if response.success {
            if let Some(pre_evaluated) = response.pre_evaluated.take() {
                response.pre_evaluated = Some(
                    pre_evaluated
                        .into_iter()
                        .map(|(key, result)| (key, report_fallback_as_default(result)))
                        .collect(),
                );
            }
            self.update_caches_from_response(&mut response, delta.as_ref());
            // The flag-set metadata without `$`-prefixed keys.
            self.flag_set_metadata = response
                .flag_set_metadata
                .take()
                .unwrap_or_default()
                .into_iter()
                .filter(|(key, _)| !key.starts_with('$'))
                .collect();
            // Permissive: validate in the background, as given (#341).
            if let Some(validator) = self.validator.as_mut() {
                validator.submit(py, config);
            }
        }

        // The public result: success, error and changedFlags.
        let result = PyDict::new(py);
        result.set_item("success", response.success)?;
        result.set_item("error", response.error)?;
        let changed = if response.success {
            response.changed_flags.unwrap_or_default()
        } else {
            Vec::new()
        };
        result.set_item("changedFlags", changed)?;
        Ok(result.into_any().unbind())
    }

    /// Evaluate a feature flag
    ///
    /// Uses host-side optimizations when available:
    /// 1. Returns cached result for static/disabled flags (no Rust call)
    /// 2. Filters context to only required keys when possible
    /// 3. Uses index-based evaluation when both index and required keys are known
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///
    /// Returns:
    ///     dict: Evaluation result with value, variant, reason, and metadata
    fn evaluate(
        &self,
        py: Python,
        flag_key: String,
        context: &Bound<'_, PyDict>,
    ) -> PyResult<Py<PyAny>> {
        let result = self.evaluate_optimized(&flag_key, context)?;

        // Convert result to Python dict
        pythonize::pythonize(py, &result)
            .map(|bound| bound.unbind())
            .map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert result: {}",
                    e
                ))
            })
    }

    /// Evaluate every flag of the current configuration against one context
    /// (OFREP bulk, ResolveAll).
    ///
    /// Each result is the one `evaluate` gives for that flag and context,
    /// disabled flags included (reason DISABLED). Static and disabled flags
    /// are answered from the host cache; the others are evaluated with one
    /// call into the core, the context converted and parsed once. Falls back
    /// to per-flag evaluation (filtered contexts) when the full context
    /// cannot be used as a whole.
    ///
    /// Args:
    ///     context (dict): Evaluation context
    ///
    /// Returns:
    ///     dict: The result dict of every flag, by flag key; empty before the
    ///           first successful update_state(). The dicts are the caller's.
    ///
    /// Raises:
    ///     RuntimeError: After close()
    fn evaluate_all(&self, py: Python, context: &Bound<'_, PyDict>) -> PyResult<Py<PyAny>> {
        let results = self.evaluate_all_results(context)?;
        let out = PyDict::new(py);
        for (key, result) in &results {
            let item = pythonize::pythonize(py, result).map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert result: {}",
                    e
                ))
            })?;
            out.set_item(key, item)?;
        }
        Ok(out.into_any().unbind())
    }

    /// Evaluate a boolean flag.
    ///
    /// Args:
    ///     flag_key (str): The flag key to evaluate
    ///     context (dict): Evaluation context
    ///     default_value (bool): The value on an error or when there is no
    ///         value; returned as given (the same object, not converted)
    ///
    /// Returns:
    ///     dict: The details: `value`, `variant`, `reason`, `errorCode`,
    ///           `errorMessage` and `flagMetadata`. A value of another type is
    ///           an ERROR/TYPE_MISMATCH result with `default_value` as value.
    fn evaluate_boolean(
        &self,
        py: Python,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        self.evaluate_typed(py, flag_key, context, ExpectedType::Boolean, default_value)
    }

    /// Evaluate a string flag; returns the details (see evaluate_boolean).
    /// A number is not converted to a string.
    fn evaluate_string(
        &self,
        py: Python,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        self.evaluate_typed(py, flag_key, context, ExpectedType::String, default_value)
    }

    /// Evaluate an integer flag; returns the details (see evaluate_boolean).
    /// A number with an integral value in the i64 range is accepted (2.0 is
    /// 2); 1.5, out-of-range values and booleans are TYPE_MISMATCH.
    fn evaluate_integer(
        &self,
        py: Python,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        self.evaluate_typed(py, flag_key, context, ExpectedType::Integer, default_value)
    }

    /// Evaluate a float flag; returns the details (see evaluate_boolean).
    /// Any number is accepted and returned as a float.
    fn evaluate_float(
        &self,
        py: Python,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        self.evaluate_typed(py, flag_key, context, ExpectedType::Float, default_value)
    }

    /// Evaluate an object flag; returns the details (see evaluate_boolean).
    /// Only a JSON object is accepted; arrays and primitives are TYPE_MISMATCH.
    fn evaluate_object(
        &self,
        py: Python,
        flag_key: &str,
        context: &Bound<'_, PyDict>,
        default_value: Py<PyAny>,
    ) -> PyResult<Py<PyAny>> {
        self.evaluate_typed(py, flag_key, context, ExpectedType::Object, default_value)
    }

    /// Release the configuration, the host-side caches and the flag-set
    /// metadata. Afterwards every evaluation, update_state() and
    /// get_flag_set_metadata() raise RuntimeError. Closing again does nothing more
    /// than wait, like the first close(), until the background worker has exited.
    /// A pending background validation is dropped and one in flight is
    /// waited for (by every close() call); no warnings are reported after
    /// close.
    fn close(slf: &Bound<'_, Self>) -> PyResult<()> {
        let py = slf.py();
        let shared = {
            let mut this = slf.try_borrow_mut()?;
            if !this.closed {
                this.closed = true;
                this.handler_holder = None;
                this.inner = ::flagd_evaluator::FlagEvaluator::new(ValidationMode::Strict);
                this.pre_evaluated_cache = HashMap::new();
                this.required_context_keys = HashMap::new();
                this.flag_indices = HashMap::new();
                this.flag_set_metadata = HashMap::new();
            }
            this.validator.as_mut().map(|v| v.begin_stop(py))
        };
        // Every close() waits for the worker, without a borrow and with the
        // GIL released: it may be waiting for the GIL to report.
        if let Some(shared) = shared {
            py.detach(|| shared.wait_exited());
        }
        Ok(())
    }

    /// The handler is visible to the cycle collector, so a handler that
    /// refers to its evaluator does not keep it alive.
    fn __traverse__(&self, visit: PyVisit<'_>) -> Result<(), PyTraverseError> {
        visit.call(&self.handler_holder)
    }

    fn __clear__(&mut self) {
        self.handler_holder = None;
    }

    /// Waits until the background validation is idle (test hook).
    fn _wait_validation(slf: &Bound<'_, Self>) -> PyResult<()> {
        let py = slf.py();
        let shared = {
            let mut this = slf.try_borrow_mut()?;
            match this.validator.as_mut() {
                Some(validator) => {
                    validator.after_fork(py);
                    Arc::clone(&validator.shared)
                }
                None => return Ok(()),
            }
        };
        py.detach(|| shared.wait_idle());
        Ok(())
    }

    /// How many `evaluate_all` batches were redone per flag (test hook).
    fn _batch_fallbacks(&self) -> u64 {
        self.batch_fallbacks.load(Ordering::Relaxed)
    }

    /// The host-side caches built from the last successful update_state():
    /// `preEvaluated`, `requiredContextKeys` (sorted) and `flagIndices`.
    /// Diagnostics and tests only; not part of the public API.
    fn _host_caches(&self, py: Python) -> PyResult<Py<PyAny>> {
        if self.closed {
            return Err(closed_error());
        }
        let required: HashMap<&String, Vec<&String>> = self
            .required_context_keys
            .iter()
            .map(|(flag, keys)| {
                let mut keys: Vec<&String> = keys.iter().collect();
                keys.sort();
                (flag, keys)
            })
            .collect();
        let caches = serde_json::json!({
            "preEvaluated": self.pre_evaluated_cache,
            "requiredContextKeys": required,
            "flagIndices": self.flag_indices,
        });
        pythonize::pythonize(py, &caches)
            .map(|bound| bound.unbind())
            .map_err(|e| PyErr::new::<pyo3::exceptions::PyValueError, _>(e.to_string()))
    }

    /// Get the flag-set metadata of the current configuration.
    ///
    /// Returns:
    ///     dict: A copy of the flag-set metadata without `$`-prefixed keys: empty
    ///           before the first successful update_state(), and replaced only by
    ///           a successful one.
    fn get_flag_set_metadata(&self, py: Python) -> PyResult<Py<PyAny>> {
        if self.closed {
            return Err(closed_error());
        }
        pythonize::pythonize(py, &self.flag_set_metadata)
            .map(|bound| bound.unbind())
            .map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert metadata: {}",
                    e
                ))
            })
    }
}

/// Evaluate targeting rules (JSON Logic) against context data.
///
/// This is a helper function for the flagd provider to evaluate targeting rules.
/// For general flag evaluation, use the FlagEvaluator class instead.
///
/// Args:
///     targeting (dict): JSON Logic targeting rules
///     context (dict): Evaluation context data
///
/// Returns:
///     dict: Evaluation result with 'success', 'result', and optional 'error' fields
#[pyfunction]
fn evaluate_targeting(
    py: Python,
    targeting: &Bound<'_, PyDict>,
    context: &Bound<'_, PyDict>,
) -> PyResult<Py<PyAny>> {
    use ::flagd_evaluator::operators;

    // Convert Python dicts to JSON values
    let targeting_value: Value = pythonize::depythonize(targeting.as_any()).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!("Failed to parse targeting: {}", e))
    })?;

    let context_value: Value = pythonize::depythonize(context.as_any()).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!("Failed to parse context: {}", e))
    })?;

    // Convert to JSON strings for evaluation
    let targeting_str = serde_json::to_string(&targeting_value).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
            "Failed to serialize targeting: {}",
            e
        ))
    })?;

    let context_str = serde_json::to_string(&context_value).map_err(|e| {
        PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
            "Failed to serialize context: {}",
            e
        ))
    })?;

    // Evaluate using JSON Logic with custom operators
    let logic = operators::create_evaluator();
    let result_dict = PyDict::new(py);

    match logic.evaluate_json(&targeting_str, &context_str) {
        Ok(result) => {
            result_dict.set_item("success", true)?;
            // Convert result back to Python
            let py_result = pythonize::pythonize(py, &result).map_err(|e| {
                PyErr::new::<pyo3::exceptions::PyValueError, _>(format!(
                    "Failed to convert result: {}",
                    e
                ))
            })?;
            result_dict.set_item("result", py_result)?;
        }
        Err(e) => {
            result_dict.set_item("success", false)?;
            result_dict.set_item("result", py.None())?;
            result_dict.set_item("error", format!("{}", e))?;
        }
    }

    Ok(result_dict.into())
}

/// flagd_evaluator - Feature flag evaluation
///
/// This module provides native Python bindings for the flagd-evaluator library,
/// offering high-performance feature flag evaluation.
#[pymodule]
fn flagd_evaluator(m: &Bound<'_, PyModule>) -> PyResult<()> {
    m.add_class::<FlagEvaluator>()?;
    m.add_function(wrap_pyfunction!(evaluate_targeting, m)?)?;
    Ok(())
}

//! Custom operators for JSON Logic evaluation.
//!
//! This module provides custom operators that extend the base JSON Logic
//! functionality, specifically for feature flag evaluation use cases.
//!
//! ## Operator Trait Implementation
//!
//! All custom operators implement the `datalogic_rs::CustomOperator` trait
//! (datalogic-rs 5.x): arguments arrive evaluated, as arena values.
//!
//! ## Available Operators
//!
//! - `FractionalOperator`: Percentage-based bucket assignment for A/B testing
//! - `SemVerOperator`: Semantic version comparison
//! - `StartsWithOperator` / `EndsWithOperator`: string prefix/suffix tests
//! - `ResolveOperator`: a terminal targeting result with a reason and metadata
//!
//! ## Module Organization
//!
//! Each operator is implemented in its own file for easier maintenance:
//! - `cbor.rs`: Deterministic CBOR encoding of fractional bucketing inputs
//! - `common.rs`: `starts_with` / `ends_with`
//! - `fractional.rs`: Fractional/percentage-based bucket assignment
//! - `resolve.rs`: The `resolve` operator
//! - `sem_ver.rs`: Semantic version comparison

pub mod cbor;
mod common;
pub mod fractional;
pub(crate) mod resolve;
mod sem_ver;

pub use common::{EndsWithOperator, StartsWithOperator};
pub use fractional::FractionalOperator;
pub use resolve::ResolveOperator;
pub use sem_ver::{SemVer, SemVerOperator};

use datalogic_rs::Engine;
use serde_json::Value;
use std::sync::OnceLock;

// One engine per process: a compiled `Logic` is tied to the engine that
// compiled it (its projection and custom-operator facts are only trusted
// there), so rules are compiled and evaluated on the same instance.
static ENGINE: OnceLock<Engine> = OnceLock::new();

fn build_engine() -> Engine {
    Engine::builder()
        .add_operator("fractional", FractionalOperator)
        .add_operator("sem_ver", SemVerOperator)
        .add_operator("starts_with", StartsWithOperator)
        .add_operator("ends_with", EndsWithOperator)
        .add_operator("resolve", ResolveOperator)
        .build()
}

/// The process-wide datalogic engine with all flagd operators registered.
pub fn engine() -> &'static Engine {
    ENGINE.get_or_init(build_engine)
}

/// Handle to the shared engine, keeping the datalogic-rs 4.x style
/// `evaluate_json(rule, data)` entry point used by benches and bindings.
#[derive(Clone, Copy)]
pub struct FlagdLogic {
    engine: &'static Engine,
}

impl FlagdLogic {
    /// Compiles `rule` and evaluates it against `data` (both JSON text).
    pub fn evaluate_json(&self, rule: &str, data: &str) -> Result<Value, datalogic_rs::Error> {
        self.engine.eval_as(rule, data)
    }

    /// Compiles a rule on the shared engine.
    pub fn compile(
        &self,
        rule: &Value,
    ) -> Result<std::sync::Arc<datalogic_rs::Logic>, datalogic_rs::Error> {
        self.engine.compile_arc(rule)
    }

    /// The underlying datalogic engine.
    pub fn engine(&self) -> &'static Engine {
        self.engine
    }
}

/// Gets a handle to the global engine (lazily initialized).
pub fn get_evaluator() -> FlagdLogic {
    create_evaluator()
}

/// Returns a handle to the engine with all flagd custom operators registered:
/// - `fractional`: For A/B testing bucket assignment
/// - `sem_ver`: For semantic version comparison
/// - `starts_with` / `ends_with`: string prefix/suffix tests
/// - `resolve`: a terminal targeting result with a reason and metadata
///
/// # Example
///
/// ```rust
/// use flagd_evaluator::operators::create_evaluator;
///
/// let engine = create_evaluator();
/// let v = engine.evaluate_json(r#"{"starts_with": [{"var": "e"}, "a"]}"#, r#"{"e": "abc"}"#).unwrap();
/// assert_eq!(v, serde_json::json!(true));
/// ```
pub fn create_evaluator() -> FlagdLogic {
    FlagdLogic { engine: engine() }
}

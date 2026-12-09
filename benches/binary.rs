//! The binary evaluation path, as the WASM wrappers drive it (#135).
//!
//! Every wrapper evaluates through `evaluate_by_index_bin`: the host filters
//! the context to the flag's required keys, adds `targetingKey` and `$flagd`,
//! serializes it to JSON and passes it with the flag index. This bench feeds
//! [`FlagEvaluator::evaluate_flag_by_index_bin`] exactly those contexts for the
//! unified scenarios (`benchmarks/shared/SPEC.md`) that reach the core:
//!
//! - U2/U3/U6/U7 `targeted-access` (U3/U7 filter to the same context as U2)
//! - U4 `ab-test`
//! - U5 `semver-gate`
//!
//! The `parts` group splits one evaluation into its steps (context parse,
//! rule evaluation) to show where the time goes.

use criterion::{criterion_group, criterion_main, Criterion};
use datalogic_rs::bumpalo::Bump;
use datalogic_rs::DataValue;
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use std::hint::black_box;

const FLAGS_JSON: &str = include_str!("../benchmarks/shared/flags.json");

/// (scenario, flag, context JSON as the hosts send it).
const SCENARIOS: &[(&str, &str, &str)] = &[
    (
        "U2",
        "targeted-access",
        r#"{"role":"admin","tier":"premium","targetingKey":"user-123","$flagd":{"flagKey":"targeted-access","timestamp":1765000000}}"#,
    ),
    (
        "U4",
        "ab-test",
        r#"{"targetingKey":"user-123","$flagd":{"flagKey":"ab-test","timestamp":1765000000}}"#,
    ),
    (
        "U5",
        "semver-gate",
        r#"{"appVersion":"2.4.1","targetingKey":"user-123","$flagd":{"flagKey":"semver-gate","timestamp":1765000000}}"#,
    ),
];

fn load() -> (FlagEvaluator, std::collections::HashMap<String, u32>) {
    let mut e = FlagEvaluator::new(ValidationMode::Strict);
    let resp = e.update_state(FLAGS_JSON).expect("update_state");
    assert!(resp.success);
    let indices = resp.flag_indices.clone().expect("flagIndices");
    (e, indices)
}

fn bench_binary(c: &mut Criterion) {
    let (e, indices) = load();
    let mut group = c.benchmark_group("binary");
    for (id, flag, ctx) in SCENARIOS {
        let index = indices[*flag];
        let r = e.evaluate_flag_by_index_bin(index, ctx);
        assert_eq!(r.message, None, "{id}: {:?}", r.message);
        group.bench_function(*id, |b| {
            b.iter(|| black_box(e.evaluate_flag_by_index_bin(black_box(index), black_box(ctx))))
        });
    }
    group.finish();
}

fn bench_parts(c: &mut Criterion) {
    let (e, _) = load();
    let state = e.get_state().expect("state");
    let mut group = c.benchmark_group("parts");
    for (id, flag, ctx) in SCENARIOS {
        let mut arena = Bump::with_capacity(16 * 1024);
        group.bench_function(format!("{id}/parse"), |b| {
            b.iter(|| {
                arena.reset();
                let v = DataValue::from_str(black_box(ctx), &arena).unwrap();
                black_box(v.as_object().map(|o| o.len()));
            })
        });
        let compiled = state.flags[*flag]
            .compiled_targeting
            .clone()
            .expect("compiled");
        let engine = e.logic();
        group.bench_function(format!("{id}/rule"), |b| {
            let mut arena = Bump::with_capacity(16 * 1024);
            b.iter(|| {
                arena.reset();
                let data = arena.alloc(DataValue::from_str(ctx, &arena).unwrap());
                let parsed = &*data;
                // Parse is included; subtract `parse` to get the rule alone.
                black_box(engine.evaluate(&compiled, parsed, &arena).is_ok());
            })
        });
        group.bench_function(format!("{id}/flag_lookup"), |b| {
            b.iter(|| black_box(state.flags.contains_key(black_box(*flag))))
        });
    }
    group.finish();
}

criterion_group!(benches, bench_binary, bench_parts);
criterion_main!(benches);

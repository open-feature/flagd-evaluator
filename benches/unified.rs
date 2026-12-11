//! Unified cross-language benchmark scenarios (U1-U7, L1, M1).
//!
//! Implements `benchmarks/shared/SPEC.md` for the native Rust core
//! (`flagd_evaluator::FlagEvaluator`, no WASM). There is no published flagd-core
//! library for Rust, so this is the only Rust implementation in the comparison.
//!
//! Design notes:
//! - Every timed op is `evaluator.evaluate_flag(key, ctx.clone())`. `evaluate_flag`
//!   takes the context by value, so the clone of the pre-built context is part of
//!   the op (and of bytes/op). `evaluate_flag_ref` borrows instead; it is not
//!   what this bench measures. Contexts themselves are built once in setup.
//! - U6/U7: `FlagEvaluator` is not shared across threads (the library's global
//!   instance is thread-local / mutex-guarded). As a multi-threaded native host
//!   would, every worker thread builds and loads its own evaluator. Threads are
//!   started with `std::thread::scope`, synchronised on a barrier, then each runs
//!   `iters` evaluations. Reported time per iteration = wall time / iters, i.e.
//!   ns/op per thread; aggregate ops/s = threads * iters / wall time.
//! - bytes/op: a counting global allocator (disabled while timing) measures the
//!   bytes allocated over 10,000 single-threaded ops after warmup.
//! - L1: `update_state` of 1,000 generated flags into a fresh evaluator (evaluator
//!   construction and drop are excluded from timing).
//! - M1: live heap bytes (counting allocator: allocated - freed) retained by an
//!   evaluator after loading 10,000 generated flags, relative to the empty
//!   evaluator. The config string is alive in both measurements, so it is excluded.
//!
//! Non-timed metrics (bytes/op, M1, verified values) are written as JSON to
//! `$UNIFIED_EXTRA_OUT` (default: `target/criterion/unified-extra.json`) and
//! merged with criterion's estimates by `benchmarks/run-rust.sh`.

use criterion::{criterion_group, BatchSize, Criterion};
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use serde_json::{json, Map, Value};
use std::alloc::{GlobalAlloc, Layout, System};
use std::hint::black_box;
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::{Barrier, Mutex};
use std::time::{Duration, Instant};

// ---------------------------------------------------------------------------
// Counting allocator (only counts while COUNTING is set, to keep the timed
// paths - especially the multi-threaded ones - free of shared atomics).
// ---------------------------------------------------------------------------

struct CountingAlloc;

static COUNTING: AtomicBool = AtomicBool::new(false);
static ALLOCATED: AtomicUsize = AtomicUsize::new(0);
static FREED: AtomicUsize = AtomicUsize::new(0);

// SAFETY: every method delegates to `System`; counting has no effect on memory.
unsafe impl GlobalAlloc for CountingAlloc {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        if COUNTING.load(Ordering::Relaxed) {
            ALLOCATED.fetch_add(layout.size(), Ordering::Relaxed);
        }
        // SAFETY: forwards the caller's layout contract unchanged to the system allocator.
        unsafe { System.alloc(layout) }
    }

    unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
        if COUNTING.load(Ordering::Relaxed) {
            ALLOCATED.fetch_add(layout.size(), Ordering::Relaxed);
        }
        // SAFETY: forwards the caller's layout contract unchanged to the system allocator.
        unsafe { System.alloc_zeroed(layout) }
    }

    unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
        if COUNTING.load(Ordering::Relaxed) {
            FREED.fetch_add(layout.size(), Ordering::Relaxed);
        }
        // SAFETY: ptr/layout come from a matching System allocation made above.
        unsafe { System.dealloc(ptr, layout) }
    }

    unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
        if COUNTING.load(Ordering::Relaxed) {
            ALLOCATED.fetch_add(new_size, Ordering::Relaxed);
            FREED.fetch_add(layout.size(), Ordering::Relaxed);
        }
        // SAFETY: ptr/layout come from a matching System allocation made above.
        unsafe { System.realloc(ptr, layout, new_size) }
    }
}

#[global_allocator]
static GLOBAL: CountingAlloc = CountingAlloc;

/// Runs `f` with allocation counting enabled and returns (allocated, freed) bytes.
fn count_allocs<R>(f: impl FnOnce() -> R) -> (R, usize, usize) {
    let a0 = ALLOCATED.load(Ordering::SeqCst);
    let f0 = FREED.load(Ordering::SeqCst);
    COUNTING.store(true, Ordering::SeqCst);
    let r = f();
    COUNTING.store(false, Ordering::SeqCst);
    let a1 = ALLOCATED.load(Ordering::SeqCst);
    let f1 = FREED.load(Ordering::SeqCst);
    (r, a1 - a0, f1 - f0)
}

// ---------------------------------------------------------------------------
// Fixture, contexts, generated configs
// ---------------------------------------------------------------------------

const FLAGS_JSON: &str = include_str!("../benchmarks/shared/flags.json");

fn api_attrs() -> Map<String, Value> {
    let mut m = Map::new();
    m.insert("environment".into(), json!("production"));
    m.insert("service".into(), json!("checkout"));
    m
}

fn ctx_empty() -> Value {
    Value::Object(api_attrs())
}

fn small_map() -> Map<String, Value> {
    let mut m = api_attrs();
    m.insert("targetingKey".into(), json!("user-123"));
    m.insert("tier".into(), json!("premium"));
    m.insert("role".into(), json!("admin"));
    m.insert("region".into(), json!("us-east"));
    m.insert("score".into(), json!(85));
    m
}

fn ctx_small() -> Value {
    Value::Object(small_map())
}

fn ctx_large() -> Value {
    let mut m = small_map();
    for i in 0..100i64 {
        let v = match i % 4 {
            0 => json!(format!("value-{i}")),
            1 => json!(i * 7),
            2 => json!(i % 2 == 0),
            _ => json!(i as f64 * 1.5),
        };
        m.insert(format!("attr_{i}"), v);
    }
    Value::Object(m)
}

fn ctx_semver() -> Value {
    let mut m = small_map();
    m.insert("appVersion".into(), json!("2.4.1"));
    Value::Object(m)
}

/// Generates `flag-<i>` for i in 0..n: even = copy of simple-bool, odd = copy of targeted-access.
fn generate_config(n: usize) -> String {
    let fixture: Value = serde_json::from_str(FLAGS_JSON).expect("flags.json parses");
    let simple = fixture["flags"]["simple-bool"].clone();
    let targeted = fixture["flags"]["targeted-access"].clone();
    let mut flags = Map::new();
    for i in 0..n {
        let f = if i % 2 == 0 { &simple } else { &targeted };
        flags.insert(format!("flag-{i}"), f.clone());
    }
    serde_json::to_string(&json!({ "flags": flags })).unwrap()
}

fn load_evaluator() -> FlagEvaluator {
    let mut e = FlagEvaluator::new(ValidationMode::Strict);
    let resp = e.update_state(FLAGS_JSON).expect("update_state");
    assert!(resp.success, "flags.json failed to load: {:?}", resp.error);
    e
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

struct Scenario {
    id: &'static str,
    flag: &'static str,
    ctx: fn() -> Value,
    threads: usize,
    check: fn(&Value) -> bool,
}

fn is_true(v: &Value) -> bool {
    v == &Value::Bool(true)
}

fn is_ab(v: &Value) -> bool {
    v == "control" || v == "treatment"
}

const SCENARIOS: &[Scenario] = &[
    Scenario {
        id: "U1",
        flag: "simple-bool",
        ctx: ctx_empty,
        threads: 1,
        check: is_true,
    },
    Scenario {
        id: "U2",
        flag: "targeted-access",
        ctx: ctx_small,
        threads: 1,
        check: is_true,
    },
    Scenario {
        id: "U3",
        flag: "targeted-access",
        ctx: ctx_large,
        threads: 1,
        check: is_true,
    },
    Scenario {
        id: "U4",
        flag: "ab-test",
        ctx: ctx_small,
        threads: 1,
        check: is_ab,
    },
    Scenario {
        id: "U5",
        flag: "semver-gate",
        ctx: ctx_semver,
        threads: 1,
        check: is_true,
    },
    Scenario {
        id: "U6",
        flag: "targeted-access",
        ctx: ctx_small,
        threads: 4,
        check: is_true,
    },
    Scenario {
        id: "U7",
        flag: "targeted-access",
        ctx: ctx_large,
        threads: 16,
        check: is_true,
    },
];

/// Extra (non-criterion) metrics collected during the run.
static EXTRA: Mutex<Vec<(String, Value)>> = Mutex::new(Vec::new());

fn record(key: &str, v: Value) {
    EXTRA.lock().unwrap().push((key.to_string(), v));
}

/// Asserts the expected value (fails loudly) and returns it.
fn verify(s: &Scenario, e: &FlagEvaluator, ctx: &Value) -> Value {
    let r = e.evaluate_flag(s.flag, ctx.clone());
    assert!(
        (s.check)(&r.value),
        "{}: {} returned unexpected value {:?} (result: {:?})",
        s.id,
        s.flag,
        r.value,
        r
    );
    let again = e.evaluate_flag(s.flag, ctx.clone());
    assert_eq!(r.value, again.value, "{}: non-deterministic result", s.id);
    r.value
}

fn bytes_per_op(e: &FlagEvaluator, flag: &str, ctx: &Value) -> f64 {
    const N: usize = 10_000;
    for _ in 0..1_000 {
        black_box(e.evaluate_flag(flag, ctx.clone()));
    }
    let (_, alloc, _) = count_allocs(|| {
        for _ in 0..N {
            black_box(e.evaluate_flag(black_box(flag), black_box(ctx.clone())));
        }
    });
    alloc as f64 / N as f64
}

fn bench_scenarios(c: &mut Criterion) {
    let mut group = c.benchmark_group("unified");
    for s in SCENARIOS {
        let evaluator = load_evaluator();
        let ctx = (s.ctx)();
        let value = verify(s, &evaluator, &ctx);
        let bpo = bytes_per_op(&evaluator, s.flag, &ctx);
        record(
            s.id,
            json!({ "threads": s.threads, "bytes_per_op": bpo, "value": value }),
        );

        if s.threads == 1 {
            group.bench_function(s.id, |b| {
                b.iter(|| evaluator.evaluate_flag(black_box(s.flag), black_box(ctx.clone())))
            });
        } else {
            let threads = s.threads;
            group.bench_function(s.id, |b| {
                b.iter_custom(|iters| run_threaded(threads, s, iters))
            });
        }
    }

    // L1: load 1,000 generated flags into a fresh evaluator.
    let config_1k = generate_config(1_000);
    {
        let mut e = FlagEvaluator::new(ValidationMode::Strict);
        let resp = e.update_state(&config_1k).unwrap();
        assert!(resp.success, "L1 config failed: {:?}", resp.error);
        assert!(is_true(&e.evaluate_flag("flag-0", ctx_empty()).value));
        assert!(is_true(&e.evaluate_flag("flag-1", ctx_small()).value));
    }
    group.bench_function("L1", |b| {
        b.iter_batched(
            || FlagEvaluator::new(ValidationMode::Strict),
            |mut e| {
                e.update_state(black_box(&config_1k)).unwrap();
                e
            },
            BatchSize::PerIteration,
        )
    });
    group.finish();
}

/// U6/U7: one evaluator per thread, aggregate throughput.
fn run_threaded(threads: usize, s: &Scenario, iters: u64) -> Duration {
    let barrier = Barrier::new(threads + 1);
    std::thread::scope(|scope| {
        for _ in 0..threads {
            scope.spawn(|| {
                let e = load_evaluator();
                let ctx = (s.ctx)();
                barrier.wait();
                for _ in 0..iters {
                    black_box(e.evaluate_flag(black_box(s.flag), black_box(ctx.clone())));
                }
            });
        }
        barrier.wait();
        let start = Instant::now();
        // Scope joins all threads on exit; capture the end time after that.
        start
    })
    .elapsed()
}

/// M1: retained live heap bytes after loading 10,000 generated flags.
fn measure_m1() {
    let config = generate_config(10_000);
    let mut evaluator = FlagEvaluator::new(ValidationMode::Strict);
    let (_, alloc, freed) = count_allocs(|| {
        let resp = evaluator.update_state(&config).unwrap();
        assert!(resp.success, "M1 config failed: {:?}", resp.error);
    });
    let (_, _, freed_on_drop) = count_allocs(|| drop(evaluator));
    let retained = alloc - freed;
    record(
        "M1",
        json!({
            "retained_bytes": retained,
            "mb": retained as f64 / (1024.0 * 1024.0),
            "freed_on_drop_bytes": freed_on_drop,
            "method": "counting global allocator: live heap bytes (alloc - free) across update_state(10k flags) on an empty evaluator; response dropped, config string excluded"
        }),
    );
}

fn write_extra() {
    let path = std::env::var("UNIFIED_EXTRA_OUT")
        .unwrap_or_else(|_| "target/criterion/unified-extra.json".to_string());
    let map: Map<String, Value> = EXTRA.lock().unwrap().drain(..).collect();
    if let Some(dir) = std::path::Path::new(&path).parent() {
        let _ = std::fs::create_dir_all(dir);
    }
    std::fs::write(
        &path,
        serde_json::to_string_pretty(&Value::Object(map)).unwrap(),
    )
    .unwrap_or_else(|e| panic!("writing {path}: {e}"));
    eprintln!("unified: extra metrics written to {path}");
}

criterion_group!(benches, bench_scenarios);

fn main() {
    measure_m1();
    benches();
    Criterion::default().configure_from_args().final_summary();
    write_extra();
}

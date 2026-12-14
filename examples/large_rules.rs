//! Where a large-rules load spends its time, in the native core (no WASM).
//!
//! The configuration is the shape of go/large_rules_test.go: `n` flags, each
//! a `b`-branch if chain of `{"==":[{"var":"CellValue-i"},true]}`, plus a
//! static flag and a timestamp rollout. Or a file in that shape.
//!
//! ```text
//! cargo run --release --example large_rules -- [n] [b] [reps] [file]
//! cargo run --release --example large_rules -- 64 4096 5
//! cargo run --release --example large_rules -- 64 4096 5 /path/to/config.json
//! ```
//!
//! Each phase runs `reps` times; the output is the median, min and max in
//! ms. The phases are the parts of `update_state` (size and depth checks,
//! schema validation, the parse with its per-flag steps) and of the compile
//! cache's `prepare_flags`, then native evaluations. Two variants of the
//! configuration show what the file's shape hides: `distinct` (every flag's
//! rule differs, so the parse's rule sharing does not apply) and `$ref` (the
//! chain in `$evaluators`, every flag a `$ref` to it).

use std::time::{Duration, Instant};

use flagd_evaluator::compile_cache::prepare_flags;
use flagd_evaluator::evaluator::extract_required_context_keys;
use flagd_evaluator::limits::check_json_depth;
use flagd_evaluator::operators::engine;
use flagd_evaluator::{validate_flags_config, FlagEvaluator, ParsingResult, ValidationMode};

/// The flag set of go/large_rules_test.go's largeRulesConfig, byte for
/// byte. `distinct` shifts each flag's branch results by its index, so no
/// two rules are the same text; `by_ref` puts flag 1's chain in
/// `$evaluators` and makes every flag a `$ref` to it.
fn config(n: usize, b: usize, distinct: bool, by_ref: bool) -> String {
    let mut s = String::with_capacity(n * b * 60);
    s.push_str(r#"{"flags":{"notification-metricstesting":{"state":"ENABLED","variants":{"disabled":false,"enabled":true},"metadata":{"featureKey":"notification-metricstesting","version":"1"},"targeting":{"if":[true,"disabled"]}},"#);
    s.push_str(r#""single-boolean":{"state":"ENABLED","variants":{"disabled":false,"enabled":true},"metadata":{"featureKey":"single-boolean","version":"1"},"targeting":{"if":[{"if":["#);
    let salt = r#""single-boolean","00000000-0000-0000-0000-000000000000","rollout",{"var":"targetingKey"}"#;
    for step in 0..88 {
        let ts = 1796805984 - 900 * step;
        if step % 2 == 0 {
            s.push_str(&format!(r#"{{">=":[{{"var":"$flagd.timestamp"}},{ts}]}},{{"and":[{{"!!":[{{"var":"targetingKey"}}]}},{{"fractional":[{{"cat":[{salt}]}},[true,2000],[false,8000]]}}]}},"#));
        } else {
            s.push_str(&format!(r#"{{">=":[{{"var":"$flagd.timestamp"}},{ts}]}},{{"and":[{{"!!":[{{"var":"targetingKey"}}]}},{{"fractional":[{{"cat":[{salt}]}},[true,{{"+":[5400,{{"*":[-1,{{"-":[{{"var":"$flagd.timestamp"}},{ts}]}}]}}]}}],[false,{{"-":[17100,{{"*":[-1,{{"-":[{{"var":"$flagd.timestamp"}},{ts}]}}]}}]}}]]}}]}},"#));
        }
    }
    s.push_str(r#"false]},"enabled",true,"disabled"]}}"#);
    let chain = |k: usize| {
        let mut c = String::from(r#"{"if":["#);
        let shift = if distinct { k - 1 } else { 0 };
        for i in 1..=b {
            c.push_str(&format!(
                r#"{{"==":[{{"var":"CellValue-{i}"}},true]}},"variation-{}","#,
                (i - 1 + shift) % 64 + 1
            ));
        }
        c.push_str(r#"true,"variation-1"]}"#);
        c
    };
    for k in 1..=n {
        s.push_str(&format!(
            r#","variable-{k}":{{"state":"ENABLED","variants":{{"#
        ));
        for j in 1..=64 {
            if j > 1 {
                s.push(',');
            }
            s.push_str(&format!(r#""variation-{j}":{}.0"#, j + k));
        }
        s.push_str(r#"},"metadata":{"featureKey":"cell-value-matrix","version":"1"},"targeting":"#);
        if by_ref {
            s.push_str(r#"{"$ref":"chain"}"#);
        } else {
            s.push_str(&chain(k));
        }
        s.push('}');
    }
    s.push_str(
        r#"},"metadata":{"version":"1","projectKey":"bench","flagSetId":"bench/large-rules"}"#,
    );
    if by_ref {
        s.push_str(&format!(r#","$evaluators":{{"chain":{}}}"#, chain(1)));
    }
    s.push('}');
    s
}

/// Runs `f` `reps` times (after one warm-up) and prints median/min/max.
fn time<T>(label: &str, reps: usize, mut f: impl FnMut() -> T) -> Duration {
    drop(f());
    let mut v: Vec<Duration> = (0..reps)
        .map(|_| {
            let t = Instant::now();
            let out = f();
            let d = t.elapsed();
            drop(out);
            d
        })
        .collect();
    v.sort();
    let med = v[v.len() / 2];
    let ms = |d: Duration| d.as_secs_f64() * 1e3;
    println!(
        "| {label} | {:.3} | {:.3} | {:.3} |",
        ms(med),
        ms(v[0]),
        ms(v[v.len() - 1])
    );
    med
}

/// Native per-evaluation time in µs (median of 5 batches).
fn time_eval(label: &str, ev: &FlagEvaluator, key: &str, ctx: &str) {
    let r = ev.evaluate_flag_str(key, ctx, true);
    let iters = 2000;
    let mut v: Vec<f64> = (0..5)
        .map(|_| {
            let t = Instant::now();
            for _ in 0..iters {
                std::hint::black_box(ev.evaluate_flag_str(key, ctx, true));
            }
            t.elapsed().as_secs_f64() * 1e6 / iters as f64
        })
        .collect();
    v.sort_by(|a, b| a.partial_cmp(b).unwrap());
    println!(
        "| eval {label} | {:.2} µs ({:.2}-{:.2}) | variant {:?} |",
        v[2], v[0], v[4], r.variant
    );
}

fn main() {
    let args: Vec<String> = std::env::args().collect();
    let n: usize = args.get(1).and_then(|a| a.parse().ok()).unwrap_or(64);
    let b: usize = args.get(2).and_then(|a| a.parse().ok()).unwrap_or(4096);
    let reps: usize = args.get(3).and_then(|a| a.parse().ok()).unwrap_or(5);
    let cfg = match args.get(4) {
        Some(path) => std::fs::read_to_string(path).expect("read the configuration"),
        None => config(n, b, false, false),
    };
    println!(
        "n={n} b={b} reps={reps} config {:.2} MiB{}",
        cfg.len() as f64 / (1 << 20) as f64,
        if args.get(4).is_some() {
            " (file)"
        } else {
            " (generated)"
        }
    );
    println!("\n| phase | median ms | min | max |\n|---|---|---|---|");

    // The parts of update_state.
    time("check_json_depth", reps, || check_json_depth(&cfg));
    time("validate_flags_config (schema)", reps, || {
        validate_flags_config(&cfg)
    });
    time("ParsingResult::parse (all flags)", reps, || {
        ParsingResult::parse(&cfg).expect("parse")
    });

    // The per-flag steps of the parse, for variable-1, times n.
    let parsed = ParsingResult::parse(&cfg).expect("parse");
    let big = &parsed.flags["variable-1"];
    let text = big.targeting.as_ref().expect("targeting").get().to_string();
    let flag_json = {
        // The flag's own text, as the parse deserializes it.
        let v: serde_json::Value = serde_json::from_str(&cfg).unwrap();
        serde_json::to_string(&v["flags"]["variable-1"]).unwrap()
    };
    let per = |d: Duration| {
        format!(
            "{:.3} ms x {n} = {:.0} ms",
            d.as_secs_f64() * 1e3,
            d.as_secs_f64() * 1e3 * n as f64
        )
    };
    let d = time("  1 flag: serde FeatureFlag from text", reps, || {
        serde_json::from_str::<flagd_evaluator::FeatureFlag>(&flag_json).unwrap()
    });
    println!("|   (x n) | {} | | |", per(d));
    let d = time(
        "  1 flag: targeting text -> serde_json::Value",
        reps,
        || serde_json::from_str::<serde_json::Value>(&text).unwrap(),
    );
    println!("|   (x n) | {} | | |", per(d));
    let value: serde_json::Value = serde_json::from_str(&text).unwrap();
    let d = time("  1 flag: Value -> canonical RawValue", reps, || {
        serde_json::value::to_raw_value(&value).unwrap()
    });
    println!("|   (x n) | {} | | |", per(d));
    time("  1 rule: datalogic compile_arc", reps, || {
        engine().compile_arc(&value).unwrap()
    });
    let logic = big.compiled_targeting.clone().expect("compiled");
    time("  1 rule: extract_required_context_keys", reps, || {
        extract_required_context_keys(&logic)
    });
    let d = time(
        "  1 rule: Logic::to_json + reparse (prepare payload)",
        reps,
        || {
            let j = logic.to_json();
            serde_json::from_str::<serde_json::Value>(&j).unwrap()
        },
    );
    println!("|   (x n) | {} | | |", per(d));

    // Whole loads.
    for mode in [ValidationMode::Strict, ValidationMode::Permissive] {
        time(
            &format!("update_state {mode:?} (fresh evaluator)"),
            reps,
            || {
                let mut ev = FlagEvaluator::new(mode);
                let r = ev.update_state(&cfg);
                assert!(r.success, "{:?}", r.error);
                (ev, r)
            },
        );
    }
    {
        let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
        let r = ev.update_state(&cfg);
        time("  serialize the update response (JSON)", reps, || {
            serde_json::to_string(&r).unwrap()
        });
        let s = serde_json::to_string(&r).unwrap();
        println!(
            "|   response {:.2} MiB | | | |",
            s.len() as f64 / (1 << 20) as f64
        );
        time(
            "update_state again, same config (stateful re-sync)",
            reps,
            || ev.update_state(&cfg),
        );
    }
    for mode in [ValidationMode::Strict, ValidationMode::Permissive] {
        time(
            &format!("prepare_flags {mode:?} (cache mode)"),
            reps,
            || {
                let r = prepare_flags(&cfg, mode);
                assert!(r.update.success);
                r
            },
        );
    }
    {
        let r = prepare_flags(&cfg, ValidationMode::Permissive);
        let s = serde_json::to_string(&r).unwrap();
        println!(
            "|   prepare response {:.2} MiB | | | |",
            s.len() as f64 / (1 << 20) as f64
        );
        time("  serialize the prepare response (JSON)", reps, || {
            serde_json::to_string(&r).unwrap()
        });
    }

    if args.get(4).is_none() {
        let distinct = config(n, b, true, false);
        time("variant distinct rules: ParsingResult::parse", reps, || {
            ParsingResult::parse(&distinct).expect("parse")
        });
        time("variant distinct rules: update_state Strict", reps, || {
            let mut ev = FlagEvaluator::new(ValidationMode::Strict);
            ev.update_state(&distinct)
        });
        // $ref: the shared budget is 16x the configuration's size, so few
        // flags can each expand a large chain; use n = 8.
        let small = config(8.min(n), b, false, false);
        let by_ref = config(8.min(n), b, false, true);
        println!(
            "| $ref variant, n={}: inline {:.2} MiB, $ref {:.2} MiB | | | |",
            8.min(n),
            small.len() as f64 / (1 << 20) as f64,
            by_ref.len() as f64 / (1 << 20) as f64
        );
        time("  inline: ParsingResult::parse", reps, || {
            ParsingResult::parse(&small).unwrap()
        });
        time("  $ref:   ParsingResult::parse", reps, || {
            ParsingResult::parse(&by_ref).unwrap()
        });
        time("  inline: validate_flags_config", reps, || {
            validate_flags_config(&small)
        });
        time("  $ref:   validate_flags_config", reps, || {
            validate_flags_config(&by_ref)
        });
        let p = ParsingResult::parse(&by_ref).unwrap();
        let f = &p.flags["variable-1"];
        println!(
            "|   $ref resolved: compiled={} error={:?} | | | |",
            f.compiled_targeting.is_some(),
            f.resolve_error
        );
    }

    // Native evaluations (the context text as a host sends it, filtered).
    println!("\n| native evaluation | median | |\n|---|---|---|");
    let mut ev = FlagEvaluator::new(ValidationMode::Permissive);
    assert!(ev.update_state(&cfg).success);
    time_eval("static", &ev, "notification-metricstesting", "");
    time_eval("rollout", &ev, "single-boolean", r#"{"targetingKey":"u1"}"#);
    time_eval(
        "branch=1",
        &ev,
        "variable-1",
        r#"{"targetingKey":"u1","CellValue-1":true}"#,
    );
    time_eval(
        "branch=last",
        &ev,
        "variable-1",
        &format!(r#"{{"targetingKey":"u1","CellValue-{b}":true}}"#),
    );
    time_eval("nomatch", &ev, "variable-1", r#"{"targetingKey":"u1"}"#);
    let mut all = String::from(r#"{"targetingKey":"u1""#);
    for i in 1..=b {
        all.push_str(&format!(r#","CellValue-{i}":{}"#, i == b));
    }
    all.push('}');
    time_eval("allkeys", &ev, "variable-1", &all);
    time(
        "  parse the allkeys context alone (serde Value)",
        reps,
        || serde_json::from_str::<serde_json::Value>(&all).unwrap(),
    );
}

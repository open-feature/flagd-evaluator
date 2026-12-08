// PROTOTYPE (local measurement only): native per-step split of the evaluate_by_index path.
use flagd_evaluator::{FlagEvaluator, ValidationMode};
use std::time::Instant;

fn main() {
    let cfg = std::fs::read_to_string("benchmarks/shared/flags.json").unwrap();
    let mut ev = FlagEvaluator::new(ValidationMode::Strict);
    let resp = ev.update_state(&cfg).unwrap();
    let idx = resp.flag_indices.unwrap();
    let ts = 1796727799u64;
    let cases = [
        ("U2/U3", "targeted-access", format!(r#"{{"role":"admin","tier":"premium","targetingKey":"user-123","$flagd":{{"flagKey":"targeted-access","timestamp":{ts}}}}}"#)),
        ("U4", "ab-test", format!(r#"{{"targetingKey":"user-123","$flagd":{{"flagKey":"ab-test","timestamp":{ts}}}}}"#)),
    ];
    let names = ["arena reset", "+parse", "+$flagd scan", "+enrich(forced)", "parse+scan+datalogic", "full eval (result struct)", "+to_json_string", "+alloc/copy/dealloc", "serialize only", "alloc/copy/dealloc only", "full eval + to_writer(reused Vec)", "binary (eval+variant idx)"];
    let iters = 200_000u32;
    for (id, flag, ctx) in &cases {
        let i = idx[*flag];
        println!("{id} ctx={ctx}");
        for step in 0..names.len() as u32 {
            let mut v = Vec::new();
            ev.proto_split(i, ctx, step, iters / 4);
            for _ in 0..11 {
                let t = Instant::now();
                std::hint::black_box(ev.proto_split(i, ctx, step, iters));
                v.push(t.elapsed().as_nanos() as f64 / iters as f64);
            }
            v.sort_by(|a, b| a.partial_cmp(b).unwrap());
            println!("  {:>2} {:<34} {:>7.1} ns", step, names[step as usize], v[5]);
        }
    }
}

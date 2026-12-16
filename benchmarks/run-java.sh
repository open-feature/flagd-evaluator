#!/usr/bin/env bash
# Unified cross-language comparison benchmark — Java (see benchmarks/shared/SPEC.md).
#
# Compares this repo's WASM FlagEvaluator (stateful mode as "evaluator", the default compile cache
# as "evaluator-cache") against the published flagd-core (dev.openfeature.contrib.tools:flagd-core),
# all driven through the flagd-api Evaluator interface.
#
# Usage: benchmarks/run-java.sh [variant]          (variant defaults to "current")
# Output: benchmarks/results/java-<variant>.json   (rows per SPEC.md "Output")
#         benchmarks/results/java-<variant>.jmh.json (raw JMH output)
#
# Production settings come from the @Warmup/@Measurement/@Fork annotations on
# ComparisonBenchmark (3x2s warmup, 5x3s measurement, 1 fork). For a quick smoke run:
#   JMH_ARGS="-wi 1 -w 200ms -i 1 -r 200ms" benchmarks/run-java.sh smoke
# Only some implementations in JMH: JMH_ARGS="-p impl=evaluator,evaluator-cache".
# M1 also runs "evaluator-cache-worst" (every targeting flag compiled on every pool instance), and
# MISS measures the compile-cache miss vs hit latency (unified.CompileCacheMiss).
# Env:
#   JMH_ARGS    extra JMH CLI args (appended; override annotations)
#   SKIP_BUILD  =1 to reuse an existing java/target/benchmarks.jar
#   JAVA        java executable (default: java on PATH)
#   JVM_ARGS    extra JVM options for every java run (verify, JMH and its fork, M1, MISS), e.g. the
#               WASM backend: JVM_ARGS="-Dflagd.evaluator.backend=bytecode -Dflagd.expectBackend=bytecode"
set -euo pipefail

VARIANT="${1:-current}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
JAVA_DIR="$ROOT/java"
OUT_DIR="$ROOT/benchmarks/results"
JAR="$JAVA_DIR/target/benchmarks.jar"
JAVA="${JAVA:-java}"
read -ra JVM_OPTS <<<"${JVM_ARGS:-}"
RAW="$OUT_DIR/java-$VARIANT.jmh.json"
OUT="$OUT_DIR/java-$VARIANT.json"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$OUT_DIR"

if [[ "${SKIP_BUILD:-0}" != "1" ]]; then
  echo "==> Building WASM + JMH jar"
  (cd "$JAVA_DIR" && ./mvnw -q -DskipTests package)
fi

echo "==> Verifying expected values (both implementations)"
"$JAVA" "${JVM_OPTS[@]}" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.UnifiedVerify 2>/dev/null | tee "$WORK/verify.txt"

echo "==> JMH: U1-U7, L1 (-prof gc)"
# shellcheck disable=SC2086
"$JAVA" "${JVM_OPTS[@]}" -jar "$JAR" '^dev\.openfeature\.flagd\.evaluator\.ComparisonBenchmark\.' \
  -prof gc -rf json -rff "$RAW" ${JMH_ARGS:-}

echo "==> M1: retained memory after loading 10,000 flags (fresh JVM per impl)"
for impl in evaluator evaluator-cache evaluator-cache-worst flagd-core; do
  "$JAVA" "${JVM_OPTS[@]}" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.RetainedMemory "$impl" 2>/dev/null \
    | tail -n 1 | tee "$WORK/m1-$impl.json"
done

echo "==> MISS: compile-cache miss vs hit latency (fresh JVM)"
"$JAVA" "${JVM_OPTS[@]}" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.CompileCacheMiss 2>/dev/null \
  | tail -n 1 | tee "$WORK/miss.json"

# Version metadata
prop() { sed -n "s:.*<$1>\(.*\)</$1>.*:\1:p" "$JAVA_DIR/pom.xml" | head -n 1; }
PROJECT_VERSION="$(sed -n '/<artifactId>flagd-evaluator-java<\/artifactId>/{n;s:.*<version>\(.*\)</version>.*:\1:p}' "$JAVA_DIR/pom.xml" | head -n 1)"
GIT_SHA="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
WASM_RUNTIME="endive $(prop endive.version)"
FLAGD_CORE_VERSION="$(prop flagd-core.version)"
COMPILE="$(sed -n 's/^flagd-core compileTargeting (provider AUTO mode): //p' "$WORK/verify.txt")"
BACKEND="$(sed -n 's/^evaluator wasm backend: //p' "$WORK/verify.txt")"
WASM_RUNTIME="$WASM_RUNTIME, ${BACKEND:-unknown backend}"

python3 -I - "$RAW" "$WORK" "$OUT" "$VARIANT" "${PROJECT_VERSION}+${GIT_SHA}" "$WASM_RUNTIME" \
  "$FLAGD_CORE_VERSION" "$COMPILE" <<'PY'
import json, sys
raw, work, out, variant, eval_version, wasm_runtime, core_version, compile_flag = sys.argv[1:]
jmh = json.load(open(raw))
jdk = jmh[0]["jdkVersion"] if jmh else None
vm = jmh[0]["vmName"] if jmh else "JVM"

impl_version = {"evaluator": eval_version, "evaluator-cache": eval_version,
                "evaluator-cache-worst": eval_version, "flagd-core": core_version}
impl_notes = {
    "evaluator": f"wasm runtime {wasm_runtime}; flagd-api Evaluator interface; PERMISSIVE; pool min 2 / max availableProcessors (at least 2)",
    "evaluator-cache": f"wasm runtime {wasm_runtime}; flagd-api Evaluator interface; PERMISSIVE; pool min 2 / max availableProcessors (at least 2); "
                       "compile cache (builder().compileCache(true)): update parses once on one instance, "
                       "instances compile lazily",
    "evaluator-cache-worst": f"wasm runtime {wasm_runtime}; PERMISSIVE; pool min 2 / max availableProcessors (at least 2); compile cache, worst case: "
                             "every targeting flag evaluated (compiled) on every pool instance",
    "flagd-core": f"flagd-api Evaluator interface; new FlagdCore(false, compileTargeting={compile_flag}) (provider AUTO mode)",
}

def row(impl, scenario, threads, **kw):
    r = {"lang": "java", "impl": impl, "impl_version": impl_version[impl], "runtime": vm,
         "runtime_version": jdk, "scenario": scenario, "threads": threads, "ns_per_op": None,
         "ops_per_sec": None, "bytes_per_op": None, "ms": None, "mb": None, "notes": impl_notes[impl]}
    r.update(kw)
    return r

to_ns = {"ns/op": 1.0, "us/op": 1e3, "ms/op": 1e6, "s/op": 1e9}
rows = []
for b in jmh:
    name = b["benchmark"].rsplit(".", 1)[1]
    scenario = name.split("_", 1)[0]
    impl = b["params"]["impl"]
    threads = b["threads"]
    pm = b["primaryMetric"]
    ns = pm["score"] * to_ns[pm["scoreUnit"]]
    err = pm.get("scoreError")
    err_ns = err * to_ns[pm["scoreUnit"]] if isinstance(err, (int, float)) else None
    alloc = None
    for k, v in b.get("secondaryMetrics", {}).items():
        if k.lstrip("·").endswith("gc.alloc.rate.norm"):
            alloc = v["score"]
    notes = impl_notes[impl] + f"; jmh {b['mode']} {name}"
    if err_ns is not None and err_ns == err_ns:
        notes += f"; error(99.9%) ±{err_ns:.1f} ns" if scenario != "L1" else f"; error(99.9%) ±{err_ns/1e6:.3f} ms"
    if scenario == "L1":
        rows.append(row(impl, scenario, threads, ms=ns / 1e6, bytes_per_op=alloc, notes=notes))
    else:
        # ops/s aggregate across all threads, derived from per-thread average time
        rows.append(row(impl, scenario, threads, ns_per_op=ns, ops_per_sec=threads * 1e9 / ns,
                        bytes_per_op=alloc, notes=notes))

for impl in ("evaluator", "evaluator-cache", "evaluator-cache-worst", "flagd-core"):
    m = json.load(open(f"{work}/m1-{impl}.json"))
    notes = (impl_notes[impl] + f"; settled-heap delta (MiB) after System.gc(), fresh JVM; "
             f"construct={m['heap_mb_construct']:.2f} flags={m['heap_mb_flags']:.2f}; rss_delta={m['rss_mb_total']} "
             f"(construct={m.get('rss_mb_construct')})")
    rows.append(row(impl, "M1", 1, mb=m["heap_mb_total"], notes=notes))

miss = json.load(open(f"{work}/miss.json"))
rows.append(row("evaluator-cache", "MISS", 1, ns_per_op=miss["miss_ns"], ops_per_sec=1e9 / miss["miss_ns"],
                notes=impl_notes["evaluator-cache"] + f"; compile-cache miss (eval_cached_bin miss + eval_compile_bin of "
                      f"the payload + evaluate), mean over {miss['flags']} distinct targeting flags, SMALL context, "
                      f"pool size 1, best of {miss['rounds']} rounds; hit on the same flags = {miss['hit_ns']:.0f} ns"))

order = {s: i for i, s in enumerate(["U1", "U2", "U3", "U4", "U5", "U6", "U7", "L1", "M1", "MISS"])}
rows.sort(key=lambda r: (order.get(r["scenario"], 99), r["impl"]))
json.dump(rows, open(out, "w"), indent=2)
print(f"\n{'scenario':<8} {'impl':<21} {'thr':>3} {'ns/op':>12} {'ops/s':>14} {'B/op':>10} {'ms':>9} {'MiB':>8}")
fmt = lambda v, f: (f % v) if v is not None else "-"
for r in rows:
    print(f"{r['scenario']:<8} {r['impl']:<21} {r['threads']:>3} {fmt(r['ns_per_op'],'%.1f'):>12} "
          f"{fmt(r['ops_per_sec'],'%.0f'):>14} {fmt(r['bytes_per_op'],'%.0f'):>10} {fmt(r['ms'],'%.3f'):>9} "
          f"{fmt(r['mb'],'%.2f'):>8}")
print(f"\nwrote {out}")
PY

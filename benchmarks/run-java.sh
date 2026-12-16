#!/usr/bin/env bash
# Unified cross-language comparison benchmark — Java (see benchmarks/shared/SPEC.md).
#
# Compares this repo's WASM FlagEvaluator, once per Java artifact, against the published flagd-core
# (dev.openfeature.contrib.tools:flagd-core), all driven through the flagd-api Evaluator interface.
# Implementations (rows):
#   evaluator-redline, evaluator-redline-cache     flagd-evaluator-java-redline (Redline native code)
#   evaluator-bytecode, evaluator-bytecode-cache   flagd-evaluator-java-bytecode (JVM bytecode)
#   flagd-core
# "-cache" is the default compile cache; the plain name is stateful mode.
#
# Usage: benchmarks/run-java.sh [variant]          (variant defaults to "current")
# Output: benchmarks/results/java-<variant>.json   (rows per SPEC.md "Output")
#         benchmarks/results/java-<variant>.jmh.json (raw JMH output of all runs, each entry with
#                                                    the "artifact" it ran on)
#
# Production settings come from the @Warmup/@Measurement/@Fork annotations on
# ComparisonBenchmark (3x2s warmup, 5x3s measurement, 1 fork). For a quick smoke run:
#   JMH_ARGS="-wi 1 -w 200ms -i 1 -r 200ms" benchmarks/run-java.sh smoke
# M1 also runs "evaluator-<artifact>-cache-worst" (every targeting flag compiled on every pool
# instance), and MISS measures the compile-cache miss vs hit latency (unified.CompileCacheMiss).
# Each artifact's JVMs run with -Dflagd.expectBackend, so a run on the wrong backend fails.
# Env:
#   JAVA_ARTIFACTS  artifacts to benchmark (default: "redline bytecode")
#   JAVA_IMPLS      JMH impls (default: "evaluator,evaluator-cache,flagd-core"); flagd-core runs
#                   once, in the first artifact's JVM
#   JMH_ARGS        extra JMH CLI args (appended; override annotations). Not "-p impl=": JMH adds
#                   repeated -p values to JAVA_IMPLS instead of replacing them; use JAVA_IMPLS
#   SKIP_BUILD      =1 to reuse the existing java/<artifact>/target/benchmarks.jar
#   JAVA            java executable (default: java on PATH)
set -euo pipefail

VARIANT="${1:-current}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
JAVA_DIR="$ROOT/java"
OUT_DIR="$ROOT/benchmarks/results"
JAVA="${JAVA:-java}"
ARTIFACTS="${JAVA_ARTIFACTS:-redline bytecode}"
IMPLS="${JAVA_IMPLS:-evaluator,evaluator-cache,flagd-core}"
RAW="$OUT_DIR/java-$VARIANT.jmh.json"
OUT="$OUT_DIR/java-$VARIANT.json"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$OUT_DIR"

die() { echo "run-java.sh: $*" >&2; exit 1; }

for artifact in $ARTIFACTS; do
  [[ "$artifact" == redline || "$artifact" == bytecode ]] \
    || die "unknown artifact '$artifact' in JAVA_ARTIFACTS (expected: redline, bytecode)"
done
[[ -n "${ARTIFACTS// /}" ]] || die "JAVA_ARTIFACTS is empty (expected: redline, bytecode)"
[[ " ${JMH_ARGS:-} " != *" -p impl="* ]] || die "set the implementations with JAVA_IMPLS, not JMH_ARGS=\"-p impl=...\""

if [[ "${SKIP_BUILD:-0}" != "1" ]]; then
  echo "==> Building WASM + JMH jars ($ARTIFACTS)"
  (cd "$JAVA_DIR" && ./mvnw -q -DskipTests package -am -pl "$(echo "$ARTIFACTS" | tr ' ' ',')")
fi
for artifact in $ARTIFACTS; do
  [[ -f "$JAVA_DIR/$artifact/target/benchmarks.jar" ]] \
    || die "missing java/$artifact/target/benchmarks.jar; build it (drop SKIP_BUILD=1)"
done

expected_backend() { [[ "$1" == redline ]] && echo redline-native || echo bytecode; }

# Runs a step's JVM with its stderr kept aside; on failure prints it (e.g. the backend guard's
# "expected wasm backend ... but got ..."), so the script does not stop without a reason.
quiet() {
  local err="$WORK/stderr.txt"
  if ! "$@" 2>"$err"; then
    echo "run-java.sh: failed: $*" >&2
    tail -n 30 "$err" >&2
    exit 1
  fi
}

first=1
for artifact in $ARTIFACTS; do
  JAR="$JAVA_DIR/$artifact/target/benchmarks.jar"
  EXPECT="-Dflagd.expectBackend=$(expected_backend "$artifact")"
  impls="$IMPLS"
  m1_impls="evaluator evaluator-cache evaluator-cache-worst"
  if [[ $first == 1 ]]; then
    [[ ",$IMPLS," == *,flagd-core,* ]] && m1_impls="$m1_impls flagd-core"
  else
    impls="$(echo ",$IMPLS," | sed 's/,flagd-core,/,/; s/^,//; s/,$//')"
  fi

  echo "==> [$artifact] Verifying expected values (evaluator and flagd-core)"
  quiet "$JAVA" "$EXPECT" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.UnifiedVerify \
    > "$WORK/verify-$artifact.txt"
  cat "$WORK/verify-$artifact.txt"

  if [[ -n "$impls" ]]; then
    echo "==> [$artifact] JMH: U1-U7, L1 (-prof gc), impl=$impls"
    # shellcheck disable=SC2086
    "$JAVA" -jar "$JAR" '^dev\.openfeature\.flagd\.evaluator\.ComparisonBenchmark\.' \
      -p impl="$impls" -jvmArgsAppend "$EXPECT" \
      -prof gc -rf json -rff "$WORK/jmh-$artifact.json" ${JMH_ARGS:-}
  else
    echo "[]" > "$WORK/jmh-$artifact.json"
  fi

  echo "==> [$artifact] M1: retained memory after loading 10,000 flags (fresh JVM per impl)"
  for impl in $m1_impls; do
    quiet "$JAVA" "$EXPECT" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.RetainedMemory "$impl" \
      > "$WORK/m1-$artifact-$impl.out"
    tail -n 1 "$WORK/m1-$artifact-$impl.out" | tee "$WORK/m1-$artifact-$impl.json"
  done

  echo "==> [$artifact] MISS: compile-cache miss vs hit latency (fresh JVM)"
  quiet "$JAVA" "$EXPECT" -cp "$JAR" dev.openfeature.flagd.evaluator.unified.CompileCacheMiss \
    > "$WORK/miss-$artifact.out"
  tail -n 1 "$WORK/miss-$artifact.out" | tee "$WORK/miss-$artifact.json"
  first=0
done

# Version metadata
prop() { sed -n "s:.*<$1>\(.*\)</$1>.*:\1:p" "$JAVA_DIR/pom.xml" | head -n 1; }
PROJECT_VERSION="$(sed -n '/<artifactId>flagd-evaluator-java-parent<\/artifactId>/{n;s:.*<version>\(.*\)</version>.*:\1:p}' "$JAVA_DIR/pom.xml" | head -n 1)"
GIT_SHA="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
ENDIVE_VERSION="$(prop endive.version)"
FLAGD_CORE_VERSION="$(prop flagd-core.version)"

python3 -I - "$WORK" "$RAW" "$OUT" "$VARIANT" "${PROJECT_VERSION}+${GIT_SHA}" "$ENDIVE_VERSION" \
  "$FLAGD_CORE_VERSION" "$ARTIFACTS" <<'PY'
import json, os, re, sys
work, raw, out, variant, eval_version, endive_version, core_version, artifacts = sys.argv[1:]
artifacts = artifacts.split()

def verify_line(artifact, prefix):
    with open(f"{work}/verify-{artifact}.txt") as f:
        for line in f:
            if line.startswith(prefix):
                return line[len(prefix):].strip()
    return None

compile_flag = verify_line(artifacts[0], "flagd-core compileTargeting (provider AUTO mode): ")

def impl_name(impl, artifact):
    """evaluator -> evaluator-<artifact>, evaluator-cache[-worst] -> evaluator-<artifact>-cache[-worst]."""
    return impl if impl == "flagd-core" else re.sub(r"^evaluator", f"evaluator-{artifact}", impl)

impl_version, impl_notes = {"flagd-core": core_version}, {
    "flagd-core": f"flagd-api Evaluator interface; new FlagdCore(false, compileTargeting={compile_flag}) (provider AUTO mode)",
}
pool = "PERMISSIVE; pool min 2 / max availableProcessors (at least 2)"
for a in artifacts:
    runtime = (f"artifact flagd-evaluator-java-{a}; wasm runtime endive {endive_version}, "
               f"{verify_line(a, 'evaluator wasm backend: ') or 'unknown backend'}")
    for impl, note in {
        "evaluator": f"{runtime}; flagd-api Evaluator interface; {pool}",
        "evaluator-cache": f"{runtime}; flagd-api Evaluator interface; {pool}; compile cache (builder().compileCache(true)): "
                           "update parses once on one instance, instances compile lazily",
        "evaluator-cache-worst": f"{runtime}; {pool}; compile cache, worst case: "
                                 "every targeting flag evaluated (compiled) on every pool instance",
    }.items():
        impl_version[impl_name(impl, a)] = eval_version
        impl_notes[impl_name(impl, a)] = note

jmh = []
for a in artifacts:
    for b in json.load(open(f"{work}/jmh-{a}.json")):
        b["artifact"] = a
        jmh.append(b)
json.dump(jmh, open(raw, "w"), indent=2)
jdk = jmh[0]["jdkVersion"] if jmh else None
vm = jmh[0]["vmName"] if jmh else "JVM"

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
    impl = impl_name(b["params"]["impl"], b["artifact"])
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

for a in artifacts:
    for impl in ("evaluator", "evaluator-cache", "evaluator-cache-worst", "flagd-core"):
        path = f"{work}/m1-{a}-{impl}.json"
        if not os.path.exists(path):
            continue
        m = json.load(open(path))
        name = impl_name(impl, a)
        notes = (impl_notes[name] + f"; settled-heap delta (MiB) after System.gc(), fresh JVM; "
                 f"construct={m['heap_mb_construct']:.2f} flags={m['heap_mb_flags']:.2f}; rss_delta={m['rss_mb_total']} "
                 f"(construct={m.get('rss_mb_construct')})")
        rows.append(row(name, "M1", 1, mb=m["heap_mb_total"], notes=notes))

    miss = json.load(open(f"{work}/miss-{a}.json"))
    name = impl_name("evaluator-cache", a)
    rows.append(row(name, "MISS", 1, ns_per_op=miss["miss_ns"], ops_per_sec=1e9 / miss["miss_ns"],
                    notes=impl_notes[name] + f"; compile-cache miss (eval_cached_bin miss + eval_compile_bin of "
                          f"the payload + evaluate), mean over {miss['flags']} distinct targeting flags, SMALL context, "
                          f"pool size 1, best of {miss['rounds']} rounds; hit on the same flags = {miss['hit_ns']:.0f} ns"))

order = {s: i for i, s in enumerate(["U1", "U2", "U3", "U4", "U5", "U6", "U7", "L1", "M1", "MISS"])}
rows.sort(key=lambda r: (order.get(r["scenario"], 99), r["impl"]))
json.dump(rows, open(out, "w"), indent=2)
print(f"\n{'scenario':<8} {'impl':<30} {'thr':>3} {'ns/op':>12} {'ops/s':>14} {'B/op':>10} {'ms':>9} {'MiB':>8}")
fmt = lambda v, f: (f % v) if v is not None else "-"
for r in rows:
    print(f"{r['scenario']:<8} {r['impl']:<30} {r['threads']:>3} {fmt(r['ns_per_op'],'%.1f'):>12} "
          f"{fmt(r['ops_per_sec'],'%.0f'):>14} {fmt(r['bytes_per_op'],'%.0f'):>10} {fmt(r['ms'],'%.3f'):>9} "
          f"{fmt(r['mb'],'%.2f'):>8}")
print(f"\nwrote {out}")
PY

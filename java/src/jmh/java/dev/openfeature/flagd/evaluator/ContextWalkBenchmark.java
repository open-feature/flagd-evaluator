package dev.openfeature.flagd.evaluator;

import dev.openfeature.sdk.EvaluationContext;
import dev.openfeature.sdk.ImmutableContext;
import dev.openfeature.sdk.LayeredEvaluationContext;
import dev.openfeature.sdk.MutableContext;
import org.openjdk.jmh.annotations.*;

import java.util.LinkedHashSet;
import java.util.Set;
import java.util.concurrent.TimeUnit;

/**
 * The two context writers over (plan keys, context keys) pairs around the gate (#343): the numbers
 * behind {@code CONTEXT_WALK_FACTOR} and {@code MIN_WALK_PLAN_LAYERED}. Every context key is a plan
 * key (the context walk's worst case). {@code planWalk}/{@code contextWalk} force a walk on a
 * {@code MutableContext}; {@code layeredPlanWalk}/{@code layeredWrite} build a fresh
 * {@code LayeredEvaluationContext} per call (as the SDK does per evaluation) and compare the plan
 * walk with the gated {@code write}, which pays the layered key-set merge when the plan is large.
 *
 * <pre>
 * java -jar target/benchmarks.jar ContextWalkBenchmark
 * </pre>
 */
@BenchmarkMode(Mode.AverageTime)
@OutputTimeUnit(TimeUnit.NANOSECONDS)
@Fork(1)
@Warmup(iterations = 3, time = 1)
@Measurement(iterations = 5, time = 1)
@State(Scope.Benchmark)
public class ContextWalkBenchmark {

    @Param({"9/8", "32/2", "32/8", "64/4", "64/8", "64/16", "64/40", "256/16", "256/32", "256/64",
            "256/100", "1024/2", "1024/64", "1024/128", "1024/512", "4096/2", "4096/256", "4096/512",
            "4096/2048"})
    public String c;

    ContextWriter.Plan plan;
    MutableContext ctx;
    ImmutableContext invocation;
    ContextWriter writer = new ContextWriter(64 << 10);

    @Setup(Level.Trial)
    public void setup() {
        String[] parts = c.split("/");
        int n = Integer.parseInt(parts[0]);
        int m = Integer.parseInt(parts[1]);
        Set<String> keys = new LinkedHashSet<>();
        for (int i = 0; i < n; i++) {
            keys.add(String.format("key%05d", i));
        }
        plan = new ContextWriter.Plan(keys);
        ctx = new MutableContext();
        for (int i = 0; i < m; i++) {
            ctx.add(String.format("key%05d", (int) ((long) i * n / m)), "value");
        }
        invocation = new ImmutableContext(ctx.asMap());
    }

    @Benchmark
    public int planWalk() {
        return writer.writePlanWalk(plan, ctx);
    }

    /** The plan walk over an {@code ImmutableContext}, whose {@code getValue} clones (#386). */
    @Benchmark
    public int immutablePlanWalk() {
        return writer.writePlanWalk(plan, invocation);
    }

    @Benchmark
    public int contextWalk() {
        if (plan.byKey == null) {
            return -1; // a plan under MIN_WALK_PLAN is never context-walked
        }
        return writer.writeContextWalk(plan, ctx, ctx.asUnmodifiableMap().keySet());
    }

    @Benchmark
    public int layeredPlanWalk() {
        EvaluationContext layered = new LayeredEvaluationContext(ImmutableContext.EMPTY, null, invocation, null);
        return writer.writePlanWalk(plan, layered);
    }

    @Benchmark
    public int layeredWrite() {
        EvaluationContext layered = new LayeredEvaluationContext(ImmutableContext.EMPTY, null, invocation, null);
        return writer.write(plan, layered);
    }
}

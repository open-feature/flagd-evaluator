// Incremental updates (#330): an update loads only the changed flags, in an
// instance spawned from the current generation, and gives what a whole load
// gives: the changed flags, every result, the flag-set metadata.
import { describe, it, expect } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

interface Internals {
  tokens: Uint8Array;
  wholeBytes: number;
  incrementalLoads: number;
  incrementalErrors: number;
  snapshot: { bytes: Uint8Array };
}
const internals = (ev: FlagEvaluator) => ev as unknown as Internals;

/** A flag set: flag i exists unless removed, its definition depends on ver[i]. */
class Flags {
  ver: number[];
  removed = new Set<number>();
  evaluator = "admin";
  set = "s1";
  constructor(n: number) {
    this.ver = new Array(n).fill(0);
  }
  config(): string {
    const flags: Record<string, unknown> = {};
    this.ver.forEach((v, i) => {
      if (this.removed.has(i)) return;
      const key = `flag-${i}`;
      switch (i % 5) {
        case 0:
          flags[key] = { state: "ENABLED", defaultVariant: "on", variants: { on: v + 1, off: 0 } };
          break;
        case 1:
          flags[key] = {
            state: "ENABLED", defaultVariant: "off", variants: { on: true, off: false },
            targeting: { if: [{ in: [{ var: "email" }, [`a${v}@x.io`, "b@x.io"]] }, "on", "off"] },
            metadata: { v },
          };
          break;
        case 2:
          flags[key] = {
            state: "ENABLED", defaultVariant: "red", variants: { red: "#f00", green: "#0f0" },
            targeting: { fractional: [{ cat: [{ var: "$flagd.flagKey" }, { var: "targetingKey" }] }, ["red", 10 + v], ["green", 50]] },
          };
          break;
        case 3:
          flags[key] = {
            state: "ENABLED", defaultVariant: "no", variants: { yes: "Y", no: "N" },
            targeting: { if: [{ $ref: "isAdmin" }, "yes", { sem_ver: [{ var: "version" }, ">=", `1.${v}.0`] }, "yes", null] },
          };
          break;
        default:
          flags[key] = { state: "DISABLED", defaultVariant: "off", variants: { on: v + 1, off: 0 } };
      }
    });
    return JSON.stringify({
      $evaluators: { isAdmin: { "==": [{ var: "role" }, this.evaluator] } },
      flags,
      metadata: { flagSetId: this.set },
    });
  }
  keys(): string[] {
    return ["missing", ...this.ver.map((_, i) => `flag-${i}`)];
  }
  /** A sync's changes: some definitions, a removed or restored flag, now and then a top-level member. */
  mutate(rand: () => number): void {
    for (let n = Math.floor(rand() * 4); n >= 0; n--) this.ver[Math.floor(rand() * this.ver.length)]++;
    if (rand() < 0.33) {
      const i = Math.floor(rand() * this.ver.length);
      if (this.removed.has(i)) this.removed.delete(i);
      else this.removed.add(i);
    }
    const r = rand();
    if (r < 0.12) this.evaluator += "x";
    else if (r < 0.24) this.set += "x";
  }
}

/** A deterministic PRNG (mulberry32). */
function prng(seed: number): () => number {
  return () => {
    seed = (seed + 0x6d2b79f5) | 0;
    let t = Math.imul(seed ^ (seed >>> 15), 1 | seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const CONTEXTS = [
  {},
  { targetingKey: "u-1", role: "admin", email: "a3@x.io", version: "1.4.0" },
  { targetingKey: "u-2", email: "b@x.io", version: "1.0.1" },
];

describe("incremental updateState (#330)", () => {
  for (const permissiveValidation of [false, true]) {
    it(`equals a whole load (${permissiveValidation ? "permissive" : "strict"})`, async () => {
      const ev = await FlagEvaluator.create(WASM_PATH, { permissiveValidation });
      const whole = await FlagEvaluator.create(WASM_PATH, { permissiveValidation });
      const rand = prng(330);
      const flags = new Flags(60);
      for (let step = 0; step < 24; step++) {
        if (step > 0) flags.mutate(rand);
        const config = flags.config();
        if (step % 7 === 6) {
          // A rejected configuration (an unknown default variant) keeps the generation serving.
          const bad = JSON.stringify({ flags: { x: { state: "ENABLED", defaultVariant: "nope", variants: { a: 1 } } } });
          const before = ev.evaluateAll(CONTEXTS[1]);
          expect(ev.updateState(bad).success).toBe(false);
          expect(ev.evaluateAll(CONTEXTS[1])).toEqual(before);
        }
        internals(whole).tokens = new Uint8Array(0);
        const got = ev.updateState(config);
        const want = whole.updateState(config);
        expect(got.success && want.success).toBe(true);
        expect(got.changedFlags, `step ${step}`).toEqual(want.changedFlags);

        const fresh = await FlagEvaluator.create(WASM_PATH, { permissiveValidation });
        expect(fresh.updateState(config).success).toBe(true);
        for (const ctx of CONTEXTS) {
          for (const key of flags.keys()) {
            expect(ev.evaluateFlag(key, ctx), `step ${step}, ${key}`).toEqual(fresh.evaluateFlag(key, ctx));
          }
          expect(ev.evaluateAll(ctx)).toEqual(fresh.evaluateAll(ctx));
        }
        expect(ev.getFlagSetMetadata()).toEqual(fresh.getFlagSetMetadata());
        fresh.dispose();
      }
      expect(internals(ev).incrementalLoads).toBeGreaterThanOrEqual(10);
      expect(internals(ev).incrementalErrors).toBe(0);
      expect(internals(whole).incrementalLoads).toBe(0);
    });
  }

  it("loads the whole configuration when the memory would grow past a whole load's", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const flags = new Flags(50);
    expect(ev.updateState(flags.config()).success).toBe(true);
    flags.ver[7]++;
    expect(ev.updateState(flags.config()).changedFlags).toEqual(["flag-7"]);
    expect(internals(ev).incrementalLoads).toBe(1);
    // Pretend the last whole load was smaller than any instance.
    internals(ev).wholeBytes = 1;
    flags.ver[10]++;
    expect(ev.updateState(flags.config()).changedFlags).toEqual(["flag-10"]);
    expect(internals(ev).incrementalLoads).toBe(1);
    expect(internals(ev).wholeBytes).toBeGreaterThan(1);
    expect(ev.evaluateFlag("flag-10", {}).value).toBe(2);
  });

  it("loads a set that shrank well below the last whole load's whole", async () => {
    const ev = await FlagEvaluator.create(WASM_PATH);
    const flags = new Flags(3000);
    expect(ev.updateState(flags.config()).success).toBe(true);
    const big = internals(ev).snapshot.bytes.byteLength;
    for (let i = 0; i < 30; i++) flags.removed.add(i);
    expect(ev.updateState(flags.config()).changedFlags).toHaveLength(30);
    expect(internals(ev).incrementalLoads).toBe(1);
    for (let i = 300; i < 3000; i++) flags.removed.add(i);
    expect(ev.updateState(flags.config()).success).toBe(true);
    expect(internals(ev).incrementalLoads).toBe(1);
    const fresh = await FlagEvaluator.create(WASM_PATH);
    expect(fresh.updateState(flags.config()).success).toBe(true);
    const got = internals(ev).snapshot.bytes.byteLength;
    expect(got).toBeLessThan(big);
    expect(got).toBeLessThanOrEqual(internals(fresh).snapshot.bytes.byteLength);
    for (const ctx of CONTEXTS) expect(ev.evaluateAll(ctx)).toEqual(fresh.evaluateAll(ctx));
    expect(internals(ev).incrementalErrors).toBe(0);
    fresh.dispose();
  });
});

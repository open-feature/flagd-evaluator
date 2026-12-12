import { describe, it, expect, vi } from "vitest";
import { readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const guard = vi.hoisted(() => ({ blocked: false }));

// Once blocked, any node:fs read fails: the edge entry must not need it at runtime.
vi.mock("node:fs", async (importActual) => {
  const actual = await importActual<typeof import("node:fs")>();
  return {
    ...actual,
    readFileSync: ((...args: Parameters<typeof actual.readFileSync>) => {
      if (guard.blocked) throw new Error("node:fs used by the edge entry");
      return actual.readFileSync(...args);
    }) as typeof actual.readFileSync,
  };
});

const __dirname = dirname(fileURLToPath(import.meta.url));
const srcDir = resolve(__dirname, "../src");
// Read the module and the sources first, then block fs.
const wasmBytes = readFileSync(resolve(__dirname, "../flagd_evaluator.wasm"));
const nodeEntry = await import("../src/evaluator.js");
const edgeEntry = await import("../src/edge.js");
const graphTexts = importGraph(resolve(srcDir, "edge.ts"));
guard.blocked = true;

const config = JSON.stringify({
  flags: {
    static: { state: "ENABLED", defaultVariant: "on", variants: { on: true, off: false } },
    targeted: {
      state: "ENABLED",
      defaultVariant: "off",
      variants: { on: true, off: false },
      targeting: { if: [{ "==": [{ var: "email" }, "a@b.c"] }, "on", "off"] },
    },
  },
});

/** Every module reachable from `file` through relative imports and re-exports. */
function importGraph(file: string, seen = new Set<string>()): Map<string, string> {
  const graph = new Map<string, string>();
  const visit = (path: string): void => {
    if (seen.has(path)) return;
    seen.add(path);
    const text = readFileSync(path, "utf8");
    graph.set(path, text);
    for (const m of text.matchAll(/(?:from|import)\s*\(?\s*["'](\.[^"']+)["']/g)) {
      visit(resolve(dirname(path), m[1].replace(/\.js$/, ".ts")));
    }
  };
  visit(file);
  return graph;
}

describe("edge entry", () => {
  it("has no Node built-in in its import graph", () => {
    const graph = graphTexts;
    expect(graph.size).toBeGreaterThan(1);
    for (const [path, text] of graph) {
      expect(text, path).not.toMatch(/["'](node:[^"']*|fs|path|module)["']/);
    }
  });

  it("creates an evaluator from a precompiled module", async () => {
    const { FlagEvaluator } = edgeEntry;
    const module = await WebAssembly.compile(wasmBytes);
    const evaluator = await FlagEvaluator.fromModule(module);
    expect(evaluator.updateState(config).success).toBe(true);

    expect(evaluator.evaluateFlag("static", {})).toMatchObject({ value: true, reason: "STATIC" });
    expect(evaluator.evaluateFlag("targeted", { email: "a@b.c" })).toMatchObject({
      value: true,
      reason: "TARGETING_MATCH",
    });
    expect(evaluator.evaluateFlag("missing", {})).toMatchObject({
      reason: "ERROR",
      errorCode: "FLAG_NOT_FOUND",
    });
    evaluator.dispose();
  });

  it("creates an evaluator from bytes", async () => {
    const { FlagEvaluator } = edgeEntry;
    const evaluator = await FlagEvaluator.fromModule(wasmBytes);
    expect(evaluator.updateState(config).success).toBe(true);
    expect(evaluator.evaluateBoolean("static", {}, false).value).toBe(true);
    evaluator.dispose();
  });

  it("rejects a module of another version", async () => {
    const { FlagEvaluator } = edgeEntry;
    // (module (func (export "alloc")))
    const other = new Uint8Array([
      0, 97, 115, 109, 1, 0, 0, 0, 1, 4, 1, 96, 0, 0, 3, 2, 1, 0, 7, 9, 1, 5, 97, 108, 108, 111,
      99, 0, 0, 10, 4, 1, 2, 0, 11,
    ]);
    await expect(FlagEvaluator.fromModule(other)).rejects.toThrow(/lacks the exports/);
  });

  it("gives the same results as the Node entry", async () => {
    const a = await edgeEntry.FlagEvaluator.fromModule(wasmBytes);
    const b = await nodeEntry.FlagEvaluator.fromModule(wasmBytes);
    a.updateState(config);
    b.updateState(config);
    for (const email of ["a@b.c", "x"]) {
      expect(b.evaluateFlag("targeted", { email })).toEqual(a.evaluateFlag("targeted", { email }));
    }
    a.dispose();
    b.dispose();
  });
});

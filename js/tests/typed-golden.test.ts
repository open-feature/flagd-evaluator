/**
 * The typed methods against tests/fixtures/typed-golden.jsonl (see ARCHITECTURE.md,
 * "Wrapper API Contract"). JavaScript has one number type: it runs the boolean,
 * string, float (evaluateNumber) and object lines and skips the integer lines.
 */
import { describe, it, expect, beforeAll } from "vitest";
import { readFileSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(__dirname, "../..");
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

interface Expected {
  value: unknown;
  variant?: string;
  reason: string;
  errorCode?: string;
  flagMetadata?: Record<string, unknown>;
}
interface Line {
  flag: string;
  type: "boolean" | "string" | "integer" | "float" | "object";
  default: unknown;
  expected: Expected;
}

const [headerText, ...lineTexts] = readFileSync(
  resolve(ROOT, "tests/fixtures/typed-golden.jsonl"),
  "utf8",
)
  .split("\n")
  .filter((l) => l.length > 0);
const header = JSON.parse(headerText) as { path: string };
const lines = lineTexts.map((t) => JSON.parse(t) as Line);

describe("typed golden results", () => {
  let ev: FlagEvaluator;
  beforeAll(async () => {
    ev = await FlagEvaluator.create(WASM_PATH, { permissiveValidation: true });
    const state = ev.updateState(readFileSync(resolve(ROOT, header.path), "utf8"));
    expect(state.success, state.error ?? "").toBe(true);
  });

  const cases = lines.filter((l) => l.type !== "integer");

  it.each(cases.map((l) => [`${l.flag} as ${l.type}`, l] as const))("%s", (_, line) => {
    const d = line.default;
    const got =
      line.type === "boolean"
        ? ev.evaluateBoolean(line.flag, undefined, d as boolean)
        : line.type === "string"
          ? ev.evaluateString(line.flag, undefined, d as string)
          : line.type === "float"
            ? ev.evaluateNumber(line.flag, undefined, d as number)
            : ev.evaluateObject(line.flag, undefined, d as Record<string, unknown>);
    const want = line.expected;
    expect(got.value).toEqual(want.value);
    expect(got.variant ?? null).toBe(want.variant ?? null);
    expect(got.reason).toBe(want.reason);
    expect(got.errorCode ?? null).toBe(want.errorCode ?? null);
    expect(got.flagMetadata ?? {}).toEqual(want.flagMetadata ?? {});
  });

  it("skips only the integer lines", () => {
    expect(cases.length).toBeGreaterThan(0);
    expect(lines.length - cases.length).toBeGreaterThan(0);
  });
});

describe("typed methods: isolation and misuse", () => {
  const cfg = JSON.stringify({
    flags: {
      obj: { state: "ENABLED", variants: { v: { a: { b: 1 } } }, defaultVariant: "v" },
      tobj: {
        state: "ENABLED",
        variants: { v: { a: { b: 1 } }, w: {} },
        defaultVariant: "w",
        targeting: { if: [{ var: "x" }, "v", "w"] },
      },
      nullv: { state: "ENABLED", variants: { on: null }, defaultVariant: "on" },
      tgt: {
        state: "ENABLED",
        variants: { on: true, off: false },
        defaultVariant: "off",
        targeting: { if: [{ var: "x" }, "on", "off"] },
      },
    },
  });
  let ev: FlagEvaluator;
  beforeAll(async () => {
    ev = await FlagEvaluator.create(WASM_PATH, { permissiveValidation: true });
    expect(ev.updateState(cfg).success).toBe(true);
  });

  it.each([
    ["static", "obj", undefined],
    ["targeting", "tobj", { x: true }],
  ])("returns an object copy on the %s path", (_, key, ctx) => {
    const first = ev.evaluateObject(key, ctx, {}) as unknown as { value: { a: { b: number } } };
    first.value.a.b = 99;
    const second = ev.evaluateObject(key, ctx, {}) as unknown as { value: { a: { b: number } } };
    expect(second.value.a.b).toBe(1);
  });

  it("returns the default without a variant for a null value", () => {
    const r = ev.evaluateBoolean("nullv", undefined, true);
    expect(r.value).toBe(true);
    expect(r.reason).toBe("DEFAULT");
    expect(r.variant).toBeUndefined();
  });

  it("throws a TypeError for a key that is not a string", () => {
    for (const key of [null, undefined, 1] as unknown as string[]) {
      expect(() => ev.evaluateFlag(key)).toThrow(TypeError);
      expect(() => ev.evaluateBoolean(key, {}, false)).toThrow(TypeError);
      expect(() => ev.evaluateString(key, {}, "")).toThrow(TypeError);
      expect(() => ev.evaluateNumber(key, {}, 0)).toThrow(TypeError);
      expect(() => ev.evaluateObject(key, {}, {})).toThrow(TypeError);
    }
    expect(ev.evaluateFlag("").errorCode).toBe("FLAG_NOT_FOUND");
  });

  it("gives INVALID_CONTEXT for a BigInt or a cycle, and keeps the instance", () => {
    const before = (ev as unknown as { wasm: object }).wasm;
    expect(ev.evaluateFlag("tgt", { x: 1n }).errorCode).toBe("INVALID_CONTEXT");
    const cyclic: Record<string, unknown> = {};
    cyclic.x = cyclic;
    expect(ev.evaluateFlag("tgt", cyclic).errorCode).toBe("INVALID_CONTEXT");
    expect((ev as unknown as { wasm: object }).wasm).toBe(before);
    expect(ev.evaluateBoolean("tgt", { x: true }, false).value).toBe(true);
  });

  it("throws from every typed method after dispose", async () => {
    const d = await FlagEvaluator.create(WASM_PATH);
    d.dispose();
    expect(() => d.evaluateBoolean("a", {}, false)).toThrow(/disposed/);
    expect(() => d.evaluateString("a", {}, "")).toThrow(/disposed/);
    expect(() => d.evaluateNumber("a", {}, 0)).toThrow(/disposed/);
    expect(() => d.evaluateObject("a", {}, {})).toThrow(/disposed/);
  });
});

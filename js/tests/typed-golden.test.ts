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

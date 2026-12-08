/**
 * Parity of the binary evaluation result with the JSON result.
 *
 * Every flag of every testbed flag file (plus tests/fixtures/binary-result-edge-flags.json)
 * is evaluated against every context in tests/fixtures/binary-result-contexts.json by two
 * evaluators: one on the binary result path, one forced onto the JSON path. The results must
 * serialize to the same JSON (key order included); only flagMetadata is compared with sorted
 * keys, as the core serializes it from a hash map in no fixed order.
 */
import { describe, it, expect, beforeAll } from "vitest";
import { readFileSync, readdirSync } from "node:fs";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { FlagEvaluator } from "../src/evaluator.js";
import type { EvaluationResult } from "../src/evaluator.js";
import {
  decodeBinaryResult,
  buildBinaryTable,
  HAS_MESSAGE,
  NO_VARIANT,
} from "../src/binary-result.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const ROOT = resolve(__dirname, "../..");
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

function configs(): [string, string][] {
  const flagsDir = resolve(ROOT, "testbed/flags");
  const files = readdirSync(flagsDir)
    .filter((f) => f.endsWith(".json"))
    .sort()
    .map((f) => resolve(flagsDir, f));
  files.push(resolve(ROOT, "testbed/evaluator/flags/testkit-flags.json"));
  files.push(resolve(ROOT, "tests/fixtures/binary-result-edge-flags.json"));
  return files.map((f) => [f.slice(ROOT.length + 1), readFileSync(f, "utf8")]);
}

const CONTEXTS: (Record<string, unknown> | undefined)[] = [
  undefined,
  ...(JSON.parse(
    readFileSync(resolve(ROOT, "tests/fixtures/binary-result-contexts.json"), "utf8"),
  ) as Record<string, unknown>[]),
];

function sortKeys(value: unknown): unknown {
  if (value === null || typeof value !== "object") return value;
  if (Array.isArray(value)) return value.map(sortKeys);
  const out: Record<string, unknown> = {};
  for (const key of Object.keys(value).sort()) {
    out[key] = sortKeys((value as Record<string, unknown>)[key]);
  }
  return out;
}

/** The result as JSON text, with flagMetadata keys sorted. */
function canonical(result: EvaluationResult): string {
  const copy: Record<string, unknown> = { ...result };
  if (copy.flagMetadata !== undefined) copy.flagMetadata = sortKeys(copy.flagMetadata);
  return JSON.stringify(copy);
}

describe("binary evaluation result", () => {
  let binary: FlagEvaluator;
  let json: FlagEvaluator;

  beforeAll(async () => {
    binary = await FlagEvaluator.create(WASM_PATH, { permissiveValidation: true });
    json = await FlagEvaluator.create(WASM_PATH, {
      permissiveValidation: true,
      binaryResult: false,
    });
  });

  it("is used when the module has the exports", () => {
    expect((binary as unknown as { hasBinaryResult: boolean }).hasBinaryResult).toBe(true);
    expect((json as unknown as { hasBinaryResult: boolean }).hasBinaryResult).toBe(false);
  });

  it("matches the JSON result for every testbed flag and context", () => {
    const outcomes = new Set<string>();
    let checked = 0;
    for (const [name, config] of configs()) {
      const a = binary.updateState(config);
      const b = json.updateState(config);
      expect(a.success, `${name}: ${a.error}`).toBe(true);
      expect(sortKeys(a.flagIndices)).toEqual(sortKeys(b.flagIndices));
      const keys = Object.keys(JSON.parse(config).flags);
      for (const key of [...keys, "no-such-flag"]) {
        for (const context of CONTEXTS) {
          const fromBinary = binary.evaluateFlag(key, context);
          const fromJson = json.evaluateFlag(key, context);
          expect(canonical(fromBinary), `${name} ${key} ${JSON.stringify(context)}`).toBe(
            canonical(fromJson),
          );
          outcomes.add(`${fromJson.reason}/${fromJson.errorCode}/${fromJson.variant !== undefined}`);
          checked++;
        }
      }
    }
    for (const expected of [
      "STATIC/undefined/true",
      "DEFAULT/undefined/true",
      "DEFAULT/undefined/false",
      "TARGETING_MATCH/undefined/true",
      "DISABLED/FLAG_NOT_FOUND/false",
      "ERROR/PARSE_ERROR/false",
      "ERROR/GENERAL/false",
      "FLAG_NOT_FOUND/FLAG_NOT_FOUND/false",
    ]) {
      expect(outcomes, expected).toContain(expected);
    }
    expect(checked).toBeGreaterThan(1000);
  });

  it("hands out fresh object values and metadata, like the JSON path", () => {
    const config = readFileSync(
      resolve(ROOT, "tests/fixtures/binary-result-edge-flags.json"),
      "utf8",
    );
    binary.updateState(config);
    const first = binary.evaluateFlag("objects-and-metadata", { color: "blue" });
    expect(first.variant).toBe("neg");
    const objectResult = binary.evaluateFlag("objects-and-metadata", { tier: "premium" });
    expect(objectResult.value).toEqual([1, 2, 3]);
    (objectResult.value as number[]).push(4);
    objectResult.flagMetadata!.owner = "mutated";
    const again = binary.evaluateFlag("objects-and-metadata", { tier: "premium" });
    expect(again.value).toEqual([1, 2, 3]);
    expect(again.flagMetadata!.owner).toBe("b");
  });

  it("decodes the documented bit layout", () => {
    const table = buildBinaryTable([
      { key: "f", variants: [["off", false], ["on", { a: 1 }]], flagMetadata: { team: "x" } },
    ]);
    const message = () => "boom";
    expect(decodeBinaryResult(1 | (2 << 24), table[0], message)).toEqual({
      value: { a: 1 },
      variant: "on",
      reason: "TARGETING_MATCH",
      flagMetadata: { team: "x" },
    });
    expect(decodeBinaryResult(NO_VARIANT | (1 << 24), table[0], message)).toEqual({
      value: null,
      reason: "DEFAULT",
      flagMetadata: { team: "x" },
    });
    expect(
      decodeBinaryResult(NO_VARIANT | (4 << 24) | (2 << 27) | HAS_MESSAGE, table[0], message),
    ).toEqual({ value: null, reason: "ERROR", errorCode: "PARSE_ERROR", errorMessage: "boom" });
    expect(decodeBinaryResult(0x07ffffff, table[0], message)).toBeUndefined(); // CACHE_MISS
    expect(decodeBinaryResult(5, table[0], message)).toBeUndefined(); // index past the table
  });
});

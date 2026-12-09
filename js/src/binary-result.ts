/**
 * Binary evaluation result (see "Binary Evaluation Result" in ARCHITECTURE.md).
 *
 * `evaluate_by_index_bin` returns one non-negative i32 instead of a JSON
 * result; the host rebuilds the result from it and the variant table that
 * `variant_table` returns once per `update_state`.
 */
import type { EvaluationResult } from "./types.js";

/** Bits 0–23: the variant index. */
export const VARIANT_MASK = 0xffffff;
/** Variant index meaning "no variant" (value null, no variant). */
export const NO_VARIANT = 0xffffff;
/** Bits 24–26: the reason. */
export const REASON_SHIFT = 24;
/** Bits 27–29: the error code. */
export const ERROR_SHIFT = 27;
export const FIELD_MASK = 0x7;
/**
 * Bit 30: the result has a message (`binary_result_message`): the error
 * message with an error code, the `resolve` extras without one.
 */
export const HAS_MESSAGE = 1 << 30;

/** Reason codes 0–5; 6 is unassigned, 7 is not a reason (CACHE_MISS). */
export const REASONS: readonly (string | undefined)[] = [
  "STATIC",
  "DEFAULT",
  "TARGETING_MATCH",
  "DISABLED",
  "ERROR",
  "FALLBACK",
  undefined,
  undefined,
];

/** Error codes 1–4; 0 is "no error", 5–7 are unassigned. */
export const ERROR_CODES: readonly (string | undefined)[] = [
  undefined,
  "FLAG_NOT_FOUND",
  "PARSE_ERROR",
  "TYPE_MISMATCH",
  "GENERAL",
  undefined,
  undefined,
  undefined,
];

/** Reasons whose results carry the flag's table metadata. */
const METADATA_REASONS = new Set(["STATIC", "DEFAULT", "TARGETING_MATCH", "DISABLED", "FALLBACK"]);

/**
 * The reason the wrapper reports for a core reason: the core's FALLBACK (no
 * variant, the caller's code default applies) is reported as DEFAULT, as the
 * JS flagd providers report it; every other reason as is. Applies to the base
 * reason of the code only, never to a `resolve` rule's reason.
 */
export function publicReason(reason: string): string {
  return reason === "FALLBACK" ? "DEFAULT" : reason;
}

/** One entry of the `variant_table` export's JSON array. */
export interface VariantTableEntry {
  key: string;
  variants: [string, unknown][];
  flagMetadata?: Record<string, unknown>;
}

/**
 * A flag's variant table, ready to build results. Object and array values
 * are deep-copied per result, as the JSON path hands out a fresh object per
 * evaluation: callers may mutate results without corrupting the table.
 */
export interface BinaryFlag {
  names: string[];
  values: unknown[];
  /** True per variant whose value is an object or array (needs a copy). */
  copy: boolean[];
  flagMetadata: Record<string, unknown> | undefined;
}

export function buildBinaryTable(entries: VariantTableEntry[]): BinaryFlag[] {
  return entries.map((entry) => ({
    names: entry.variants.map(([name]) => name),
    values: entry.variants.map(([, value]) => value),
    copy: entry.variants.map(([, value]) => value !== null && typeof value === "object"),
    flagMetadata: entry.flagMetadata,
  }));
}

/** Deep copy of a JSON value (objects, arrays and primitives only). */
export function cloneJson(value: unknown): unknown {
  if (value === null || typeof value !== "object") return value;
  if (Array.isArray(value)) {
    const out = new Array(value.length);
    for (let i = 0; i < value.length; i++) out[i] = cloneJson(value[i]);
    return out;
  }
  const out: Record<string, unknown> = {};
  for (const key in value as Record<string, unknown>) {
    out[key] = cloneJson((value as Record<string, unknown>)[key]);
  }
  return out;
}

/** The extras of a `resolve` result: `{"reason"?, "metadata"?}`. */
interface ResolveExtras {
  reason?: unknown;
  metadata?: unknown;
}

/**
 * Rebuilds the result a code stands for. `readMessage` is called only when
 * the code has a message. Returns `undefined` for a code that doesn't fit
 * the layout or the table, or extras that aren't the documented JSON (the
 * caller then uses the JSON path).
 *
 * A message without an error code is the extras of a `resolve` result: its
 * reason replaces the reported reason as is, and its metadata is merged over
 * a copy of the table's.
 */
export function decodeBinaryResult(
  code: number,
  flag: BinaryFlag,
  readMessage: () => string,
): EvaluationResult | undefined {
  if (code < 0) return undefined;
  const reason = REASONS[(code >>> REASON_SHIFT) & FIELD_MASK];
  if (reason === undefined) return undefined;
  const errorBits = (code >>> ERROR_SHIFT) & FIELD_MASK;
  const errorCode = ERROR_CODES[errorBits];
  if (errorBits !== 0 && errorCode === undefined) return undefined;
  const index = code & VARIANT_MASK;

  // Properties in the order of the JSON result.
  let result: EvaluationResult;
  if (index === NO_VARIANT) {
    result = { value: null, reason: publicReason(reason) };
  } else {
    if (index >= flag.names.length) return undefined;
    const value = flag.copy[index] ? cloneJson(flag.values[index]) : flag.values[index];
    result = { value, variant: flag.names[index], reason: publicReason(reason) };
  }
  if (errorCode !== undefined) result.errorCode = errorCode;
  let extras: ResolveExtras | undefined;
  if ((code & HAS_MESSAGE) !== 0) {
    if (errorCode !== undefined) {
      result.errorMessage = readMessage();
    } else {
      try {
        extras = JSON.parse(readMessage()) as ResolveExtras;
      } catch {
        return undefined;
      }
      if (extras === null || typeof extras !== "object") return undefined;
    }
  }
  if (flag.flagMetadata !== undefined && METADATA_REASONS.has(reason)) {
    result.flagMetadata = cloneJson(flag.flagMetadata) as Record<string, unknown>;
  }
  if (extras !== undefined) {
    if (extras.reason !== undefined) {
      if (typeof extras.reason !== "string") return undefined;
      result.reason = extras.reason;
    }
    if (extras.metadata !== undefined) {
      if (extras.metadata === null || typeof extras.metadata !== "object") return undefined;
      result.flagMetadata = { ...result.flagMetadata, ...(extras.metadata as Record<string, unknown>) };
    }
  }
  return result;
}

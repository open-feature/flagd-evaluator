/** True if `obj` has no own enumerable string keys, without allocating a key array. */
function isEmpty(obj: Record<string, unknown>): boolean {
  for (const key in obj) {
    if (Object.hasOwn(obj, key)) return false;
  }
  return true;
}

/** Serialize full context with $flagd enrichment. */
export function serializeContext(
  context: Record<string, unknown> | undefined,
  flagKey: string,
): string {
  if (!context || isEmpty(context)) {
    return JSON.stringify({
      targetingKey: "",
      $flagd: { flagKey, timestamp: Math.floor(Date.now() / 1000) },
    });
  }

  const enriched: Record<string, unknown> = { ...context };
  // An undefined targetingKey is an unset one: JSON.stringify would drop it.
  if (enriched.targetingKey === undefined) {
    enriched.targetingKey = "";
  }
  enriched.$flagd = { flagKey, timestamp: Math.floor(Date.now() / 1000) };
  return JSON.stringify(enriched);
}

/** Serialize only the required context keys + targetingKey + $flagd. */
export function serializeFilteredContext(
  context: Record<string, unknown> | undefined,
  requiredKeys: Set<string>,
  flagKey: string,
): string {
  const filtered: Record<string, unknown> = {};

  if (context) {
    for (const key of requiredKeys) {
      if (
        key === "targetingKey" ||
        key === "$flagd.flagKey" ||
        key === "$flagd.timestamp"
      ) {
        continue; // handled separately
      }
      if (key in context) {
        filtered[key] = context[key];
      }
    }
  }

  // An undefined targetingKey is an unset one: JSON.stringify would drop it,
  // and the core doesn't enrich a context that has $flagd (the index path),
  // so rules would see no targetingKey instead of "".
  const targetingKey = context?.targetingKey;
  filtered.targetingKey = targetingKey === undefined ? "" : targetingKey;
  filtered.$flagd = { flagKey, timestamp: Math.floor(Date.now() / 1000) };
  return JSON.stringify(filtered);
}

/**
 * The context for the `_ts` exports (prototype, #135): filtered to the
 * required keys when given, **without** `$flagd` and without a default
 * `targetingKey`. The core adds both (replacing a caller's `$flagd`), with
 * the timestamp passed as an argument. An empty or missing context is sent
 * as none (empty string).
 */
export function serializeContextNoFlagd(
  context: Record<string, unknown> | undefined,
  requiredKeys: Set<string> | undefined,
): string {
  if (!context) return "";
  if (!requiredKeys) return JSON.stringify(context);
  const filtered: Record<string, unknown> = {};
  for (const key of requiredKeys) {
    if (key in context) filtered[key] = context[key];
  }
  return JSON.stringify(filtered);
}

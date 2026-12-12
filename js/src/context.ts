/** True if `obj` has no own enumerable string keys, without allocating a key array. */
function isEmpty(obj: Record<string, unknown>): boolean {
  for (const key in obj) {
    if (Object.hasOwn(obj, key)) return false;
  }
  return true;
}

// The core enriches every context itself: it adds `$flagd.flagKey` and
// `$flagd.timestamp` (the timestamp is an argument of the evaluation export),
// replacing a caller's `$flagd`. It adds no default `targetingKey`: an unset
// (undefined) one is dropped by JSON.stringify and stays absent, as in flagd.
// The host only serializes.

/** Serialize the full context; empty or missing: no context (""). */
export function serializeContext(
  context: Record<string, unknown> | undefined,
): string {
  if (!context || isEmpty(context)) return "";
  return JSON.stringify(context);
}

/** Serialize only the flag's required context keys. */
export function serializeFilteredContext(
  context: Record<string, unknown> | undefined,
  requiredKeys: Set<string>,
): string {
  if (!context) return "";
  const filtered: Record<string, unknown> = {};
  for (const key of requiredKeys) {
    if (key in context) {
      filtered[key] = context[key];
    }
  }
  return JSON.stringify(filtered);
}

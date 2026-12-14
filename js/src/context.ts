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

/** The most keys a plan walks without an index: a smaller context costs as much to walk. */
export const SMALL_PLAN = 8;

/**
 * A flag's required context keys, in the order they are sent. Plans of more
 * than {@link SMALL_PLAN} keys also hold each key's position, so a context
 * with fewer keys than the plan is walked instead of the plan (#343).
 */
export class ContextPlan extends Set<string> {
  /** The keys in order (the set's own order). */
  readonly order: string[];
  readonly index: Map<string, number> | undefined;

  constructor(keys: Iterable<string>) {
    super(keys);
    this.order = [...this];
    this.index = this.order.length > SMALL_PLAN ? new Map(this.order.map((k, i) => [k, i])) : undefined;
  }
}

/** Serialize only the flag's required context keys. */
export function serializeFilteredContext(
  context: Record<string, unknown> | undefined,
  requiredKeys: Set<string>,
): string {
  if (!context) return "";
  const filtered: Record<string, unknown> = {};
  const index = requiredKeys instanceof ContextPlan ? requiredKeys.index : undefined;
  const proto = index && Object.getPrototypeOf(context);
  if (index && (proto === Object.prototype || proto === null)) {
    // Walk the smaller side (#343): a rule may read thousands of keys of a
    // context that has two. Only for a plain object, whose keys `in` finds
    // are its own ones plus Object.prototype's members (functions, and
    // __proto__), which JSON.stringify leaves out; the positions of its own
    // keys, sorted, build the same object as the plan walk below.
    const own = Object.getOwnPropertyNames(context);
    const keys = (requiredKeys as ContextPlan).order;
    if (own.length < keys.length) {
      const found: number[] = [];
      for (const key of own) {
        const i = index.get(key);
        if (i !== undefined) found.push(i);
      }
      found.sort((a, b) => a - b);
      for (const i of found) filtered[keys[i]] = context[keys[i]];
      return JSON.stringify(filtered);
    }
  }
  for (const key of requiredKeys) {
    if (key in context) {
      filtered[key] = context[key];
    }
  }
  return JSON.stringify(filtered);
}

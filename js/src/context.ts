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

/**
 * The fewest plan keys for which the context is ever walked instead of the
 * plan (#343): under it, the plan walk costs well under a microsecond.
 */
export const MIN_WALK_PLAN = 32;

/**
 * Walk the context when it has at most 1/CONTEXT_WALK_FACTOR of the plan's
 * keys (#343): each context key costs a Set lookup like each plan key, plus
 * the own-key list and a sort (see benchmarks/context-walk.ts).
 */
export const CONTEXT_WALK_FACTOR = 4;

/**
 * A flag's required context keys, in the order they are sent (the module's,
 * sorted). `sorted` says a context much smaller than the plan can be walked
 * instead (#343): the keys found, sorted, are in plan order. Nothing is kept
 * per key beyond the set itself.
 */
export class ContextPlan extends Set<string> {
  readonly sorted: boolean;

  constructor(keys: Iterable<string>) {
    super(keys);
    let sorted = this.size >= MIN_WALK_PLAN;
    if (sorted) {
      let prev: string | undefined;
      for (const key of this) {
        // Default sort order: UTF-16 code units, what Array.prototype.sort uses.
        if (prev !== undefined && !(prev < key)) {
          sorted = false;
          break;
        }
        prev = key;
      }
    }
    this.sorted = sorted;
  }
}

/** Serialize only the flag's required context keys. */
export function serializeFilteredContext(
  context: Record<string, unknown> | undefined,
  requiredKeys: Set<string>,
): string {
  if (!context) return "";
  if (requiredKeys instanceof ContextPlan && requiredKeys.sorted) {
    const proto = Object.getPrototypeOf(context);
    if (proto === Object.prototype || proto === null) {
      // The own-key list is the only way to a plain object's size, so a
      // large context costs one array of its keys before the plan walk is
      // taken anyway. That only happens for plans of MIN_WALK_PLAN keys or
      // more, where the plan walk costs far more than the list.
      const own = Object.getOwnPropertyNames(context);
      if (own.length * CONTEXT_WALK_FACTOR <= requiredKeys.size) {
        return serializeContextWalk(context, own, requiredKeys);
      }
    }
  }
  return serializePlanWalk(context, requiredKeys);
}

/** The filtered context, looking up each plan key in the context. */
export function serializePlanWalk(context: Record<string, unknown>, requiredKeys: Set<string>): string {
  const filtered: Record<string, unknown> = {};
  for (const key of requiredKeys) {
    if (key in context) {
      filtered[key] = context[key];
    }
  }
  return JSON.stringify(filtered);
}

/**
 * The same document as {@link serializePlanWalk}, walking the context's own
 * keys `own` (#343): a rule may read thousands of keys of a context that has
 * two. The keys found, sorted, are in plan order (the plan must be sorted).
 *
 * Only for a plain object (`Object.prototype` or null prototype): the keys
 * `in` finds beyond its own are then Object.prototype's members, functions
 * and `__proto__`, which JSON.stringify leaves out. Two cases still differ,
 * and are not supported contexts: a Proxy whose `has` and `ownKeys` traps
 * disagree, and a polluted Object.prototype (an enumerable data property
 * added to it), whose inherited key the plan walk sends and this walk does
 * not.
 */
export function serializeContextWalk(
  context: Record<string, unknown>,
  own: string[],
  requiredKeys: Set<string>,
): string {
  const found: string[] = [];
  for (const key of own) {
    if (requiredKeys.has(key)) found.push(key);
  }
  found.sort();
  const filtered: Record<string, unknown> = {};
  for (const key of found) filtered[key] = context[key];
  return JSON.stringify(filtered);
}

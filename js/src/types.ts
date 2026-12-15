/** Result of evaluating a single feature flag. */
export interface EvaluationResult<T = unknown> {
  value: T;
  variant?: string;
  /**
   * STATIC, DEFAULT, TARGETING_MATCH, DISABLED or ERROR (with `errorCode`,
   * e.g. FLAG_NOT_FOUND for an unknown flag). A flag without a default
   * variant whose targeting (if any) selects none resolves with DEFAULT,
   * value `null` and no variant: the caller's code default applies.
   */
  reason: string;
  errorCode?: string;
  errorMessage?: string;
  flagMetadata?: Record<string, unknown>;
}

/**
 * Result of updateState(): whether the configuration was accepted, the error
 * message when it was not (null on success), and the keys of the flags added,
 * removed or changed (empty when rejected). The flag-set metadata is read with
 * getFlagSetMetadata().
 */
export interface UpdateStateResult {
  success: boolean;
  error: string | null;
  changedFlags: string[];
}

/**
 * How updateState() validates a configuration against the flagd schema:
 * `strict` (the default) validates during the load and rejects an invalid
 * configuration; `permissive` loads without validation and validates in the
 * background, reporting errors to `onValidationWarnings`; `off` does not
 * validate (for configurations validated upstream).
 */
export type ValidationMode = "strict" | "permissive" | "off";

/** One schema error of a configuration: the JSON pointer of the value and the message. */
export interface ValidationError {
  path: string;
  message: string;
}

/** The schema errors the background validation of `permissive` mode found in a loaded configuration. */
export interface ValidationWarnings {
  errors: ValidationError[];
}

/**
 * The module's load_flags_since output: success or the rejection's error, and
 * one entry per flag in index order (a flag's index is its position).
 * Internal: not exported from the package.
 */
export interface LoadFlagsResponse {
  success: boolean;
  error?: string;
  flags?: LoadedFlag[];
  flagSetMetadata?: Record<string, unknown>;
  /**
   * The reuse token record of each of `flags`, taken with take_load_tokens
   * (set by the host, not part of the JSON; empty: none can be reused).
   */
  records?: Uint8Array;
  /**
   * After an incremental load, what it loaded (take_load_reduced, #362): the
   * changed and new flags and every non-flag member, as JSON (set by the
   * host, not part of the JSON). Absent after a whole load.
   */
  reduced?: Uint8Array;
  /**
   * An incremental load (#330): `flags` are the loaded flags only, the flags
   * held at the `stale` indices are not kept, `at` is the index of each of
   * `flags` and `count` the number of flags; the kept flags take the other
   * indices, in their order.
   */
  incremental?: boolean;
  stale?: number[];
  at?: number[];
  count?: number;
  /** Not loaded: the load could not be incremental; load the whole configuration in a fresh instance. */
  reload?: boolean;
}

/** One flag of a load_flags response. */
export interface LoadedFlag {
  key: string;
  /** The flag's definition hash: changedFlags compares it with the previous configuration's. */
  hash: string;
  /** The variants, in the order binary results number them. */
  variants: [string, unknown][];
  flagMetadata?: Record<string, unknown>;
  /** The result of a static or disabled flag, answered on the host. */
  preEvaluated?: EvaluationResult;
  /** The context keys the flag's rules read. */
  requiredContextKeys?: string[];
  /**
   * The flag reads the keys of the entry at this position of `flags`, which
   * lists them: each distinct list is written once (#365).
   */
  requiredContextKeysOf?: number;
}

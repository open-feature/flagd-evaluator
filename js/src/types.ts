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
 * The module's update_state output: the public fields plus the data the host
 * builds its caches from. Internal: not exported from the package.
 */
export interface UpdateStateResponse {
  success: boolean;
  error?: string;
  changedFlags?: string[];
  preEvaluated?: Record<string, EvaluationResult>;
  requiredContextKeys?: Record<string, string[]>;
  flagIndices?: Record<string, number>;
  flagSetMetadata?: Record<string, unknown>;
}

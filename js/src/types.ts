/** Result of evaluating a single feature flag. */
export interface EvaluationResult {
  value: unknown;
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

/** Result of updating flag state via WASM. */
export interface UpdateStateResult {
  success: boolean;
  error?: string;
  changedFlags?: string[];
  preEvaluated?: Record<string, EvaluationResult>;
  requiredContextKeys?: Record<string, string[]>;
  flagIndices?: Record<string, number>;
  flagSetMetadata?: Record<string, unknown>;
}

/** Host-side cache built from UpdateStateResult. */
export interface CacheSnapshot {
  preEvaluated: Map<string, EvaluationResult>;
  requiredContextKeys: Map<string, Set<string>>;
  flagIndices: Map<string, number>;
  flagSetMetadata: Record<string, unknown>;
  /** The metadata of an unknown flag's result (FLAG_NOT_FOUND): flagSetMetadata without `$` keys. */
  notFoundMetadata: Record<string, unknown> | undefined;
}

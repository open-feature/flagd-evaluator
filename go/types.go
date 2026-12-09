package evaluator

import "time"

// EvaluationResult contains the result of a flag evaluation.
type EvaluationResult struct {
	Value        interface{}            `json:"value"`
	Variant      string                 `json:"variant,omitempty"`
	Reason       string                 `json:"reason"`
	ErrorCode    string                 `json:"errorCode,omitempty"`
	ErrorMessage string                 `json:"errorMessage,omitempty"`
	FlagMetadata map[string]interface{} `json:"flagMetadata,omitempty"`
}

// IsError returns true if the evaluation resulted in an error.
func (r *EvaluationResult) IsError() bool {
	return r.ErrorCode != ""
}

// UpdateStateResult contains the result of updating flag state.
type UpdateStateResult struct {
	Success             bool                         `json:"success"`
	Error               string                       `json:"error,omitempty"`
	ChangedFlags        []string                     `json:"changedFlags,omitempty"`
	PreEvaluated        map[string]*EvaluationResult `json:"preEvaluated,omitempty"`
	RequiredContextKeys map[string][]string          `json:"requiredContextKeys,omitempty"`
	FlagIndices         map[string]uint32            `json:"flagIndices,omitempty"`
	FlagSetMetadata     map[string]interface{}       `json:"flagSetMetadata,omitempty"`
}

// Option configures a FlagEvaluator.
type Option func(*evaluatorConfig)

type evaluatorConfig struct {
	permissiveValidation bool
	poolMin              int
	poolMax              int
	idleTimeout          time.Duration
	clock                func() int64 // pool clock, monotonic nanoseconds (tests)
	evaluationTimeout    time.Duration
	compileCache         bool
	compileCacheLimit    int
}

// WithPermissiveValidation configures the evaluator to accept invalid flag
// configurations with warnings instead of rejecting them.
func WithPermissiveValidation() Option {
	return func(c *evaluatorConfig) {
		c.permissiveValidation = true
	}
}

// WithPoolMin sets the number of WASM instances the pool starts with and
// shrinks back to (default 2). Instances beyond the first are spawned by
// copying the first one's memory.
func WithPoolMin(n int) Option {
	return func(c *evaluatorConfig) {
		c.poolMin = n
	}
}

// WithPoolMax sets the largest number of WASM instances (default 4, at least
// the minimum): the limit of targeting evaluations running in parallel. The
// pool grows only under sustained contention, when a caller has waited 50 µs
// for an instance.
func WithPoolMax(n int) Option {
	return func(c *evaluatorConfig) {
		c.poolMax = n
	}
}

// WithIdleTimeout sets how long an instance may stay idle before the pool
// retires it, down to the minimum (default 60 s; checked lazily when
// instances are returned). A negative value disables shrinking.
func WithIdleTimeout(d time.Duration) Option {
	return func(c *evaluatorConfig) {
		c.idleTimeout = d
	}
}

// WithEvaluationTimeout sets a per-call deadline for WASM evaluation.
// If a single EvaluateFlag call exceeds this duration, it is cancelled and
// returns an error. This prevents goroutines from hanging indefinitely inside
// the wazero interpreter under GC pressure or resource contention.
// A value of 0 (the default) disables the per-call timeout.
func WithEvaluationTimeout(d time.Duration) Option {
	return func(c *evaluatorConfig) {
		c.evaluationTimeout = d
	}
}

// Evaluation reasons
const (
	ReasonStatic         = "STATIC"
	ReasonDefault        = "DEFAULT"
	ReasonTargetingMatch = "TARGETING_MATCH"
	ReasonDisabled       = "DISABLED"
	ReasonError          = "ERROR"
	// ReasonFallback is the core's reason when no variant could be determined
	// (no default variant, and targeting, if any, selected none): no value, no
	// variant, the caller's default applies. The evaluator's results report it
	// as ReasonDefault (publicReason); only the flagd-api methods return it, as
	// the flagd-api's ReasonFallback (github.com/open-feature/flagd/api).
	ReasonFallback = "FALLBACK"
)

// publicReason is the reason the evaluator's results report for a core
// reason: FALLBACK as DEFAULT (no value, no variant), every other as is.
func publicReason(reason string) string {
	if reason == ReasonFallback {
		return ReasonDefault
	}
	return reason
}

// Error codes
const (
	ErrorFlagNotFound = "FLAG_NOT_FOUND"
	ErrorParseError   = "PARSE_ERROR"
	ErrorTypeMismatch = "TYPE_MISMATCH"
	ErrorGeneral      = "GENERAL"
)

package evaluator

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/tetratelabs/wazero"
)

// EvaluationResult contains the result of a flag evaluation.
type EvaluationResult struct {
	Value        interface{}            `json:"value"`
	Variant      string                 `json:"variant,omitempty"`
	Reason       string                 `json:"reason"`
	ErrorCode    string                 `json:"errorCode,omitempty"`
	ErrorMessage string                 `json:"errorMessage,omitempty"`
	FlagMetadata map[string]interface{} `json:"flagMetadata,omitempty"`

	// ruleReason is set when Reason is a targeting rule's own reason (the
	// resolve operator), passed through as is: a reason that never changes
	// the outcome, even when spelled like a standard one.
	ruleReason bool

	// exactInt is Value as an int64 when Value is a JSON integer beyond
	// ±2^53, which the float64 Value cannot hold exactly (hasExactInt):
	// ResolveIntValue returns it, so integers convert losslessly.
	exactInt    int64
	hasExactInt bool
}

// exactInteger parses a JSON value that is an integer beyond ±2^53 (an
// integer a float64 may not hold exactly) and fits an int64.
func exactInteger(raw []byte) (int64, bool) {
	n, err := strconv.ParseInt(string(bytes.TrimSpace(raw)), 10, 64)
	if err != nil || (n >= -(1<<53) && n <= 1<<53) {
		return 0, false
	}
	return n, true
}

// preEvaluatedResult is a pre-evaluated result of the module's update
// output, decoded with the exact integer of its value.
type preEvaluatedResult struct {
	EvaluationResult
}

func (p *preEvaluatedResult) UnmarshalJSON(b []byte) error {
	type plain EvaluationResult // without this method
	if err := json.Unmarshal(b, (*plain)(&p.EvaluationResult)); err != nil {
		return err
	}
	// Only an integral number beyond ±2^53 may have lost digits: decode
	// the raw value for those alone (most results are not).
	if f, ok := p.Value.(float64); !ok || math.Abs(f) <= 1<<53 || f != math.Trunc(f) {
		return nil
	}
	var raw struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	p.exactInt, p.hasExactInt = exactInteger(raw.Value)
	return nil
}

// IsError returns true if the evaluation resulted in an error.
func (r *EvaluationResult) IsError() bool {
	return r.ErrorCode != ""
}

// UpdateStateResult is the result of UpdateState: whether the configuration
// was accepted, the error message when it was not, and the keys of the flags
// added, removed or changed. ChangedFlags is never nil (empty on failure).
// The flag-set metadata is read with FlagSetMetadata.
type UpdateStateResult struct {
	Success      bool     `json:"success"`
	Error        string   `json:"error,omitempty"`
	ChangedFlags []string `json:"changedFlags"`
}

// updateResponse is the module's update_state output: the public result plus
// the data the host builds its caches from (pre-evaluated results, context
// keys per flag, flag indices, flag-set metadata). It never leaves the package.
type updateResponse struct {
	Success             bool                           `json:"success"`
	Error               string                         `json:"error,omitempty"`
	ChangedFlags        []string                       `json:"changedFlags,omitempty"`
	PreEvaluated        map[string]*preEvaluatedResult `json:"preEvaluated,omitempty"`
	RequiredContextKeys map[string][]string            `json:"requiredContextKeys,omitempty"`
	FlagIndices         map[string]uint32              `json:"flagIndices,omitempty"`
	FlagSetMetadata     map[string]interface{}         `json:"flagSetMetadata,omitempty"`
}

// public returns the caller's result: changed flags as a new, non-nil slice.
func (r *updateResponse) public() *UpdateStateResult {
	changed := make([]string, len(r.ChangedFlags))
	copy(changed, r.ChangedFlags)
	return &UpdateStateResult{Success: r.Success, Error: r.Error, ChangedFlags: changed}
}

// Option configures a FlagEvaluator.
type Option func(*evaluatorConfig)

type evaluatorConfig struct {
	permissiveValidation bool
	poolMin              int
	poolMax              int
	idleTimeout          time.Duration
	clock                func() int64 // pool clock, monotonic nanoseconds (tests)
	compileCache         bool
	compileCacheLimit    int
	compilationCache     wazero.CompilationCache
	noCompilationCache   bool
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

// WithPoolMax sets the largest number of WASM instances: the limit of
// targeting evaluations running in parallel. The default is
// runtime.GOMAXPROCS(0) read at construction (at least the minimum), which
// respects container CPU limits and user settings. The pool grows only under
// sustained contention, when a caller has waited 50 µs for an instance.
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

// WithCompilationCache compiles the WASM module through c instead of the
// process-wide in-memory cache that evaluators share by default. Use it to
// keep compiled code on disk across process restarts, in a directory only
// the current user can write: wazero runs the machine code it finds there
// as is, so a directory another user can write (such as one in os.TempDir)
// lets them run code in the process.
//
//	base, err := os.UserCacheDir()
//	cache, err := wazero.NewCompilationCacheWithDir(filepath.Join(base, "flagd-evaluator"))
//	e, err := evaluator.NewFlagEvaluator(evaluator.WithCompilationCache(cache))
//
// The cache only saves time: if compiling through c fails (an I/O error, a
// corrupt entry, c closed), the evaluator uses the shared in-memory cache
// instead. The caller owns c and closes it after every evaluator using it
// is closed; an evaluator whose cache is closed early moves to the shared
// cache the next time it creates an instance (an update or pool growth),
// at the cost of at most one compilation. A nil c keeps the default.
func WithCompilationCache(c wazero.CompilationCache) Option {
	return func(cfg *evaluatorConfig) {
		cfg.compilationCache = c
		cfg.noCompilationCache = false
	}
}

// WithoutCompilationCache gives the evaluator its own compilation of the WASM
// module, freed by Close, instead of sharing compiled code with other
// evaluators. Construction then takes the full compile time (about a second)
// every time.
func WithoutCompilationCache() Option {
	return func(cfg *evaluatorConfig) {
		cfg.compilationCache = nil
		cfg.noCompilationCache = true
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
	ErrorFlagNotFound   = "FLAG_NOT_FOUND"
	ErrorParseError     = "PARSE_ERROR"
	ErrorTypeMismatch   = "TYPE_MISMATCH"
	ErrorGeneral        = "GENERAL"
	ErrorInvalidContext = "INVALID_CONTEXT"
)

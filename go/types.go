package evaluator

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// updateResponse is what the host builds a generation's caches from: the
// public result plus pre-evaluated results, context keys per flag, flag
// indices and flag-set metadata. prepare_flags returns it (compile cache);
// load_flags' output is turned into it (loadResponse.caches). It never
// leaves the package.
type updateResponse struct {
	Success             bool                           `json:"success"`
	Error               string                         `json:"error,omitempty"`
	ChangedFlags        []string                       `json:"changedFlags,omitempty"`
	PreEvaluated        map[string]*preEvaluatedResult `json:"preEvaluated,omitempty"`
	RequiredContextKeys map[string][]string            `json:"requiredContextKeys,omitempty"`
	FlagIndices         map[string]uint32              `json:"flagIndices,omitempty"`
	FlagSetMetadata     map[string]interface{}         `json:"flagSetMetadata,omitempty"`
}

// loadResponse is the module's load_flags_since output: per flag, in flag
// index order, what the host keeps of it.
type loadResponse struct {
	Success         bool                   `json:"success"`
	Error           string                 `json:"error,omitempty"`
	Flags           []loadedFlag           `json:"flags"`
	FlagSetMetadata map[string]interface{} `json:"flagSetMetadata,omitempty"`
	// An incremental load (#330): Flags are the loaded flags only, the
	// generation's flags at the Stale indices are not kept, At is the index
	// of each of Flags and Count the number of flags; the kept flags take
	// the other indices, in their order.
	Incremental bool     `json:"incremental,omitempty"`
	Stale       []uint32 `json:"stale,omitempty"`
	At          []uint32 `json:"at,omitempty"`
	Count       int      `json:"count,omitempty"`
	// Reload: the load could not be incremental and loaded nothing; load
	// the whole configuration in a fresh loader.
	Reload bool `json:"reload,omitempty"`

	// records are the reuse token records of Flags, from take_load_tokens.
	records []byte
	// reduced is the configuration an incremental load loaded, from
	// take_load_reduced (#362); nil after a whole load.
	reduced []byte
}

// tokens returns the reuse token records of the response's flags (taken
// with take_load_tokens): one per flag, or nil when there are none (or
// they do not match the flags).
func (r *loadResponse) tokens() []byte {
	if len(r.records) != len(reuseToken{})*len(r.Flags) || len(r.Flags) == 0 {
		return nil
	}
	return r.records
}

// loadedFlag is a flag of load_flags' output: its definition hash, variant
// table entry, pre-evaluated result (static and disabled flags) and the
// context keys its rule reads (absent: the whole context).
type loadedFlag struct {
	Key                 string                 `json:"key"`
	Hash                string                 `json:"hash"`
	Variants            [][]json.RawMessage    `json:"variants"`
	FlagMetadata        map[string]interface{} `json:"flagMetadata"`
	PreEvaluated        *preEvaluatedResult    `json:"preEvaluated"`
	RequiredContextKeys []string               `json:"requiredContextKeys"`
	// RequiredContextKeysOf: the flag reads the keys of the entry at this
	// position of the response's Flags, which lists them (each distinct list
	// is written once, #365). resolveKeyRefs makes it share that list.
	RequiredContextKeysOf *int `json:"requiredContextKeysOf"`
}

// resolveKeyRefs gives each flag with RequiredContextKeysOf the list of the
// entry it refers to: the same slice, so the plans built from it are shared
// (planCache).
func (r *loadResponse) resolveKeyRefs() error {
	for i := range r.Flags {
		f := &r.Flags[i]
		if f.RequiredContextKeysOf == nil {
			continue
		}
		at := *f.RequiredContextKeysOf
		if at < 0 || at >= i || r.Flags[at].RequiredContextKeys == nil {
			return fmt.Errorf("load_flags: flag %q refers to the keys of entry %d", f.Key, at)
		}
		f.RequiredContextKeys = r.Flags[at].RequiredContextKeys
	}
	return nil
}

// planCache builds one context plan per key list the response shares
// (resolveKeyRefs), not one per flag.
type planCache map[*string]*contextPlan

func (c planCache) planFor(keys []string) *contextPlan {
	if len(keys) == 0 {
		return contextPlanFor(keys)
	}
	if plan, ok := c[&keys[0]]; ok {
		return plan
	}
	plan := contextPlanFor(keys)
	c[&keys[0]] = plan
	return plan
}

// caches splits a successful load_flags output into the update response the
// snapshot is built from (without changedFlags), the variant table by flag
// index and the definition hashes by key.
func (r *loadResponse) caches() (*updateResponse, []*binaryFlag, map[string]string, error) {
	n := len(r.Flags)
	update := &updateResponse{
		Success:         true,
		PreEvaluated:    make(map[string]*preEvaluatedResult),
		FlagIndices:     make(map[string]uint32, n),
		FlagSetMetadata: r.FlagSetMetadata,
	}
	table := make([]*binaryFlag, n)
	hashes := make(map[string]string, n)
	for i := range r.Flags {
		f := &r.Flags[i]
		if _, dup := update.FlagIndices[f.Key]; dup {
			return nil, nil, nil, fmt.Errorf("load_flags returned flag %q twice", f.Key)
		}
		update.FlagIndices[f.Key] = uint32(i)
		hashes[f.Key] = f.Hash
		if f.PreEvaluated != nil {
			update.PreEvaluated[f.Key] = f.PreEvaluated
		}
		if f.RequiredContextKeys != nil {
			if update.RequiredContextKeys == nil {
				update.RequiredContextKeys = make(map[string][]string)
			}
			update.RequiredContextKeys[f.Key] = f.RequiredContextKeys
		}
		bin, err := binaryFlagFromPairs(f.Variants, f.FlagMetadata)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("flag %q: %w", f.Key, err)
		}
		table[i] = bin
	}
	return update, table, hashes, nil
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
	validationMode       ValidationMode // WithValidationMode, when validationModeSet
	validationModeSet    bool
	warningHandler       func(ValidationWarnings)
	poolMin              int
	poolMax              int
	idleTimeout          time.Duration
	clock                func() int64 // pool clock, monotonic nanoseconds (tests)
	compileCache         bool
	compileCacheLimit    int
	compileCacheBytes    int64
	compilationCache     wazero.CompilationCache
	noCompilationCache   bool
	noMemoryRelease      bool
}

// WithPermissiveValidation selects ValidationPermissive: invalid flag
// configurations load, and their schema errors are reported as warnings
// afterwards (see WithValidationMode, which takes precedence).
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
// every time, and, as every compilation is cold, runs the process-wide memory
// release each time (see WithoutMemoryRelease).
func WithoutCompilationCache() Option {
	return func(cfg *evaluatorConfig) {
		cfg.compilationCache = nil
		cfg.noCompilationCache = true
	}
}

// WithoutMemoryRelease keeps NewFlagEvaluator from returning a cold
// compilation's garbage to the OS. By default, when the evaluator's creation
// compiled the WASM module (the first evaluator on a cache, or any evaluator
// with WithoutCompilationCache), it calls debug.FreeOSMemory once: about
// 120 MB of compiler garbage would otherwise stay resident until the next
// GC, which an idle process runs only every two minutes.
//
// The release is process-wide: it collects the host's heap too and returns
// all free heap to the OS, so its cost grows with the host's live heap (a few
// milliseconds with a small heap; a multi-GB heap takes longer). Use this
// option when the host manages the GC itself (debug.SetGCPercent(-1),
// latency-critical start-up) or creates evaluators while serving. A cache hit
// never releases. The release also happens through an evaluator that moves
// to the shared cache when its own cache fails and the shared one is cold.
//
// In stateful mode (WithCompileCache(false)), updates that load only the
// changed flags (#330) run a GC (runtime.GC, without returning memory to
// the OS) once the images and instances they retired since the last one
// reach a quarter of the live heap: such updates take milliseconds, and
// back-to-back the generations they retire raised the process peak. A host
// with a large heap of its own reaches that share only every many updates.
// This option turns that off too.
//
// A whole load of a configuration of 1 MiB or more whose loader grew by
// 16 MiB or more (UpdateState in either mode, and PrepareFlags) calls
// debug.FreeOSMemory once before it returns (ValidationPermissive: see
// below), at most once every 10 seconds per evaluator (#345): the load's
// garbage (the loader's memory, 3 to 8 bytes per configuration byte, the
// decoded response and the instances the update retired) would otherwise
// stay resident in an idle process until the forced GC. The caller waits
// for it: 20 to 60 ms on a 13.5 MiB configuration in a small process,
// more with a large host heap. Rejected
// loads and incremental updates do not release. This option turns that
// off too.
//
// With ValidationPermissive, the background validation does the same for
// its own garbage (#376): once the validator instances of jobs on
// configurations of 1 MiB or more grew by 16 MiB or more in all, the
// background goroutine calls debug.FreeOSMemory when it has no job left (a
// release due within the 10 seconds runs when they are over). Each such
// update validates the whole configuration, so back-to-back large updates
// otherwise left hundreds of MiB of free heap resident. A large load then
// leaves its own release to the validation of its configuration, so
// UpdateState does not wait for it, and loads and validations together
// release at most once every 10 seconds per evaluator. Neither UpdateState
// nor Close waits for the background release. This option turns that off
// too.
func WithoutMemoryRelease() Option {
	return func(cfg *evaluatorConfig) {
		cfg.noMemoryRelease = true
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

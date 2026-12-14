package evaluator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
)

// ValidationMode selects whether a configuration is checked against the
// flagd flag schema. Every mode applies the other checks: the size limit,
// the JSON depth limit, the parse, the $ref budget and the resolved depth.
type ValidationMode int

const (
	// ValidationStrict validates during the load and rejects an invalid
	// configuration (the default).
	ValidationStrict ValidationMode = iota
	// ValidationPermissive loads without the schema, so the new
	// configuration serves at once, and validates it in the background
	// afterwards: schema errors go to the warning handler (see
	// WithValidationWarningHandler).
	ValidationPermissive
	// ValidationOff loads without the schema and never validates: for
	// configurations validated upstream.
	ValidationOff
)

// String returns the mode's name: "strict", "permissive" or "off".
func (m ValidationMode) String() string {
	switch m {
	case ValidationStrict:
		return "strict"
	case ValidationPermissive:
		return "permissive"
	case ValidationOff:
		return "off"
	}
	return fmt.Sprintf("ValidationMode(%d)", int(m))
}

// ValidationError is one schema error: the JSON pointer of the offending
// value (such as "/flags/my-flag/state") and what is wrong with it.
type ValidationError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

// ValidationWarnings are the schema errors the background validation of
// ValidationPermissive found in a configuration UpdateState applied.
type ValidationWarnings struct {
	Errors []ValidationError
}

// WithValidationMode sets the validation mode (default ValidationStrict).
// It takes precedence over WithPermissiveValidation.
func WithValidationMode(m ValidationMode) Option {
	return func(c *evaluatorConfig) {
		c.validationMode = m
		c.validationModeSet = true
	}
}

// WithValidationWarningHandler sets the function ValidationPermissive
// reports schema errors to (default: a warning on slog.Default()). It is
// called on a background goroutine, one call at a time, only when the
// configuration UpdateState applied last is invalid; a newer update
// supersedes the validation of an older one. An update with the same bytes
// as the last validated one is not validated or reported again. A panic in it is recovered and
// logged. It must not call Close, which waits for it.
func WithValidationWarningHandler(h func(ValidationWarnings)) Option {
	return func(c *evaluatorConfig) {
		c.warningHandler = h
	}
}

// mode is the configured validation mode: WithValidationMode, else
// WithPermissiveValidation, else strict.
func (c *evaluatorConfig) mode() ValidationMode {
	if c.validationModeSet {
		return c.validationMode
	}
	if c.permissiveValidation {
		return ValidationPermissive
	}
	return ValidationStrict
}

// logValidationWarnings is the default warning handler.
func logValidationWarnings(w ValidationWarnings) {
	slog.Default().Warn("flagd-evaluator: the flag configuration does not match the flagd schema",
		"count", len(w.Errors), "errors", w.Errors)
}

// validationJob is a configuration to validate in the background: the
// seq-th successful update's, and the validator image to spawn on.
type validationJob struct {
	seq    uint64
	config []byte
	img    *image
}

// backgroundValidator validates the configurations of ValidationPermissive
// after they are applied. One pending slot (latest wins) and at most one
// worker goroutine, started when a job is posted and gone once the slot is
// empty.
type backgroundValidator struct {
	e       *FlagEvaluator
	handler func(ValidationWarnings)

	mu      sync.Mutex
	idle    *sync.Cond // broadcast when the worker exits
	pending *validationJob
	latest  uint64 // seq of the last posted job: the last successful update
	// hash is the SHA-256 of the last posted job's configuration: an update
	// with the same bytes posts nothing.
	hash    [sha256.Size]byte
	hashed  bool
	running bool
	stopped bool

	// What the last validation needed (the worker's; see validateOnSpawn).
	last loadEstimate

	// beforeValidate, when set, runs on the worker before each validation
	// (tests: hold a job in flight).
	beforeValidate func()
}

func newBackgroundValidator(e *FlagEvaluator, handler func(ValidationWarnings)) *backgroundValidator {
	if handler == nil {
		handler = logValidationWarnings
	}
	v := &backgroundValidator{e: e, handler: handler}
	v.idle = sync.NewCond(&v.mu)
	return v
}

// post queues config, which a successful update applied, replacing any
// pending job, and starts the worker if it is not running. The same bytes as
// the last posted job post nothing and supersede nothing: that job (pending,
// in flight or done) already validates and reports them.
func (v *backgroundValidator) post(config []byte, img *image) {
	sum := sha256.Sum256(config)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || v.hashed && sum == v.hash {
		return
	}
	v.hash, v.hashed = sum, true
	v.latest++
	v.pending = &validationJob{seq: v.latest, config: config, img: img}
	if !v.running {
		v.running = true
		go v.run()
	}
}

// run validates pending jobs until the slot is empty or the validator is
// stopped.
func (v *backgroundValidator) run() {
	for {
		v.mu.Lock()
		job := v.pending
		v.pending = nil
		if job == nil || v.stopped {
			v.running = false
			v.idle.Broadcast()
			v.mu.Unlock()
			return
		}
		v.mu.Unlock()

		if v.beforeValidate != nil {
			v.beforeValidate()
		}
		res, err := v.e.validateOnSpawn(job.img, job.config, &v.last)

		v.mu.Lock()
		current := !v.stopped && job.seq == v.latest
		v.mu.Unlock()
		switch {
		case !current:
		case err != nil:
			slog.Default().Warn("flagd-evaluator: background validation failed", "error", err)
		case !res.Valid:
			v.report(ValidationWarnings{Errors: res.Errors})
		}
	}
}

// report calls the handler, recovering a panic.
func (v *backgroundValidator) report(w ValidationWarnings) {
	defer func() {
		if r := recover(); r != nil {
			slog.Default().Error("flagd-evaluator: validation warning handler panicked", "panic", r)
		}
	}()
	v.handler(w)
}

// stop drops the pending job and waits for the worker to exit; the handler
// is not called afterwards. Idempotent.
func (v *backgroundValidator) stop() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stopped = true
	v.pending = nil
	for v.running {
		v.idle.Wait()
	}
}

// wait blocks until the worker is idle: every posted job is validated or
// superseded (tests).
func (v *backgroundValidator) wait() {
	v.mu.Lock()
	defer v.mu.Unlock()
	for v.running {
		v.idle.Wait()
	}
}

// waitValidation waits for the background validation to go idle (tests).
func (e *FlagEvaluator) waitValidation() {
	if e.validation != nil {
		e.validation.wait()
	}
}

// validationResponse is validate_flags' result.
type validationResponse struct {
	Valid  bool              `json:"valid"`
	Errors []ValidationError `json:"errors"`
}

// validateOnSpawn validates config on a throwaway instance spawned from img
// (the validator image), closed afterwards. Not counted as a retired pool
// instance.
//
// Its memory is reserved for what last needed, scaled to config (see
// loaderMemory), and last is updated after a validation. The background
// validator's worker owns last: one job runs at a time.
func (e *FlagEvaluator) validateOnSpawn(img *image, config []byte, last *loadEstimate) (*validationResponse, error) {
	inst, err := e.spawnReserved(img, loaderReserve(*last, img, len(config), validateBytesPerConfigByte))
	if err != nil {
		return nil, err
	}
	defer e.closeInstance(inst)
	var res *validationResponse
	err = loaderStep(inst, func() (err error) {
		res, err = validateInstance(e.ctx, inst, config)
		return err
	})
	if err == nil {
		*last = loadEstimate{configLen: len(config), pages: inst.module.Memory().Size() / wasmPageSize}
	}
	return res, err
}

// validateInstance calls validate_flags on inst with config as given.
func validateInstance(ctx context.Context, inst *wasmInstance, config []byte) (*validationResponse, error) {
	configPtr, configLen, err := inst.write(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	results, err := inst.validateFn.Call(ctx, uint64(configPtr), uint64(configLen))
	if err != nil {
		inst.trapped = true
		return nil, fmt.Errorf("validate_flags call failed: %w", err)
	}
	resultPtr, resultLen := unpackPtrLen(results[0])
	resultBytes, err := readFromWasm(inst.module, resultPtr, resultLen)
	if err != nil {
		return nil, fmt.Errorf("failed to read validate_flags result: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(resultPtr), uint64(resultLen))
	var res validationResponse
	if err := json.Unmarshal(resultBytes, &res); err != nil {
		return nil, fmt.Errorf("failed to unmarshal validate_flags result: %w", err)
	}
	return &res, nil
}

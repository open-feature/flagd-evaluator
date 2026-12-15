package evaluator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"
	"weak"
)

// ValidationMode selects whether a configuration is checked against the
// flagd flag schema. Every mode applies the other checks: the size limit,
// the JSON depth limit, the parse, the $ref budget and the resolved depth.
type ValidationMode int

const (
	// ValidationStrict validates what each load loaded, on the validator
	// module (flagd_validator.wasm), before it serves, and rejects an
	// invalid configuration (the default): the whole configuration after a
	// whole load, the changed flags (and every non-flag member) after an
	// incremental one. NewFlagEvaluator compiles the validator module with the
	// evaluator module.
	ValidationStrict ValidationMode = iota
	// ValidationPermissive loads without the schema, so the new
	// configuration serves at once, and validates it in the background
	// afterwards, on the validator module, compiled on the first such
	// validation: schema errors go to the warning handler (see
	// WithValidationWarningHandler). After large configurations the
	// background goroutine returns the validations' garbage to the OS
	// (see WithoutMemoryRelease).
	ValidationPermissive
	// ValidationOff loads without the schema and never validates: for
	// configurations validated upstream. The validator module is never
	// compiled.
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
// seq-th successful update's.
type validationJob struct {
	seq    uint64
	config []byte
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
	// compiling: the worker is making the validator image, which compiles
	// the validator module (a second or more, #348). stop does not wait
	// for it: the worker exits afterwards without validating.
	compiling bool

	// What the last validation needed (the worker's; see validateOnSpawn).
	last loadEstimate

	// Return of the validations' garbage to the OS (#376; see releaseDue).
	// garbage is the memory the validator instances of large jobs grew
	// above the validator image since the last release; loadGarbage: a
	// load left its release to the worker (takeOverRelease); timer, when
	// set, restarts the worker once the evaluator's releaseInterval is
	// over; releasing: the worker is returning memory to the OS, which
	// stop does not wait for.
	garbage     uint64
	loadGarbage bool
	timer       *time.Timer
	releasing   bool

	// beforeValidate, when set, runs on the worker before each validation
	// (tests: hold a job in flight).
	beforeValidate func()
	// onEmptySlot, when set, runs on the worker, with mu held, when it
	// finds the slot empty (tests: race a post against its exit).
	onEmptySlot func()
	// beforeCompile, when set, runs on the worker before it makes the
	// validator image (tests: hold the compile in flight).
	beforeCompile func()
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
func (v *backgroundValidator) post(config []byte) {
	sum := sha256.Sum256(config)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || v.hashed && sum == v.hash {
		return
	}
	v.hash, v.hashed = sum, true
	v.latest++
	v.pending = &validationJob{seq: v.latest, config: config}
	if !v.running {
		v.running = true
		go v.run()
	}
}

// run validates pending jobs until the slot is empty or the validator is
// stopped. Once the slot is empty it returns the jobs' garbage to the OS
// when that is due (see releaseDue), and validates a job posted meanwhile.
func (v *backgroundValidator) run() {
	for {
		v.mu.Lock()
		job := v.pending
		v.pending = nil
		if job == nil && !v.stopped && v.releaseDue() {
			v.releasing = true
			v.mu.Unlock()
			releaseMemory()
			v.e.validationReleases.Add(1)
			v.mu.Lock()
			v.releasing = false
			v.mu.Unlock()
			continue
		}
		if job == nil && v.onEmptySlot != nil {
			v.onEmptySlot()
		}
		if job == nil || v.stopped {
			// The empty slot and the exit in one hold of mu: a job
			// posted in between would find the worker running and
			// stay pending with none (#380 review).
			v.exitLocked()
			v.mu.Unlock()
			return
		}
		v.mu.Unlock()

		// The first job compiles the validator module and makes its
		// image, here, off the update path, and outside what stop waits
		// for: Close does not wait for the compile.
		if v.e.readyValidatorImage() == nil {
			v.mu.Lock()
			if v.stopped {
				// Stopped since the job was taken: no compile.
				v.exitLocked()
				v.mu.Unlock()
				return
			}
			v.compiling = true
			// A stop waiting since the job was taken returns now.
			v.idle.Broadcast()
			v.mu.Unlock()
			if v.beforeCompile != nil {
				v.beforeCompile()
			}
			_, err := v.e.validatorImage()
			v.mu.Lock()
			v.compiling = false
			stopped := v.stopped
			v.idle.Broadcast()
			if stopped {
				v.exitLocked()
				v.mu.Unlock()
				return
			}
			v.mu.Unlock()
			if err != nil {
				slog.Default().Warn("flagd-evaluator: background validation failed", "error", err)
				continue
			}
		}
		if v.beforeValidate != nil {
			v.beforeValidate()
		}
		res, _, err := v.e.validateOnSpawn(job.config, &v.last)

		v.mu.Lock()
		if err == nil && len(job.config) >= minEstimatedConfig {
			if img := v.e.readyValidatorImage(); img != nil && v.last.pages > img.pages {
				v.garbage += uint64(v.last.pages-img.pages) * wasmPageSize
			}
		}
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

// releaseDue reports whether the worker, its slot empty, returns the
// garbage of the jobs it validated to the OS now (debug.FreeOSMemory): a
// large job's garbage on the Go heap is a few times its validator
// instance's growth (the memory, the configuration copied into it and the
// response), and with ValidationPermissive every update validates the
// whole configuration, so back-to-back large updates left hundreds of MiB
// of free heap resident (#376: 64 flags of 4096-branch chains, 13.5 MiB,
// 8 updates: 385-515 MiB at the end, 85 after a release). As with a load
// (releaseAfterLoad): once the instances of jobs on configurations of at
// least minEstimatedConfig bytes grew by releaseGrowth above the validator
// image, or a load left its release to the worker, at most once per
// releaseInterval of the evaluator, which loads share, unless
// WithoutMemoryRelease. Within the interval it arms a timer that restarts
// the worker when the interval is over, so the last jobs' garbage is
// returned too; the timer holds the validator weakly, so an evaluator
// dropped without Close is not kept reachable by it. The release runs on
// the worker, never on the update path; wait includes it, stop does not.
// Called with mu held; resets the garbage when it returns true.
func (v *backgroundValidator) releaseDue() bool {
	if v.e.noMemoryRelease || !v.loadGarbage && v.garbage < releaseGrowth {
		return false
	}
	if wait := v.e.releases.take(); wait > 0 {
		if v.timer == nil {
			w := weak.Make(v)
			v.timer = time.AfterFunc(wait, func() {
				if v := w.Value(); v != nil {
					v.wake()
				}
			})
		}
		return false
	}
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
	v.garbage, v.loadGarbage = 0, false
	return true
}

// takeOverRelease takes over the release of a load (releasePending) while
// a job is pending or running: the worker releases once its slot is
// empty. It reports whether it did.
func (v *backgroundValidator) takeOverRelease() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.stopped || !v.running && v.pending == nil {
		return false
	}
	v.loadGarbage = true
	return true
}

// wake restarts an idle worker for a release releaseDue deferred. A running
// worker checks again once its slot is empty.
func (v *backgroundValidator) wake() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.timer = nil
	if v.stopped || v.running {
		return
	}
	v.running = true
	go v.run()
}

// exitLocked marks the worker gone. Called with mu held, in the same hold
// that found nothing left to do.
func (v *backgroundValidator) exitLocked() {
	v.running = false
	v.idle.Broadcast()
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

// stop drops the pending job and waits for the worker to exit, or to be
// compiling the validator module or returning memory to the OS (see
// releaseDue), after which it exits without validating; the handler is
// not called afterwards. It reports whether the worker still runs
// (compiling or releasing): the caller closes what it uses once wait
// returns.
// Idempotent.
func (v *backgroundValidator) stop() (running bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.stopped = true
	v.pending = nil
	if v.timer != nil {
		v.timer.Stop()
		v.timer = nil
	}
	for v.running && !v.compiling && !v.releasing {
		v.idle.Wait()
	}
	return v.running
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

// strictCheck validates, in ValidationStrict, what a load or prepare
// loaded, after it and before its result serves (#362): the whole
// configuration after a whole one, reduced (from take_load_reduced) after
// an incremental one. The flags an incremental load kept passed this
// validation when they were loaded. It returns the rejection of an invalid
// configuration, whose Error is the validator's response verbatim, and nil
// for a valid one or in the other modes. The caller discards the load on a
// rejection or an error.
func (e *FlagEvaluator) strictCheck(whole, reduced []byte, incremental bool) (*UpdateStateResult, error) {
	if e.validationMode != ValidationStrict {
		return nil, nil
	}
	config := whole
	if incremental && reduced != nil {
		config = reduced
	}
	if e.validateHook != nil {
		e.validateHook(config)
	}
	res, raw, err := e.validateOnSpawn(config, &e.lastValidate)
	if err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	if !res.Valid {
		return failedUpdate(string(raw)), nil
	}
	return nil, nil
}

// validatorImage returns the image validator module instances are spawned
// from: an instance that has validated an empty configuration, so the flag
// schema is compiled in its memory and no validation compiles it again.
// Made on the first call, which compiles the validator module if the
// engine has not yet.
//
// The image is built outside validatorMu: the first build compiles the
// validator module (a second or more), and Close takes validatorMu. Two
// first calls at once (Strict construction is over before any other) would
// each build one; the first stored wins.
func (e *FlagEvaluator) validatorImage() (*image, error) {
	if img := e.readyValidatorImage(); img != nil {
		return img, nil
	}
	if e.closed.Load() {
		return nil, errEngineClosed
	}
	img, err := e.buildValidatorImage()
	if err != nil {
		return nil, err
	}
	e.validatorMu.Lock()
	defer e.validatorMu.Unlock()
	if e.closed.Load() {
		// Closed meanwhile: a closed evaluator holds no image.
		return nil, errEngineClosed
	}
	if e.validator == nil {
		e.validator = img
	}
	return e.validator, nil
}

// readyValidatorImage is the validator image if it is made, else nil.
func (e *FlagEvaluator) readyValidatorImage() *image {
	e.validatorMu.Lock()
	defer e.validatorMu.Unlock()
	return e.validator
}

// buildValidatorImage makes a validator image (see validatorImage).
func (e *FlagEvaluator) buildValidatorImage() (*image, error) {
	inst, err := e.instantiateValidator()
	if err != nil {
		return nil, err
	}
	defer e.closeInstance(inst)
	initial := inst.module.Memory().Definition().Min() * wasmPageSize
	var img *image
	err = loaderStep(inst, func() error {
		v, _, err := validateInstance(e.ctx, inst, []byte(`{"flags":{}}`))
		if err != nil {
			return err
		}
		if !v.Valid {
			return fmt.Errorf("failed to prepare the validator image: %v", v.Errors)
		}
		img, err = takeImage(inst, initial)
		return err
	})
	if err != nil {
		return nil, err
	}
	return img, nil
}

// validateOnSpawn validates config on a throwaway validator module
// instance spawned from the validator image, closed afterwards, with
// validate_flags. It returns the response, also as the module wrote it.
//
// Its memory is reserved for what last needed, scaled to config (see
// loaderMemory), and last is updated after a validation (#345). Each
// caller owns its last: the background worker its own (one job at a
// time), Strict validations the evaluator's (under updateMu).
func (e *FlagEvaluator) validateOnSpawn(config []byte, last *loadEstimate) (*validationResponse, []byte, error) {
	img, err := e.validatorImage()
	if err != nil {
		return nil, nil, err
	}
	inst, err := e.spawnValidatorReserved(img, loaderReserve(*last, img, len(config), validateBytesPerConfigByte))
	if err != nil {
		return nil, nil, err
	}
	defer e.closeInstance(inst)
	var res *validationResponse
	var raw []byte
	err = loaderStep(inst, func() (err error) {
		res, raw, err = validateInstance(e.ctx, inst, config)
		return err
	})
	if err == nil {
		last.record(len(config), inst.module.Memory().Size()/wasmPageSize)
	}
	return res, raw, err
}

// validateInstance calls validate_flags on inst, a validator module
// instance, with config as given.
func validateInstance(ctx context.Context, inst *wasmInstance, config []byte) (*validationResponse, []byte, error) {
	const name = "validate_flags"
	configPtr, configLen, err := inst.write(ctx, config)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to write config to WASM: %w", err)
	}
	defer inst.deallocFn.Call(ctx, uint64(configPtr), uint64(configLen))
	results, err := inst.validateFn.Call(ctx, uint64(configPtr), uint64(configLen))
	if err != nil {
		inst.trapped = true
		return nil, nil, fmt.Errorf("%s call failed: %w", name, err)
	}
	resultPtr, resultLen := unpackPtrLen(results[0])
	resultBytes, err := readFromWasm(inst.module, resultPtr, resultLen)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read %s result: %w", name, err)
	}
	defer inst.deallocFn.Call(ctx, uint64(resultPtr), uint64(resultLen))
	var res validationResponse
	if err := json.Unmarshal(resultBytes, &res); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal %s result: %w", name, err)
	}
	return &res, resultBytes, nil
}

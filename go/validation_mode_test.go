package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tetratelabs/wazero"
)

// brokenFlagConfig has a flag whose state the schema rejects; the core
// treats an unknown state as enabled (#341).
const brokenFlagConfig = `{"flags":{"f":{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}}}`

const validFlagConfig = `{"flags":{"f":{"state":"ENABLED","variants":{"a":true},"defaultVariant":"a"}}}`

// warningRecorder is a warning handler that keeps what it was given.
type warningRecorder struct {
	mu       sync.Mutex
	warnings []ValidationWarnings
}

func (r *warningRecorder) handle(w ValidationWarnings) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnings = append(r.warnings, w)
}

func (r *warningRecorder) calls() []ValidationWarnings {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ValidationWarnings(nil), r.warnings...)
}

// forEachMode runs fn in compile-cache and stateful mode.
func forEachMode(t *testing.T, fn func(t *testing.T, opts ...Option)) {
	for _, cc := range []bool{true, false} {
		t.Run(fmt.Sprintf("compileCache=%v", cc), func(t *testing.T) {
			fn(t, WithCompileCache(cc), WithPoolMin(1), WithPoolMax(2))
		})
	}
}

func newValidationEvaluator(t *testing.T, opts ...Option) *FlagEvaluator {
	t.Helper()
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatalf("NewFlagEvaluator: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func TestPermissiveReportsSchemaErrorsInBackground(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var rec warningRecorder
		e := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(rec.handle))...)
		if res := e.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		e.waitValidation()
		calls := rec.calls()
		if len(calls) != 1 {
			t.Fatalf("handler calls = %d, want 1", len(calls))
		}
		if len(calls[0].Errors) == 0 {
			t.Fatal("no errors reported")
		}
		found := false
		for _, ve := range calls[0].Errors {
			found = found || strings.HasPrefix(ve.Path, "/flags")
		}
		if !found {
			t.Fatalf("no error path starts with /flags: %+v", calls[0].Errors)
		}
		// A valid configuration is not reported.
		if res := e.UpdateState(validFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		e.waitValidation()
		if n := len(rec.calls()); n != 1 {
			t.Fatalf("handler calls after a valid update = %d, want 1", n)
		}
	})
}

func TestPermissiveNewerUpdateSupersedesValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var rec warningRecorder
		e := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(rec.handle))...)
		// The worker holds the invalid configuration's job in flight until
		// the valid update is applied: its result is stale when it ends.
		taken, release := make(chan struct{}, 2), make(chan struct{})
		e.validation.beforeValidate = func() {
			taken <- struct{}{}
			<-release
		}
		if res := e.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		<-taken
		// Pending, then replaced in the slot before the worker takes it.
		for _, config := range []string{brokenFlagConfig, validFlagConfig} {
			if res := e.UpdateState(config); !res.Success {
				t.Fatalf("UpdateState: %s", res.Error)
			}
		}
		close(release)
		e.waitValidation()
		if n := len(rec.calls()); n != 0 {
			t.Fatalf("handler calls = %d, want 0: a newer valid update supersedes the invalid one", n)
		}
	})
}

func TestPermissiveCloseStopsValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var calls atomic.Int32
		e, err := NewFlagEvaluator(append(opts, WithValidationMode(ValidationPermissive),
			WithValidationWarningHandler(func(ValidationWarnings) { calls.Add(1) }))...)
		if err != nil {
			t.Fatalf("NewFlagEvaluator: %v", err)
		}
		v := e.validation
		// The worker holds the invalid configuration's validation in flight
		// until released.
		taken, release := make(chan struct{}, 1), make(chan struct{})
		v.beforeValidate = func() {
			taken <- struct{}{}
			<-release
		}
		if res := e.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		<-taken // in flight
		// A newer update waits in the slot; Close drops it.
		if res := e.UpdateState(validFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		closeDone := make(chan error, 1)
		go func() { closeDone <- e.Close() }()
		// Close has stopped the validator and waits for the worker, which
		// cannot finish before the release.
		for {
			v.mu.Lock()
			stopped, running, pending := v.stopped, v.running, v.pending
			v.mu.Unlock()
			if stopped {
				if !running || pending != nil {
					t.Fatalf("after stop: worker running=%v, pending=%v; want the in-flight validation running and none pending", running, pending != nil)
				}
				break
			}
			runtime.Gosched()
		}
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned (%v) while a validation was in flight", err)
		default:
		}
		close(release)
		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}
		v.mu.Lock()
		running := v.running
		v.mu.Unlock()
		if running {
			t.Fatal("worker running after Close returned")
		}
		// The in-flight invalid configuration finished after Close began:
		// not reported, also not after Close returned.
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler calls = %d, want 0", n)
		}
		// An update after Close fails and queues nothing.
		if res := e.UpdateState(validFlagConfig); res.Success {
			t.Fatal("UpdateState after Close succeeded")
		}
		e.waitValidation()
		if n := calls.Load(); n != 0 {
			t.Fatalf("handler calls after Close = %d, want 0", n)
		}
	})
}

func TestPermissiveSkipsIdenticalConfiguration(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var rec warningRecorder
		e := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(rec.handle))...)
		update := func(config string) {
			t.Helper()
			if res := e.UpdateState(config); !res.Success {
				t.Fatalf("UpdateState: %s", res.Error)
			}
		}
		// Twice back to back (the second does not supersede the first),
		// then once more after it was reported: one call.
		update(brokenFlagConfig)
		update(brokenFlagConfig)
		e.waitValidation()
		update(brokenFlagConfig)
		e.waitValidation()
		if n := len(rec.calls()); n != 1 {
			t.Fatalf("handler calls for one configuration sent three times = %d, want 1", n)
		}
		// A change and back: each change is validated and reported.
		update(validFlagConfig)
		e.waitValidation()
		update(brokenFlagConfig)
		e.waitValidation()
		if n := len(rec.calls()); n != 2 {
			t.Fatalf("handler calls for invalid, valid, invalid = %d, want 2", n)
		}
	})
}

// The two modules' export sets (#348): the evaluator module neither
// validates nor exports set_validation_mode; the validator module exports
// only memory, alloc, dealloc and the two validation functions, and
// imports nothing.
func TestModuleExports(t *testing.T) {
	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	exports := func(bin []byte) (wazero.CompiledModule, map[string]bool) {
		t.Helper()
		compiled, err := r.CompileModule(ctx, bin)
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for n := range compiled.ExportedFunctions() {
			names[n] = true
		}
		return compiled, names
	}
	ev, evNames := exports(wasmBytes)
	for _, n := range []string{"validate_flags", "validate_flags_since", "set_validation_mode"} {
		if evNames[n] {
			t.Errorf("the evaluator module exports %s", n)
		}
	}
	if err := requireExports(ev, evaluatorExports); err != nil {
		t.Errorf("evaluator module: %v", err)
	}
	val, valNames := exports(validatorBytes)
	delete(valNames, "__getrandom_v03_custom") // the getrandom backend, never called
	want := map[string]bool{"alloc": true, "dealloc": true, "validate_flags": true, "validate_flags_since": true}
	if !maps.Equal(valNames, want) {
		t.Errorf("validator module exports %v, want %v", slices.Sorted(maps.Keys(valNames)), slices.Sorted(maps.Keys(want)))
	}
	if _, ok := val.ExportedMemories()["memory"]; !ok {
		t.Error("the validator module exports no memory")
	}
	if n := len(val.ImportedFunctions()); n != 0 {
		t.Errorf("the validator module imports %d functions, want none", n)
	}
	if err := requireExports(val, validatorExports); err != nil {
		t.Errorf("validator module: %v", err)
	}
	// The evaluator module stands in for a validator module without the
	// validation exports.
	if err := requireExports(ev, validatorExports); err == nil || !strings.Contains(err.Error(), "validate_flags") {
		t.Errorf("requireExports of a module without validate_flags: err = %v", err)
	}
}

// validatorStarted reports whether e's engine compiled (or is compiling)
// the validator module.
func validatorStarted(e *FlagEvaluator) bool { return e.engine.Load().val.started.Load() }

// Each mode compiles the validator module when it needs it (#348): Strict
// at construction, Permissive on its first background validation, Off
// never.
func TestValidatorModuleCompiledPerMode(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		strict := newValidationEvaluator(t, opts...)
		if en := strict.engine.Load(); !validatorStarted(strict) || en.val.compiled == nil {
			t.Fatal("strict: the validator module is not compiled after NewFlagEvaluator")
		}

		var rec warningRecorder
		permissive := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(rec.handle))...)
		if validatorStarted(permissive) {
			t.Fatal("permissive: the validator module is compiled before any validation")
		}
		if res := permissive.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		permissive.waitValidation()
		if !validatorStarted(permissive) || len(rec.calls()) != 1 {
			t.Fatalf("permissive: validator compiled = %v, warnings = %d; want true, 1", validatorStarted(permissive), len(rec.calls()))
		}

		off := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationOff))...)
		if res := off.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		if _, err := off.PrepareFlags(validFlagConfig); err != nil {
			t.Fatal(err)
		}
		off.validatorMu.Lock()
		img := off.validator
		off.validatorMu.Unlock()
		if validatorStarted(off) || img != nil {
			t.Fatal("off: the validator module was compiled or instantiated")
		}
	})
}

// A validator module that fails to compile or lacks an export fails
// NewFlagEvaluator in Strict, naming flagd_validator.wasm; Permissive and
// Off construct and load (Permissive's background validation logs the
// failure).
func TestValidatorModuleCompileFailure(t *testing.T) {
	orig := validatorBytes
	validatorBytes = wasmBytes // no validate_flags
	t.Cleanup(func() { validatorBytes = orig })
	_, err := NewFlagEvaluator(WithoutCompilationCache())
	if err == nil || !strings.Contains(err.Error(), "flagd_validator.wasm") || !strings.Contains(err.Error(), "validate_flags") {
		t.Fatalf("strict with a broken validator module: err = %v, want one naming flagd_validator.wasm and validate_flags", err)
	}
	validatorBytes = []byte("not a module")
	if _, err := NewFlagEvaluator(WithoutCompilationCache()); err == nil || !strings.Contains(err.Error(), "flagd_validator.wasm") {
		t.Fatalf("strict with an invalid validator module: err = %v", err)
	}
	for _, mode := range []ValidationMode{ValidationPermissive, ValidationOff} {
		var rec warningRecorder
		e := newValidationEvaluator(t, WithoutCompilationCache(), WithValidationMode(mode), WithValidationWarningHandler(rec.handle))
		if res := e.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("%v: UpdateState: %s", mode, res.Error)
		}
		e.waitValidation()
		if n := len(rec.calls()); n != 0 {
			t.Fatalf("%v: handler calls = %d, want 0 (the validation failed)", mode, n)
		}
	}
}

// strictRejection checks that res is a Strict rejection whose error is
// the validator's response: {"valid":false,"errors":[...]} with an error at
// path.
func strictRejection(t *testing.T, res *UpdateStateResult, path string) {
	t.Helper()
	if res.Success {
		t.Fatal("strict accepted a schema-invalid configuration")
	}
	var v validationResponse
	if err := json.Unmarshal([]byte(res.Error), &v); err != nil {
		t.Fatalf("the rejection's error is not the validator's JSON: %q (%v)", res.Error, err)
	}
	found := false
	for _, ve := range v.Errors {
		found = found || strings.HasPrefix(ve.Path, path)
	}
	if v.Valid || !found {
		t.Fatalf("validator response %+v: want valid=false and an error at %s", v, path)
	}
}

// Strict validates on the validator module and rejects with its response;
// the current configuration keeps serving.
func TestStrictRejectsViaValidator(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		e := newValidationEvaluator(t, opts...)
		strictRejection(t, e.UpdateState(brokenFlagConfig), "/flags")
		if r := e.EvaluateFlag("f", nil); r.ErrorCode != ErrorFlagNotFound {
			t.Fatalf("after a rejected first update: %+v, want FLAG_NOT_FOUND", r)
		}
		if res := e.UpdateState(validFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		strictRejection(t, e.UpdateState(brokenFlagConfig), "/flags")
		if r := e.EvaluateFlag("f", nil); r.Value != true || r.Reason != ReasonStatic {
			t.Fatalf("after a rejected update: %+v, want the valid configuration serving", r)
		}
		// YAML is validated too.
		strictRejection(t, e.UpdateState("flags:\n  f:\n    state: BROKEN\n    variants: {a: true}\n    defaultVariant: a\n"), "/flags")
	})
}

// incConfig is two targeting flags; b's state and default variant are
// given.
func incConfig(bState, bDefault string) string {
	return `{"flags":{` +
		`"a":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":{"if":[{"var":"x"},"on","off"]}},` +
		`"b":{"state":"` + bState + `","defaultVariant":"` + bDefault + `","variants":{"on":true,"off":false},"targeting":{"if":[{"var":"x"},"off",null]}}}}`
}

// records splits token records into a set.
func records(t *testing.T, b []byte) map[string]bool {
	t.Helper()
	const n = len(reuseToken{})
	if len(b)%n != 0 {
		t.Fatalf("%d bytes of token records, not a multiple of %d", len(b), n)
	}
	set := map[string]bool{}
	for i := 0; i < len(b); i += n {
		set[string(b[i:i+n])] = true
	}
	return set
}

// heldRecords is what e holds for its current configuration: the per-flag
// load tokens (stateful) or the reuse tokens (compile cache).
func heldRecords(e *FlagEvaluator) []byte {
	snap := e.cache.Load()
	if e.compileCache {
		_, known := knownTokens(snap.reuse)
		return known
	}
	return snap.tokens
}

// Strict incremental: after a valid load, a change of one flag to invalid
// is rejected and back to valid loads; each validation gets the token
// records the evaluator holds (validate_flags_since).
func TestStrictIncrementalValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		e := newValidationEvaluator(t, opts...)
		var got [][]byte
		e.validateHook = func(known []byte) { got = append(got, append([]byte(nil), known...)) }
		if res := e.UpdateState(incConfig("ENABLED", "on")); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		if len(got) != 1 || len(got[0]) != 0 {
			t.Fatalf("first validation got %d calls / %v, want one without records", len(got), got)
		}
		held := heldRecords(e)
		if len(records(t, held)) != 2 {
			t.Fatalf("held %d records, want 2", len(records(t, held)))
		}
		ctx := map[string]interface{}{"x": true}
		strictRejection(t, e.UpdateState(incConfig("BROKEN", "on")), "/flags")
		if !maps.Equal(records(t, got[1]), records(t, held)) {
			t.Fatal("the rejected update's validation did not get the held records")
		}
		if r := e.EvaluateFlag("b", ctx); r.Value != false {
			t.Fatalf("b after a rejected update: %+v, want false", r)
		}
		res := e.UpdateState(incConfig("ENABLED", "off"))
		if !res.Success || !slices.Equal(res.ChangedFlags, []string{"b"}) {
			t.Fatalf("UpdateState: %+v, want b changed", res)
		}
		if !maps.Equal(records(t, got[2]), records(t, held)) {
			t.Fatal("the valid update's validation did not get the held records")
		}
		if r := e.EvaluateFlag("b", map[string]interface{}{"x": false}); r.Value != false || r.Variant != "off" {
			t.Fatalf("b after the update: %+v, want off", r)
		}
	})
}

// PrepareFlagsFrom in Strict validates with the tokens of the previous
// values of its own mode, and rejects with the validator's response.
func TestStrictPrepareFlagsValidation(t *testing.T) {
	e := newValidationEvaluator(t)
	var got [][]byte
	e.validateHook = func(known []byte) { got = append(got, append([]byte(nil), known...)) }
	prev, err := e.PrepareFlags(incConfig("ENABLED", "on"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.PrepareFlagsFrom(prev, incConfig("BROKEN", "on")); err == nil || !strings.Contains(err.Error(), `{"valid":false`) {
		t.Fatalf("PrepareFlagsFrom of an invalid configuration: err = %v, want the validator's response", err)
	}
	var want []byte
	for _, p := range prev {
		if p.reuse != nil {
			want = append(want, p.reuse[:]...)
		}
	}
	if len(want) == 0 || !maps.Equal(records(t, got[1]), records(t, want)) {
		t.Fatalf("validation got %d record bytes, want the %d of the previous values", len(got[1]), len(want))
	}
	if _, err := e.PrepareFlagsFrom(prev, incConfig("ENABLED", "off")); err != nil {
		t.Fatal(err)
	}

	// Values a Permissive or Off evaluator prepared were not validated
	// before they were prepared: a Strict evaluator neither reuses them nor
	// passes their tokens (the trust boundary of validate_flags_since).
	for _, mode := range []ValidationMode{ValidationPermissive, ValidationOff} {
		other := newValidationEvaluator(t, WithValidationMode(mode))
		unvalidated, err := other.PrepareFlags(incConfig("BROKEN", "on"))
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		if _, err := e.PrepareFlagsFrom(unvalidated, incConfig("BROKEN", "on")); err == nil {
			t.Fatalf("strict reused %v values and accepted an invalid configuration", mode)
		}
		if len(got) != 1 || len(got[0]) != 0 {
			t.Fatalf("validation of %v values got %v, want no records", mode, got)
		}
	}
}

func TestValidationOffLoadsWithoutValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var rec warningRecorder
		e := newValidationEvaluator(t, append(opts, WithValidationMode(ValidationOff), WithValidationWarningHandler(rec.handle))...)
		if e.validation != nil {
			t.Fatal("Off has a background validator")
		}
		if res := e.UpdateState(brokenFlagConfig); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		r := e.EvaluateFlag("f", nil)
		if r.Value != true || r.Variant != "a" || r.Reason != ReasonStatic {
			t.Fatalf("result = %+v, want true / a / STATIC", r)
		}
		e.waitValidation()
		if n := len(rec.calls()); n != 0 {
			t.Fatalf("handler calls = %d, want 0", n)
		}

		strict := newValidationEvaluator(t, opts...)
		if res := strict.UpdateState(brokenFlagConfig); res.Success {
			t.Fatal("strict accepted a schema-invalid configuration")
		}
	})
}

func TestPermissiveValidationAlias(t *testing.T) {
	var rec warningRecorder
	e := newValidationEvaluator(t, WithPermissiveValidation(), WithValidationWarningHandler(rec.handle))
	if e.validationMode != ValidationPermissive {
		t.Fatalf("mode = %v, want permissive", e.validationMode)
	}
	if res := e.UpdateState(brokenFlagConfig); !res.Success {
		t.Fatalf("UpdateState: %s", res.Error)
	}
	e.waitValidation()
	if n := len(rec.calls()); n != 1 {
		t.Fatalf("handler calls = %d, want 1", n)
	}

	// The explicit mode wins over the alias.
	off := newValidationEvaluator(t, WithPermissiveValidation(), WithValidationMode(ValidationOff))
	if off.validationMode != ValidationOff || off.validation != nil {
		t.Fatalf("mode = %v, want off", off.validationMode)
	}
	strict := newValidationEvaluator(t, WithValidationMode(ValidationStrict), WithPermissiveValidation())
	if strict.validationMode != ValidationStrict {
		t.Fatalf("mode = %v, want strict", strict.validationMode)
	}
}

func TestValidationHandlerPanicIsRecovered(t *testing.T) {
	var calls atomic.Int32
	e := newValidationEvaluator(t, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(func(ValidationWarnings) {
		calls.Add(1)
		panic("handler failure")
	}))
	for i := 0; i < 2; i++ {
		if res := e.UpdateState(fmt.Sprintf(`{"flags":{"f%d":{"state":"BROKEN","variants":{"a":true},"defaultVariant":"a"}}}`, i)); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		e.waitValidation()
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("handler calls = %d, want 2: a panic must not stop the worker", n)
	}
}

func TestInvalidValidationMode(t *testing.T) {
	if _, err := NewFlagEvaluator(WithValidationMode(ValidationMode(7))); err == nil {
		t.Fatal("NewFlagEvaluator accepted validation mode 7")
	}
}

// TestPermissiveCloseDoesNotWaitForTheValidatorCompile: Close does not wait
// for the background worker's first job compiling the validator module
// (#348, a second or more cold); the handler is not called, and the engines
// are closed once the worker exits.
func TestPermissiveCloseDoesNotWaitForTheValidatorCompile(t *testing.T) {
	var calls atomic.Int32
	e, err := NewFlagEvaluator(WithValidationMode(ValidationPermissive),
		WithValidationWarningHandler(func(ValidationWarnings) { calls.Add(1) }))
	if err != nil {
		t.Fatalf("NewFlagEvaluator: %v", err)
	}
	v := e.validation
	compiling, release := make(chan struct{}, 1), make(chan struct{})
	v.beforeCompile = func() {
		compiling <- struct{}{}
		<-release
	}
	if res := e.UpdateState(brokenFlagConfig); !res.Success {
		t.Fatalf("UpdateState: %s", res.Error)
	}
	<-compiling // the worker is about to compile the validator module
	closeDone := make(chan error, 1)
	go func() { closeDone <- e.Close() }()
	if err := <-closeDone; err != nil { // returns without the release
		t.Fatalf("Close: %v", err)
	}
	e.engineMu.Lock()
	closedEarly := e.enginesClosed
	e.engineMu.Unlock()
	if closedEarly {
		t.Fatal("the engines were closed while the worker was compiling on them")
	}
	close(release)
	v.wait()
	// The engines are closed once the worker exits.
	for {
		e.engineMu.Lock()
		closed := e.enginesClosed
		e.engineMu.Unlock()
		if closed {
			break
		}
		runtime.Gosched()
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("handler calls after Close = %d, want 0", n)
	}
	if e.readyValidatorImage() != nil {
		t.Fatal("a closed evaluator holds a validator image")
	}
}

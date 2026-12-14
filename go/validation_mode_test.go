package evaluator

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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

func TestValidateFlagsRequiredOnlyInPermissive(t *testing.T) {
	e := newValidationEvaluator(t)
	inst, err := e.spawnFrom(e.cache.Load().image)
	if err != nil {
		t.Fatal(err)
	}
	defer e.closeInstance(inst)
	for _, mode := range []ValidationMode{ValidationStrict, ValidationPermissive, ValidationOff} {
		if err := inst.checkExports(mode); err != nil {
			t.Fatalf("%v: %v", mode, err)
		}
	}
	// A module without validate_flags (the throwaway instance stands in).
	inst.validateFn = nil
	for _, mode := range []ValidationMode{ValidationStrict, ValidationOff} {
		if err := inst.checkExports(mode); err != nil {
			t.Fatalf("%v without validate_flags: %v", mode, err)
		}
	}
	err = inst.checkExports(ValidationPermissive)
	if err == nil || !strings.Contains(err.Error(), "validate_flags") {
		t.Fatalf("permissive without validate_flags: err = %v, want one naming validate_flags", err)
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

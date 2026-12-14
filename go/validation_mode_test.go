package evaluator

import (
	"fmt"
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

// largeBrokenConfig has n flags with an invalid state, so validating it
// takes a while.
func largeBrokenConfig(n int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"f%d":{"state":"BROKEN","variants":{"a":true,"b":false},"defaultVariant":"a","targeting":{"if":[{"==":[{"var":"k"},"%d"]},"b","a"]}}`, i, i)
	}
	b.WriteString(`}}`)
	return b.String()
}

func TestPermissiveCloseStopsValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		var closed atomic.Bool
		var afterClose atomic.Int32
		handler := func(ValidationWarnings) {
			if closed.Load() {
				afterClose.Add(1)
			}
		}
		e, err := NewFlagEvaluator(append(opts, WithValidationMode(ValidationPermissive), WithValidationWarningHandler(handler))...)
		if err != nil {
			t.Fatalf("NewFlagEvaluator: %v", err)
		}
		config := largeBrokenConfig(2000)
		for i := 0; i < 3; i++ {
			if res := e.UpdateState(config); !res.Success {
				t.Fatalf("UpdateState: %s", res.Error)
			}
		}
		if err := e.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		closed.Store(true)
		v := e.validation
		v.mu.Lock()
		running, pending := v.running, v.pending
		v.mu.Unlock()
		if running || pending != nil {
			t.Fatalf("after Close: worker running=%v, pending=%v", running, pending != nil)
		}
		// An update after Close fails and queues nothing.
		if res := e.UpdateState(validFlagConfig); res.Success {
			t.Fatal("UpdateState after Close succeeded")
		}
		e.waitValidation()
		if n := afterClose.Load(); n != 0 {
			t.Fatalf("handler called %d times after Close", n)
		}
	})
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

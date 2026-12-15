package evaluator

import (
	"bytes"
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
	want := map[string]bool{"alloc": true, "dealloc": true, "validate_flags": true}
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

// validatorStarted reports whether e asked for the validator module: on
// the shared engine, another evaluator may have compiled it (#326).
func validatorStarted(e *FlagEvaluator) bool { return e.validatorWanted.Load() }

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

// heldTokens is what e holds for its current configuration: the per-flag
// load tokens (stateful) or the reuse tokens (compile cache), as a set.
func heldTokens(e *FlagEvaluator) map[string]bool {
	snap := e.cache.Load()
	set := map[string]bool{}
	if e.compileCache {
		for k, t := range snap.reuse {
			set[k+":"+string(t[:])] = true
		}
		return set
	}
	const n = len(reuseToken{})
	for i := 0; i+n <= len(snap.tokens); i += n {
		set[string(snap.tokens[i:i+n])] = true
	}
	return set
}

// validatedFlags records the configurations a Strict evaluator validates
// (validateHook) and returns them: the flag keys of each, sorted, and the
// configuration's other top-level members.
func validatedFlags(e *FlagEvaluator) func(t *testing.T) (flags [][]string, other [][]string) {
	var mu sync.Mutex
	var got [][]byte
	e.validateHook = func(config []byte) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, append([]byte(nil), config...))
	}
	return func(t *testing.T) ([][]string, [][]string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		var flags, other [][]string
		for _, b := range got {
			var c map[string]json.RawMessage
			if err := json.Unmarshal(b, &c); err != nil {
				t.Fatalf("validated %q: %v", b, err)
			}
			var f map[string]json.RawMessage
			if err := json.Unmarshal(c["flags"], &f); err != nil {
				t.Fatalf("validated flags %q: %v", c["flags"], err)
			}
			flags = append(flags, slices.Sorted(maps.Keys(f)))
			delete(c, "flags")
			other = append(other, slices.Sorted(maps.Keys(c)))
		}
		return flags, other
	}
}

// incMetaConfig is incConfig with flag-set metadata and two static flags
// more, so a change of b alone loads incrementally.
func incMetaConfig(bState, bDefault string) string {
	c := incConfig(bState, bDefault)
	return `{"metadata":{"version":"1"},"flags":{` +
		`"c":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}},` +
		`"d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false}},` +
		c[len(`{"flags":{`):]
}

// Strict validates what each update loaded (#362): the whole configuration
// on the first load, then the changed flags only (and every non-flag
// member). An invalid change is rejected with the validator's response,
// without a whole-load fallback, and the previous generation keeps serving
// with its tokens; a valid one loads incrementally.
func TestStrictIncrementalValidation(t *testing.T) {
	forEachMode(t, func(t *testing.T, opts ...Option) {
		e := newValidationEvaluator(t, opts...)
		validated := validatedFlags(e)
		if res := e.UpdateState(incMetaConfig("ENABLED", "on")); !res.Success {
			t.Fatalf("UpdateState: %s", res.Error)
		}
		flags, other := validated(t)
		if len(flags) != 1 || !slices.Equal(flags[0], []string{"a", "b", "c", "d"}) || !slices.Equal(other[0], []string{"metadata"}) {
			t.Fatalf("first load validated %v / %v, want the whole configuration once", flags, other)
		}
		held := heldTokens(e)
		if len(held) != 4 {
			t.Fatalf("held %d tokens, want 4", len(held))
		}
		gen := e.cache.Load().generation
		incremental := e.incrementalLoads.Load()

		ctx := map[string]interface{}{"x": true}
		strictRejection(t, e.UpdateState(incMetaConfig("BROKEN", "on")), "/flags")
		flags, other = validated(t)
		// One validation, of b alone: a whole-load fallback would have
		// validated the whole configuration again.
		if len(flags) != 2 || !slices.Equal(flags[1], []string{"b"}) || !slices.Equal(other[1], []string{"metadata"}) {
			t.Fatalf("the rejected update validated %v / %v, want b and the metadata once", flags[1:], other[1:])
		}
		if !maps.Equal(heldTokens(e), held) || e.cache.Load().generation != gen {
			t.Fatal("the rejected update changed the tokens or the generation")
		}
		if r := e.EvaluateFlag("b", ctx); r.Value != false {
			t.Fatalf("b after a rejected update: %+v, want false", r)
		}

		res := e.UpdateState(incMetaConfig("ENABLED", "off"))
		if !res.Success || !slices.Equal(res.ChangedFlags, []string{"b"}) {
			t.Fatalf("UpdateState: %+v, want b changed", res)
		}
		flags, _ = validated(t)
		if len(flags) != 3 || !slices.Equal(flags[2], []string{"b"}) {
			t.Fatalf("the valid update validated %v, want b once", flags[2:])
		}
		if !e.compileCache {
			if e.incrementalLoads.Load() != incremental+1 {
				t.Fatalf("incremental loads %d, want %d", e.incrementalLoads.Load(), incremental+1)
			}
			// The reduced configuration was taken before the image was.
			inst, err := e.spawnFrom(e.cache.Load().image)
			if err != nil {
				t.Fatal(err)
			}
			left, err := takeOut(e.ctx, inst, inst.takeReducedFn, "take_load_reduced")
			e.closeInstance(inst)
			if err != nil || left != nil {
				t.Fatalf("the image holds %d reduced bytes (%v), want none", len(left), err)
			}
		}
		if r := e.EvaluateFlag("b", map[string]interface{}{"x": false}); r.Value != false || r.Variant != "off" {
			t.Fatalf("b after the update: %+v, want off", r)
		}
		if r := e.EvaluateFlag("c", nil); r.Value != true {
			t.Fatalf("c after the update: %+v, want true", r)
		}
	})
}

// PrepareFlagsFrom in Strict validates what it prepared: the changed flags
// after an incremental prepare from previous values of its own mode, the
// whole configuration otherwise, and rejects with the validator's
// response.
func TestStrictPrepareFlagsValidation(t *testing.T) {
	for _, large := range []bool{false, true} {
		t.Run(fmt.Sprintf("loader=%v", large), func(t *testing.T) {
			config := incMetaConfig
			if large {
				// Over maxPooledPrepare: prepared on a loader of its own.
				pad := `"pad":"` + strings.Repeat("x", maxPooledPrepare) + `",`
				config = func(s, d string) string {
					return strings.Replace(incMetaConfig(s, d), `"metadata":{`, `"metadata":{`+pad, 1)
				}
			}
			e := newValidationEvaluator(t)
			validated := validatedFlags(e)
			prev, err := e.PrepareFlags(config("ENABLED", "on"))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.PrepareFlagsFrom(prev, config("BROKEN", "on")); err == nil || !strings.Contains(err.Error(), `{"valid":false`) {
				t.Fatalf("PrepareFlagsFrom of an invalid configuration: err = %v, want the validator's response", err)
			}
			next, err := e.PrepareFlagsFrom(prev, config("ENABLED", "off"))
			if err != nil {
				t.Fatal(err)
			}
			if !next["a"].Same(prev["a"]) || next["b"].Same(prev["b"]) {
				t.Fatal("PrepareFlagsFrom did not reuse a or prepared b again")
			}
			flags, _ := validated(t)
			want := [][]string{{"a", "b", "c", "d"}, {"b"}, {"b"}}
			if !slices.EqualFunc(flags, want, slices.Equal[[]string]) {
				t.Fatalf("validated %v, want %v", flags, want)
			}

			// Values a Permissive or Off evaluator prepared were not
			// validated: a Strict evaluator does not reuse them, so it
			// validates the whole configuration.
			for _, mode := range []ValidationMode{ValidationPermissive, ValidationOff} {
				other := newValidationEvaluator(t, WithValidationMode(mode))
				unvalidated, err := other.PrepareFlags(config("BROKEN", "on"))
				if err != nil {
					t.Fatal(err)
				}
				before, _ := validated(t)
				if _, err := e.PrepareFlagsFrom(unvalidated, config("BROKEN", "on")); err == nil {
					t.Fatalf("strict reused %v values and accepted an invalid configuration", mode)
				}
				flags, _ := validated(t)
				if len(flags) != len(before)+1 || !slices.Equal(flags[len(before)], []string{"a", "b", "c", "d"}) {
					t.Fatalf("validation of %v values: %v, want the whole configuration", mode, flags[len(before):])
				}
			}
		})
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

// strictCheck validates the reduced configuration only after an incremental
// load that handed one over (take_load_reduced); without it, or after a
// whole load, the whole configuration (#362): a missing reduced text costs
// a validation, never skips one.
func TestStrictCheckFallsBackToTheWholeConfiguration(t *testing.T) {
	e := newValidationEvaluator(t)
	var got [][]byte
	e.validateHook = func(config []byte) { got = append(got, config) }
	whole := []byte(incMetaConfig("BROKEN", "on"))
	reduced := []byte(`{"metadata":{"version":"1"},"flags":{"c":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true}}}}`)
	for _, tc := range []struct {
		name        string
		reduced     []byte
		incremental bool
		want        []byte
		valid       bool
	}{
		{"incremental without reduced", nil, true, whole, false},
		{"incremental", reduced, true, reduced, true},
		{"whole", reduced, false, whole, false},
	} {
		got = nil
		reject, err := e.strictCheck(whole, tc.reduced, tc.incremental)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(got) != 1 || !bytes.Equal(got[0], tc.want) {
			t.Fatalf("%s: validated %q, want %q", tc.name, got, tc.want)
		}
		if (reject == nil) != tc.valid {
			t.Fatalf("%s: reject %+v, want valid=%v", tc.name, reject, tc.valid)
		}
	}
}

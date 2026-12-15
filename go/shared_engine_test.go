package evaluator

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// Evaluators on the shared cache use one engine: one runtime, one decoded
// module (#326). Closing one closes its own instances only: the other's
// keep serving, and the engine stays open.
func TestSharedEngineClosesOwnInstancesOnly(t *testing.T) {
	a := newCacheTestEvaluator(t, WithValidationMode(ValidationOff), WithPoolMin(2))
	b := newCacheTestEvaluator(t, WithValidationMode(ValidationOff), WithPoolMin(2))
	en := a.engine.Load()
	if !en.shared || b.engine.Load() != en {
		t.Fatal("two evaluators on the shared cache do not share the engine")
	}
	assertTargeting(t, a)
	assertTargeting(t, b)
	if n := a.modules.len(); n < 2 {
		t.Fatalf("a owns %d instances, want its pool's (at least 2)", n)
	}
	bOwned := b.modules.len()
	bIdle := b.pool.takeIdle()
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	waitEnginesClosed(a)
	if n := a.modules.len(); n != 0 {
		t.Fatalf("a owns %d instances after Close, want 0", n)
	}
	for _, inst := range bIdle {
		if inst.module.IsClosed() {
			t.Fatal("closing a closed an instance of b")
		}
		b.pool.put(inst)
	}
	if n := b.modules.len(); n != bOwned {
		t.Fatalf("b owns %d instances after a's Close, want %d", n, bOwned)
	}
	assertTargeting(t, b)
	if res := b.UpdateState(compilationCacheConfig); !res.Success {
		t.Fatalf("UpdateState on b after a's Close: %s", res.Error)
	}
	assertTargeting(t, b)
	// A new evaluator instantiates from the same engine.
	c := newCacheTestEvaluator(t, WithPermissiveValidation())
	if c.engine.Load() != en {
		t.Fatal("a later evaluator got another engine")
	}
	assertTargeting(t, c)
}

// Instances retired by the pool leave the evaluator's set: the set holds
// live instances only.
func TestOwnedModulesForgetClosedInstances(t *testing.T) {
	e := newCacheTestEvaluator(t, WithPermissiveValidation(), WithPoolMin(1), WithPoolMax(1))
	before := e.modules.len()
	for range 5 {
		if res := e.UpdateState(compilationCacheConfig); !res.Success {
			t.Fatal(res.Error)
		}
		e.waitValidation()
	}
	assertTargeting(t, e)
	// The loader and validator instances of the updates are closed and gone;
	// what is left is the pool and the images' instances, as before.
	if n := e.modules.len(); n > before+2 {
		t.Fatalf("e owns %d instances after 5 updates, %d before", n, before)
	}
}

// Close racing evaluations, updates and prepared evaluations on the shared
// engine: every call returns a correct result or a GENERAL error, nothing
// panics or hangs, and another evaluator on the engine is unaffected
// (run with -race).
func TestCloseRacesCallsOnSharedEngine(t *testing.T) {
	other := newCacheTestEvaluator(t, WithPermissiveValidation())
	for round := range 5 {
		e := newCacheTestEvaluator(t, WithPermissiveValidation(), WithPoolMin(2), WithPoolMax(4))
		prepared, err := e.PrepareFlags(compilationCacheConfig)
		if err != nil {
			t.Fatal(err)
		}
		p := prepared["color"]
		var wg sync.WaitGroup
		var stop atomic.Bool
		var bad atomic.Value
		check := func(what string, r *EvaluationResult) {
			if r.Value == "blue" || (r.Reason == ReasonError && r.ErrorCode == ErrorGeneral) {
				return
			}
			bad.Store(what + ": " + r.Reason + " " + string(r.ErrorCode) + " " + r.ErrorMessage)
		}
		gold := map[string]interface{}{"tier": "gold"}
		for range 4 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					check("EvaluateFlag", e.EvaluateFlag("color", gold))
				}
			}()
			go func() {
				defer wg.Done()
				for !stop.Load() {
					check("EvaluatePrepared", e.EvaluatePrepared(p, gold))
				}
			}()
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if res := e.UpdateState(compilationCacheConfig); !res.Success && !strings.Contains(res.Error, "closed") {
					bad.Store("UpdateState: " + res.Error)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if r := other.EvaluateFlag("color", gold); r.Value != "blue" {
					bad.Store("other evaluator: " + r.Reason + " " + r.ErrorMessage)
				}
			}
		}()
		for range 50 * (round + 1) {
			if r := e.EvaluateFlag("color", gold); r.Value != "blue" {
				t.Fatalf("before Close: %+v", r)
			}
		}
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		stop.Store(true)
		wg.Wait()
		if msg := bad.Load(); msg != nil {
			t.Fatalf("round %d: %s", round, msg)
		}
		waitEnginesClosed(e)
		if n := e.modules.len(); n != 0 {
			t.Fatalf("round %d: %d instances left after Close", round, n)
		}
	}
	assertTargeting(t, other)
}

// waitEnginesClosed waits for Close's closing of e's instances, which runs
// in the background while the Permissive worker makes the validator image.
func waitEnginesClosed(e *FlagEvaluator) {
	if e.validation != nil {
		e.validation.wait()
	}
	for {
		e.engineMu.Lock()
		closed := e.enginesClosed
		e.engineMu.Unlock()
		if closed {
			return
		}
		runtime.Gosched()
	}
}

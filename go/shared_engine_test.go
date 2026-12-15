package evaluator

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

// Instances closed by anyone leave the evaluator's set: after updates
// (loaders, validator instances) it holds exactly the pool's instances, in
// both modes.
func TestOwnedModulesForgetClosedInstances(t *testing.T) {
	for _, cache := range []bool{true, false} {
		e := newCacheTestEvaluator(t, WithPermissiveValidation(), WithCompileCache(cache), WithPoolMin(2), WithPoolMax(4))
		check := func(when string) {
			t.Helper()
			if n, pool := e.modules.len(), len(*e.pool.all.Load()); n != pool {
				t.Fatalf("compileCache=%v, %s: e owns %d instances, its pool has %d", cache, when, n, pool)
			}
		}
		e.waitValidation()
		check("after the first update")
		for i := range 5 {
			cfg := strings.Replace(compilationCacheConfig, `"blue": "blue"`, fmt.Sprintf(`"blue": "blue", "v%d": "v"`, i), 1)
			if res := e.UpdateState(cfg); !res.Success {
				t.Fatal(res.Error)
			}
			e.waitValidation()
			check(fmt.Sprintf("after update %d", i+1))
		}
		assertTargeting(t, e)
		check("after evaluations")
	}
}

// Once the set is closed, an instantiation fails with errEngineClosed and
// leaves nothing behind, and a call on an instance closed under it fails
// with a "closed" message, as an in-flight call does when Close runs.
func TestOwnedModulesClosedSet(t *testing.T) {
	e := newCacheTestEvaluator(t, WithValidationMode(ValidationOff), WithPoolMin(1), WithPoolMax(1))
	inst := e.pool.takeIdle()
	if len(inst) != 1 {
		t.Fatalf("%d idle instances, want 1", len(inst))
	}
	e.modules.closeAll(context.Background())
	if n := e.modules.len(); n != 0 {
		t.Fatalf("%d instances after closeAll, want 0", n)
	}
	if !inst[0].module.IsClosed() {
		t.Fatal("closeAll left the pool's instance open")
	}
	if _, err := inst[0].allocFn.Call(context.Background(), 16); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("a call on a closed instance: %v, want an error saying closed", err)
	}
	if _, err := e.instantiate(); !errors.Is(err, errEngineClosed) {
		t.Fatalf("instantiate after closeAll: %v, want errEngineClosed", err)
	}
	if _, err := e.instantiateValidator(); !errors.Is(err, errEngineClosed) {
		t.Fatalf("instantiateValidator after closeAll: %v, want errEngineClosed", err)
	}
	if n := e.modules.len(); n != 0 {
		t.Fatalf("%d instances after a refused instantiation, want 0", n)
	}
	e.pool.put(inst[0])
	if r := e.EvaluateFlag("color", map[string]interface{}{"tier": "gold"}); r.ErrorCode != ErrorGeneral || !strings.Contains(r.ErrorMessage, "closed") {
		t.Fatalf("evaluation on closed instances: %+v, want GENERAL saying closed", r)
	}
}

// An evaluator dropped without Close has its instances closed by its
// cleanup: they live in the shared engine's runtime, which outlives it.
// In both modes and after a load large enough for a reserved loader
// memory (stateful: the loader stays as a pool instance).
func TestDroppedEvaluatorClosesItsInstances(t *testing.T) {
	big := `{"flags":{` + strings.Join(relayFlagDefs(15000), ",") + `}}`
	if len(big) < minEstimatedConfig {
		t.Fatalf("the configuration is %d bytes, under the reservation threshold", len(big))
	}
	for _, cache := range []bool{true, false} {
		m := dropEvaluator(t, WithCompileCache(cache), big)
		deadline := time.Now().Add(10 * time.Second)
		for m.len() != 0 || !m.isClosed() {
			if time.Now().After(deadline) {
				t.Fatalf("compileCache=%v: %d instances still open 10 s after the evaluator was dropped", cache, m.len())
			}
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
	}
}

// dropEvaluator creates an evaluator, loads config, evaluates and drops it
// without Close, returning its instance set.
func dropEvaluator(t *testing.T, opt Option, config string) *ownedModules {
	t.Helper()
	e, err := NewFlagEvaluator(WithPermissiveValidation(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if res := e.UpdateState(config); !res.Success {
		t.Fatal(res.Error)
	}
	e.waitValidation()
	if r := e.EvaluateFlag("targeted", map[string]interface{}{"targetingKey": "u", "email": "a@example.com"}); r.ErrorCode != "" {
		t.Fatalf("targeted: %+v", r)
	}
	if e.modules.len() == 0 {
		t.Fatal("the evaluator owns no instances")
	}
	return e.modules
}

// A failed validator compilation is not kept: the next caller compiles
// again (#326 review), while closeValidator's refusal stays.
func TestValidatorCompileRetriesAfterFailure(t *testing.T) {
	ctx := context.Background()
	en, _, err := compileEngine(ctx, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	orig := validatorBytes
	validatorBytes = []byte("not a module")
	_, _, err = en.validatorModule(ctx)
	validatorBytes = orig
	if err == nil {
		en.close(ctx)
		t.Fatal("compiling a broken validator module succeeded")
	}
	compiled, _, err := en.validatorModule(ctx)
	if err != nil || compiled == nil {
		en.close(ctx)
		t.Fatalf("the retry after a failed compile: %v", err)
	}
	if again, _, err := en.validatorModule(ctx); err != nil || again != compiled {
		t.Fatalf("a later call compiled again or failed: %v", err)
	}
	if err := en.close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := en.validatorModule(ctx); !errors.Is(err, errEngineClosed) {
		t.Fatalf("validatorModule after close: %v, want errEngineClosed", err)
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
			if r.Value == "blue" || (r.Reason == ReasonError && r.ErrorCode == ErrorGeneral && strings.Contains(r.ErrorMessage, "closed")) {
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

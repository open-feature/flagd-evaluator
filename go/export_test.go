package evaluator

import "encoding/json"

// Test-only diagnostics. Call them only while no evaluation is running.

// CompileCacheLen reports the summed cache sizes of the idle instances
// (spike diagnostics; call only while no evaluation is running).
func (e *FlagEvaluator) CompileCacheLen() int {
	total := 0
	for _, inst := range e.pool.takeIdle() {
		if inst.cacheLenFn != nil {
			if r, err := inst.cacheLenFn.Call(e.ctx); err == nil {
				total += int(r[0])
			}
		}
		e.pool.put(inst)
	}
	return total
}

// EvaluateOnEveryInstance evaluates each flag once on every idle pool
// instance (spike diagnostics: worst-case compile-cache fill; call only
// while no evaluation is running).
func (e *FlagEvaluator) EvaluateOnEveryInstance(flagKeys []string, ctx map[string]interface{}) error {
	insts := e.pool.takeIdle()
	defer func() {
		for _, inst := range insts {
			e.pool.put(inst)
		}
	}()
	snap := e.cache.Load()
	for _, inst := range insts {
		for _, k := range flagKeys {
			entry, ok := snap.cacheFlags[k]
			if !ok {
				continue
			}
			b, err := json.Marshal(ctx)
			if err != nil {
				return err
			}
			if err := e.evaluateCached(e.ctx, inst, snap, entry, b, new(EvaluationResult)); err != nil {
				return err
			}
		}
	}
	return nil
}

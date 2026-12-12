package evaluator

// Prepared flags: for a host that keeps its own flag store (flagd: sources,
// priorities, selectors) and uses the evaluator as its rule engine only.
//
// PrepareFlags validates and parses flag definitions once (prepare_flags on
// a loader instance) and returns one PreparedFlag value per flag. The host
// keeps each value next to its own flag record; the evaluator keeps no
// table of them. EvaluatePrepared evaluates one value: a static, disabled or
// context-independent flag is answered from the value, without WASM; a
// targeting flag goes through the per-instance compile cache, keyed by the
// hash of the flag's payload (eval_cached_bin, eval_compile_bin on a miss),
// with the context filtered to the flag's required keys before the
// boundary. Forget drops the compiled entries of values the host no longer
// uses.

import (
	"context"
	"fmt"
)

// PreparedFlag is one flag prepared by PrepareFlags: an immutable value the
// host keeps with its own flag record and passes to EvaluatePrepared. It is
// safe to copy and to share between goroutines. Its contents are internal.
// The zero value is not a prepared flag: evaluating it is an ERROR result.
//
// A value is self-contained: it stays valid across UpdateState, Forget and
// other PrepareFlags calls, and evaluates the same on any FlagEvaluator
// with the same validation mode.
type PreparedFlag struct {
	key   string
	pre   *sharedResult // static, disabled or context-independent: the result itself
	entry cacheEntry    // targeting flag: payload, its hash and variant table
	plan  *contextPlan  // the context keys the rule reads; nil = the whole context
}

// Key returns the flag key the value was prepared under: the key of the
// flag in the configuration given to PrepareFlags. It is the flag's
// $flagd.flagKey and the default fractional bucketing seed.
func (p PreparedFlag) Key() string { return p.key }

// PrepareFlags validates and parses a flag configuration (JSON or YAML, as
// for UpdateState: "flags", optional "$evaluators" and flag-set "metadata")
// and returns a PreparedFlag per flag, by flag key. Each flag is prepared
// under its key in the configuration, so a host with several flag sets
// prepares each under its real keys (one call per set or per changed
// batch); the flag-set metadata is merged into each flag's metadata.
//
// It changes nothing in the evaluator: the configuration of UpdateState,
// its flag-set metadata and its results stay as they are. It uses the
// evaluator's validation mode, and fails for a rejected configuration (with
// the reason), one over the size limit, a trap in the module and after
// Close.
func (e *FlagEvaluator) PrepareFlags(configJSON string) (map[string]PreparedFlag, error) {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()

	if e.closed.Load() {
		return nil, fmt.Errorf("flag configuration not prepared: %s", errClosedMessage)
	}
	if len(configJSON) > maxConfigSize {
		return nil, fmt.Errorf("flag configuration not prepared: configuration of %d bytes exceeds the maximum of %d bytes", len(configJSON), maxConfigSize)
	}
	loader, res, err := e.prepareOnLoader(e.cache.Load().image, []byte(configJSON))
	if err != nil {
		return nil, fmt.Errorf("flag configuration not prepared: %w", err)
	}
	// prepare_flags keeps no state in the loader: it is a copy of the
	// current image, and joins the pool if there is room.
	if e.pool.adopt(loader) {
		e.pool.put(loader)
	}
	if !res.Success {
		return nil, fmt.Errorf("flag configuration not prepared: %s", res.Error)
	}

	flags := make(map[string]PreparedFlag, len(res.PreEvaluated)+len(res.CacheFlags))
	for key, pr := range res.PreEvaluated {
		flags[key] = PreparedFlag{key: key, pre: newSharedResult(&pr.EvaluationResult)}
	}
	for key, f := range res.CacheFlags {
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		if entry.bin, err = binaryFlagFromPayload(entry.payload); err != nil {
			return nil, fmt.Errorf("flag configuration not prepared: invalid payload for flag %q: %w", key, err)
		}
		p := PreparedFlag{key: key, entry: entry}
		if keys, ok := res.RequiredContextKeys[key]; ok {
			p.plan = contextPlanFor(keys)
		}
		flags[key] = p
	}
	return flags, nil
}

// EvaluatePrepared evaluates a prepared flag with the given context. It
// gives the result EvaluateFlag gives for the same flag of the same
// configuration, and never fails in the same way: a context that cannot be
// serialized or is too large, a trap in the module, the zero PreparedFlag
// and a call after Close are ERROR results. Such errors carry no flag
// metadata (the flag-set metadata is the host's). FlagMetadata is never
// nil, and the result is the caller's to modify.
func (e *FlagEvaluator) EvaluatePrepared(p PreparedFlag, ctx map[string]interface{}) *EvaluationResult {
	res, shared := e.evaluatePreparedInto(p, ctx, nil)
	if shared != nil {
		res = shared.own(res)
	}
	if res.FlagMetadata == nil {
		res.FlagMetadata = map[string]interface{}{}
	}
	return res
}

// evaluatePreparedInto is evaluateFlagInto for a prepared flag: a result
// answered from the value is its shared result (read-only, shared says so);
// one produced by WASM is written to out (allocated when nil).
func (e *FlagEvaluator) evaluatePreparedInto(p PreparedFlag, ctx map[string]interface{}, out *EvaluationResult) (*EvaluationResult, *sharedResult) {
	if e.closed.Load() {
		return hostError(out, ErrorGeneral, errClosedMessage), nil
	}
	if p.pre != nil {
		return &p.pre.res, p.pre
	}
	if p.entry.bin == nil {
		return hostError(out, ErrorGeneral, "flag is not prepared (zero PreparedFlag)"), nil
	}
	inst, err := e.pool.get()
	if err != nil {
		return hostError(out, ErrorGeneral, "no WASM instance available: "+err.Error()), nil
	}
	// A trapped instance is retired here, never pooled.
	defer e.pool.put(inst)
	if out == nil {
		out = new(EvaluationResult)
	}
	e.evaluatePreparedOn(e.ctx, inst, p, ctx, out)
	return out, nil
}

// evaluatePreparedOn evaluates a targeting flag's value on a checked-out
// instance and writes the result, or the ERROR result, to out.
func (e *FlagEvaluator) evaluatePreparedOn(ctx context.Context, inst *wasmInstance, p PreparedFlag, evalCtx map[string]interface{}, out *EvaluationResult) {
	contextBytes, cerr := serializeContext(inst, evalCtx, p.plan)
	if cerr != "" {
		hostError(out, ErrorInvalidContext, cerr)
		return
	}
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				inst.trapped = true
				err = fmt.Errorf("WASM panic: %v", r)
			}
		}()
		// Hashes are content addresses (the payload includes the key): a
		// cached entry is never stale, whatever UpdateState did since.
		if err := e.tidyCache(ctx, inst, false); err != nil {
			return err
		}
		contextPtr, contextLen, err := inst.writeContext(contextBytes)
		if err != nil {
			return err
		}
		return e.evaluateCachedBin(ctx, inst, p.entry, contextPtr, contextLen, out)
	}()
	if err != nil {
		// A trap (the pool retires the instance) or a failed write.
		hostError(out, ErrorGeneral, err.Error())
	}
}

// hostError writes an ERROR result without metadata to out (allocated when
// nil).
func hostError(out *EvaluationResult, code, message string) *EvaluationResult {
	if out == nil {
		out = new(EvaluationResult)
	}
	*out = EvaluationResult{Reason: ReasonError, ErrorCode: code, ErrorMessage: message}
	return out
}

// Forget drops the compiled form of the given prepared flags from the
// instances' compile caches, so a host that replaces or removes flags keeps
// the caches to the flags it still uses. Instances apply it on their next
// evaluation; it never waits for one. Forgetting is safe even for a value
// still in use, here or by another flag record with the same definition: it
// is compiled again from the value on its next evaluation. Values answered
// without WASM (static, disabled) and the zero value are ignored.
func (e *FlagEvaluator) Forget(flags ...PreparedFlag) {
	hashes := make([]uint64, 0, len(flags))
	for _, p := range flags {
		if p.pre == nil && p.entry.bin != nil {
			hashes = append(hashes, p.entry.hash)
		}
	}
	e.forgets.add(hashes)
}

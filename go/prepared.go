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
	"reflect"
)

// PreparedFlag is one flag prepared by PrepareFlags: an immutable value the
// host keeps with its own flag record and passes to EvaluatePrepared. It is
// safe to copy and to share between goroutines. Its contents are internal,
// and it is not comparable with ==: use Same. The zero value is not a
// prepared flag (IsZero): evaluating it is an ERROR result.
//
// A value is self-contained: it stays valid across UpdateState, Forget and
// other PrepareFlags calls, and evaluates the same on any FlagEvaluator. It
// was validated when it was prepared, in the preparing evaluator's
// validation mode.
type PreparedFlag struct {
	key   string
	pre   *sharedResult // static, disabled or context-independent: the result itself
	entry cacheEntry    // targeting flag: payload, its hash and variant table
	plan  *contextPlan  // the context keys the rule reads; nil = the whole context
	reuse *reuseToken   // lets PrepareFlagsFrom reuse the value; nil = never reused
	// mode is the validation mode of the evaluator that prepared the value:
	// PrepareFlagsFrom reuses only values of its own mode, and a
	// ValidationStrict evaluator passes their tokens to the validator as
	// validated (#348).
	mode ValidationMode
}

// Key returns the flag key the value was prepared under: the key of the
// flag in the configuration given to PrepareFlags. It is the flag's
// $flagd.flagKey and the default fractional bucketing seed.
func (p PreparedFlag) Key() string { return p.key }

// IsZero reports whether p is the zero value: no prepared flag.
func (p PreparedFlag) IsZero() bool { return p.pre == nil && p.entry.bin == nil }

// Same reports whether p and q are the same prepared flag: the same key
// and the same definition as evaluation reads it (the flag-set metadata
// merged in included). Same values evaluate alike and share one compiled
// entry, so a host that prepares a flag set again after a sync forgets
// only the old values that are not the same as their replacements:
//
//	for key, old := range previous {
//		if next, ok := current[key]; !ok || !old.Same(next) {
//			e.Forget(old)
//		}
//	}
//
// Forgetting an unchanged value would evict the entry its replacement
// uses, and every instance would compile it again. Two zero values are the
// same.
func (p PreparedFlag) Same(q PreparedFlag) bool {
	if p.key != q.key {
		return false
	}
	switch {
	case p.pre != nil || q.pre != nil:
		// Answered from the value: same when the results are.
		return p.pre != nil && q.pre != nil && (p.pre == q.pre || reflect.DeepEqual(p.pre.res, q.pre.res))
	case p.entry.bin == nil || q.entry.bin == nil:
		return p.entry.bin == nil && q.entry.bin == nil
	}
	// The hash covers the whole payload (key, variants, default variant,
	// merged metadata, rule): equal hashes are the same compiled entry.
	return p.entry.hash == q.entry.hash
}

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
//
// A configuration up to 64 KiB is prepared on a pool instance: when every
// instance is busy, PrepareFlags waits for one while it holds the update
// lock, so an UpdateState meanwhile queues behind those evaluations too.
//
// A host that prepares a flag set again after a sync uses PrepareFlagsFrom,
// which prepares only the flags that changed.
func (e *FlagEvaluator) PrepareFlags(configJSON string) (map[string]PreparedFlag, error) {
	return e.PrepareFlagsFrom(nil, configJSON)
}

// PrepareFlagsFrom is PrepareFlags for a host that holds the values of an
// earlier PrepareFlags or PrepareFlagsFrom call for the same flag set:
// previous (by any key; only the values are read). A flag whose definition
// and configuration (its $evaluators, flag-set metadata and other top-level
// members) are unchanged since a value in previous is not prepared again:
// the result holds that very value, so it is Same as its replacement and
// the host forgets nothing for it. Changed and new flags are prepared;
// flags no longer in the configuration are not in the result. The result
// equals what PrepareFlags gives for the configuration, and the cost of the
// call grows with the flags that changed rather than with all flags (the
// configuration is still read in full).
//
// The values of a configuration whose $evaluators, flag-set metadata or
// other top-level members changed are all prepared again, as are values of
// another evaluator's validation mode. After the call, forget the previous
// values that are not Same as the result's (see Same).
func (e *FlagEvaluator) PrepareFlagsFrom(previous map[string]PreparedFlag, configJSON string) (map[string]PreparedFlag, error) {
	e.updateMu.Lock()
	defer e.updateMu.Unlock()
	defer e.releasePending() // after the result is built, under updateMu

	if e.closed.Load() {
		return nil, fmt.Errorf("flag configuration not prepared: %s", errClosedMessage)
	}
	if len(configJSON) > maxConfigSize {
		return nil, fmt.Errorf("flag configuration not prepared: configuration of %d bytes exceeds the maximum of %d bytes", len(configJSON), maxConfigSize)
	}
	held := make([]PreparedFlag, 0, len(previous))
	tokens := make(map[string]reuseToken, len(previous))
	for _, p := range previous {
		if p.reuse != nil && p.mode == e.validationMode {
			if _, dup := tokens[p.key]; !dup {
				tokens[p.key] = *p.reuse
				held = append(held, p)
			}
		}
	}
	keys, known := knownTokens(tokens)
	res, reject, err := e.prepare([]byte(configJSON), known)
	if err != nil {
		return nil, fmt.Errorf("flag configuration not prepared: %w", err)
	}
	if !res.Success {
		return nil, fmt.Errorf("flag configuration not prepared: %s", res.Error)
	}
	if reject != nil {
		return nil, fmt.Errorf("flag configuration not prepared: %s", reject.Error)
	}

	flags := make(map[string]PreparedFlag, len(res.PreEvaluated)+len(res.CacheFlags))
	if res.Incremental {
		stale := make(map[string]struct{}, len(res.Stale))
		for _, i := range res.Stale {
			if int(i) < len(keys) {
				stale[keys[i]] = struct{}{}
			}
		}
		for _, p := range held {
			if _, ok := stale[p.key]; !ok {
				flags[p.key] = p
			}
		}
	}
	token := func(key string) *reuseToken {
		if t, ok := res.Reuse[key]; ok {
			return &t
		}
		return nil
	}
	for key, pr := range res.PreEvaluated {
		flags[key] = PreparedFlag{key: key, pre: newSharedResult(&pr.EvaluationResult), reuse: token(key), mode: e.validationMode}
	}
	for key, f := range res.CacheFlags {
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		if entry.bin, err = binaryFlagFromPayload(entry.payload); err != nil {
			return nil, fmt.Errorf("flag configuration not prepared: invalid payload for flag %q: %w", key, err)
		}
		p := PreparedFlag{key: key, entry: entry, reuse: token(key), mode: e.validationMode}
		if keys, ok := res.RequiredContextKeys[key]; ok {
			p.plan = contextPlanFor(keys)
		}
		flags[key] = p
	}
	return flags, nil
}

// maxPooledPrepare is the largest configuration PrepareFlags prepares on a
// pool instance; larger ones get a loader of their own.
const maxPooledPrepare = 64 << 10

// prepare runs prepare_flags (PrepareFlags holds updateMu), then, after a
// successful one, the validation of ValidationStrict (see strictCheck): the
// changed flags after an incremental prepare, the whole configuration after
// a whole one. It returns the rejection of an invalid configuration, as
// reject. prepare_flags keeps no state in the instance it runs on, so a
// small configuration runs on a pool instance: no spawn, no copy of the
// image, and its memory grows by little (the recycle check retires it
// otherwise). A large one runs on a loader spawned from the loader image,
// as UpdateState does, which is retired afterwards: it holds prepare_flags'
// peak, which evaluating does not use (#309). Either is returned or retired
// before the validation, which holds none of it (take_load_reduced is read
// in prepareInstance).
//
// It returns err for a failure, else res, the prepare's result: a core
// rejection is res with Success false (and no validation ran). A Strict
// rejection is reject, with res set too; the caller checks res.Success
// before reject, so the core's errors come first.
func (e *FlagEvaluator) prepare(configBytes, known []byte) (res *prepareResult, reject *UpdateStateResult, err error) {
	if len(configBytes) > maxPooledPrepare {
		base, err := e.loaderImage()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create WASM instance: %w", err)
		}
		loader, res, err := e.prepareOnLoader(base, configBytes, known)
		if err != nil {
			return nil, nil, err
		}
		pages := loader.module.Memory().Size() / wasmPageSize
		evaluatorSource{e}.retire(loader)
		if !res.Success {
			return res, nil, nil
		}
		if reject, err := e.strictCheck(configBytes, res.reduced, res.Incremental); err != nil || reject != nil {
			return res, reject, err
		}
		e.recordPrepare(res, len(configBytes), pages)
		if !res.Incremental {
			// As a whole UpdateState: its garbage is the same.
			e.releaseAfterLoad(len(configBytes), pages)
		}
		return res, nil, nil
	}
	inst, err := e.pool.get()
	if err != nil {
		return nil, nil, fmt.Errorf("no WASM instance available: %w", err)
	}
	err = loaderStep(inst, func() (err error) {
		res, err = prepareInstance(e.ctx, inst, configBytes, known)
		return err
	})
	e.pool.put(inst) // retired if it trapped or grew too much
	if err != nil || !res.Success {
		return res, nil, err
	}
	reject, err = e.strictCheck(configBytes, res.reduced, res.Incremental)
	return res, reject, err
}

// EvaluatePrepared evaluates a prepared flag with the given context. It
// gives the result EvaluateFlag gives for the same flag of the same
// configuration, and never fails in the same way: a context that cannot be
// serialized or is too large, a trap in the module, the zero PreparedFlag
// and a call after Close are ERROR results. The result shape is
// EvaluateFlag's except for those errors: they carry no metadata, where
// EvaluateFlag's carry the flag-set metadata, which is the host's to add
// here. FlagMetadata is never nil, and the result is the caller's to
// modify.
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
		if err := e.tidyCache(ctx, inst); err != nil {
			return err
		}
		contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
		if err != nil {
			return err
		}
		compiled, err := e.evaluateCachedBin(ctx, inst, p.entry, contextPtr, contextLen, out)
		if compiled {
			inst.preparedLen++
		}
		return err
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
// without WASM (static, disabled) and the zero value are ignored, and so is
// every call after Close. Use Same to keep the values that a new
// PrepareFlags call left unchanged.
func (e *FlagEvaluator) Forget(flags ...PreparedFlag) {
	if e.closed.Load() {
		return
	}
	hashes := make([]uint64, 0, len(flags))
	for _, p := range flags {
		if p.pre == nil && p.entry.bin != nil {
			hashes = append(hashes, p.entry.hash)
		}
	}
	e.forgets.add(hashes)
}

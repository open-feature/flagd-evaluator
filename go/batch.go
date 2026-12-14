package evaluator

// Batch evaluation, for bulk requests (OFREP bulk, flagd's ResolveAll):
// EvaluateAll evaluates every flag of the current configuration,
// EvaluatePreparedFlags a host's prepared flags, each with one pool checkout
// for the whole batch. Flags answered on the host (static, disabled,
// context-independent) need no instance at all. The others go to the module
// in one call (eval_cached_batch_bin, or evaluate_by_index_batch_bin in
// stateful mode): the context is serialized, written and parsed once, in
// full rather than filtered per flag, and every flag is evaluated against
// it. Flags missing from the instance's compile cache are compiled
// afterwards, one eval_compile_bin call each, as for a single evaluation.

import (
	"context"
	"encoding/binary"
	"fmt"
	"sort"
)

// EvaluateAll evaluates every flag of the current configuration and returns
// the results by flag key. Each result is the one EvaluateFlag gives for
// that flag and context: disabled flags included (reason DISABLED; a host
// that leaves them out of a bulk response drops them), errors as ERROR
// results. All results come from the same configuration, even while an
// UpdateState runs. The map is empty before the first configuration.
//
// The flags that need WASM are evaluated with one pool checkout and, in the
// steady state, one call into the module: much cheaper than an EvaluateFlag
// per flag, above all when the pool is busy. The results and their
// FlagMetadata (never nil) are the caller's to modify.
func (e *FlagEvaluator) EvaluateAll(ctx map[string]interface{}) map[string]*EvaluationResult {
	snap := e.cache.Load()
	if !snap.loaded {
		return map[string]*EvaluationResult{}
	}
	closed := e.closed.Load()
	var inst *wasmInstance
	var instErr error
	if !closed && len(snap.batchList().keys) > 0 {
		// As in evaluateFlagInto: the instance and the snapshot must be of
		// the same generation (stateful mode: the indices are its).
		inst, instErr = e.pool.get()
		for instErr == nil && inst.image != snap.image {
			if snap = e.cache.Load(); inst.image == snap.image {
				break
			}
			e.pool.put(inst)
			inst, instErr = e.pool.get()
		}
		if instErr == nil {
			defer e.pool.put(inst) // a trapped instance is retired, never pooled
		}
	}

	b := snap.batchList()
	results := make(map[string]*EvaluationResult, len(b.static)+len(b.keys))
	fail := func(out *EvaluationResult, code, message string) {
		errorResult(snap, out, code, message)
		if snap.notFound != nil {
			snap.notFound.own(out) // the snapshot's metadata, copied
		}
	}
	out := make([]EvaluationResult, len(b.keys))
	for _, k := range b.static {
		if closed {
			r := new(EvaluationResult)
			fail(r, ErrorGeneral, errClosedMessage)
			results[k] = withMetadata(r)
		} else {
			shared := snap.preEvaluated[k]
			results[k] = withMetadata(shared.own(&shared.res))
		}
	}
	switch {
	case closed:
		for i := range out {
			fail(&out[i], ErrorGeneral, errClosedMessage)
		}
	case len(b.keys) == 0:
	case instErr != nil:
		for i := range out {
			fail(&out[i], ErrorGeneral, "no WASM instance available: "+instErr.Error())
		}
	default:
		e.evaluateBatchOn(e.ctx, inst, &b.items, ctx, out, batchRun{fail: fail, snap: snap, keys: b.keys})
	}
	for i, k := range b.keys {
		results[k] = withMetadata(&out[i])
	}
	return results
}

// EvaluatePreparedFlags evaluates prepared flags with one context and
// returns their results in the order of flags: result i is the one
// EvaluatePrepared gives for flags[i]. Flags answered from their values
// need no WASM; the others are evaluated with one pool checkout and, in the
// steady state, one call into the module. The results and their
// FlagMetadata (never nil) are the caller's to modify.
func (e *FlagEvaluator) EvaluatePreparedFlags(flags []PreparedFlag, ctx map[string]interface{}) []*EvaluationResult {
	results := make([]*EvaluationResult, len(flags))
	if e.closed.Load() {
		for i := range results {
			results[i] = withMetadata(hostError(nil, ErrorGeneral, errClosedMessage))
		}
		return results
	}
	var items batchItems
	var pos []int // the index in flags of each item
	for i, p := range flags {
		switch {
		case p.pre != nil:
			results[i] = p.pre.own(&p.pre.res)
		case p.entry.bin == nil:
			results[i] = hostError(nil, ErrorGeneral, "flag is not prepared (zero PreparedFlag)")
		default:
			pos = append(pos, i)
			items.entries = append(items.entries, p.entry)
			items.plans = append(items.plans, p.plan)
			items.ids = binary.LittleEndian.AppendUint64(items.ids, p.entry.hash)
		}
	}
	if len(pos) > 0 {
		out := make([]EvaluationResult, len(pos))
		fail := func(out *EvaluationResult, code, message string) { hostError(out, code, message) }
		if inst, err := e.pool.get(); err != nil {
			for j := range out {
				fail(&out[j], ErrorGeneral, "no WASM instance available: "+err.Error())
			}
		} else {
			e.evaluateBatchOn(e.ctx, inst, &items, ctx, out, batchRun{fail: fail, prepared: true})
			e.pool.put(inst) // a trapped instance is retired, never pooled
		}
		for j, i := range pos {
			results[i] = &out[j]
		}
	}
	for _, r := range results {
		withMetadata(r)
	}
	return results
}

// withMetadata gives a result without metadata an empty map, never nil.
func withMetadata(r *EvaluationResult) *EvaluationResult {
	if r.FlagMetadata == nil {
		r.FlagMetadata = map[string]interface{}{}
	}
	return r
}

// batchItems are the flags of a batch that need WASM, in batch order.
type batchItems struct {
	ids     []byte         // little-endian u64 hashes (compile cache) or u32 indices (stateful)
	entries []cacheEntry   // compile cache: each flag's payload, hash and variant table
	indices []uint32       // stateful: each flag's index
	flags   []*binaryFlag  // stateful: each flag's variant table (nil: none)
	plans   []*contextPlan // each flag's context keys (nil: the whole context)
}

// snapshotBatch is a snapshot's flags laid out for EvaluateAll.
type snapshotBatch struct {
	static []string // answered on the host (pre-evaluated)
	keys   []string // evaluated in WASM: the key of each item
	items  batchItems
}

// batchList returns the snapshot's flags laid out for EvaluateAll, building
// them on first use.
func (s *cacheSnapshot) batchList() *snapshotBatch {
	s.batchOnce.Do(func() { s.batch = buildSnapshotBatch(s) })
	return s.batch
}

func buildSnapshotBatch(s *cacheSnapshot) *snapshotBatch {
	b := &snapshotBatch{static: make([]string, 0, len(s.preEvaluated))}
	for k := range s.preEvaluated {
		b.static = append(b.static, k)
	}
	sort.Strings(b.static)
	if s.cacheFlags != nil {
		for k := range s.cacheFlags {
			b.keys = append(b.keys, k)
		}
		sort.Strings(b.keys)
		for _, k := range b.keys {
			entry := s.cacheFlags[k]
			b.items.entries = append(b.items.entries, entry)
			b.items.ids = binary.LittleEndian.AppendUint64(b.items.ids, entry.hash)
			b.items.plans = append(b.items.plans, s.requiredCtxKey[k])
		}
		return b
	}
	for k := range s.flagIndex {
		if _, static := s.preEvaluated[k]; !static {
			b.keys = append(b.keys, k)
		}
	}
	sort.Slice(b.keys, func(i, j int) bool { return s.flagIndex[b.keys[i]] < s.flagIndex[b.keys[j]] })
	for _, k := range b.keys {
		idx := s.flagIndex[k]
		var f *binaryFlag
		if int(idx) < len(s.binTable) {
			f = s.binTable[idx]
		}
		b.items.indices = append(b.items.indices, idx)
		b.items.flags = append(b.items.flags, f)
		b.items.ids = binary.LittleEndian.AppendUint32(b.items.ids, idx)
		b.items.plans = append(b.items.plans, s.requiredCtxKey[k])
	}
	return b
}

// batchRun says how evaluateBatchOn reports a failure and which compile
// cache it uses.
type batchRun struct {
	// fail writes an ERROR result that is not the flag's own (the result
	// shape of the single evaluation: with the flag-set metadata for
	// EvaluateAll, without for prepared flags).
	fail func(out *EvaluationResult, code, message string)
	// snap is the snapshot of an EvaluateAll and keys its flag key per
	// item (see noteCompiled); nil for prepared flags.
	snap *cacheSnapshot
	keys []string
	// prepared counts each flag compiled for the batch as a prepared flag
	// (wasmInstance.preparedLen), right after its compile, as
	// EvaluatePrepared does: a cache cleared mid-batch resets the count.
	prepared bool
}

// key returns item i's flag key (empty for prepared flags).
func (r batchRun) key(i int) string {
	if i < len(r.keys) {
		return r.keys[i]
	}
	return ""
}

// evaluateBatchOn evaluates items on a checked-out instance and writes
// item i's result to out[i] (out zeroed: a result with an empty Reason is
// not written yet).
//
// The context is sent once, in full. When it cannot be serialized, is over
// the limit, or the module rejects it (a value it cannot parse, such as one
// nested too deep, under a key no rule may read), each flag is evaluated on
// its own with its filtered context instead, as a single evaluation would,
// so the results stay the same. A trap fails the flags not evaluated yet.
func (e *FlagEvaluator) evaluateBatchOn(ctx context.Context, inst *wasmInstance, items *batchItems, evalCtx map[string]interface{}, out []EvaluationResult, run batchRun) {
	failRest := func(err error) {
		for i := range out {
			if out[i].Reason == "" {
				run.fail(&out[i], ErrorGeneral, err.Error())
			}
		}
	}
	defer func() {
		if r := recover(); r != nil {
			inst.trapped = true
			failRest(fmt.Errorf("WASM panic: %v", r))
		}
	}()
	cached := items.entries != nil
	if cached {
		if err := e.tidyCache(ctx, inst); err != nil {
			failRest(err)
			return
		}
	}

	contextBytes, ok := fullContext(inst, evalCtx)
	if !ok {
		e.evaluateEachOn(ctx, inst, items, evalCtx, out, run)
		return
	}
	contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
	if err != nil {
		failRest(err)
		return
	}
	idsPtr, err := inst.writeBatchIDs(ctx, items.ids)
	if err != nil {
		failRest(err)
		return
	}
	fn, name := inst.evalIndexBatchFn, "evaluate_by_index_batch_bin"
	if cached {
		fn, name = inst.evalCachedBatchFn, "eval_cached_batch_bin"
	}
	now := nowSeconds()
	packed, err := inst.call(ctx, fn, uint64(idsPtr), uint64(len(items.ids)), uint64(contextPtr), uint64(contextLen), now)
	if err != nil {
		failRest(fmt.Errorf("%s call failed: %w", name, err))
		return
	}
	ptr, n := unpackPtrLen(packed)
	// A view of the module's buffer: decode it before the next call (a
	// compile may grow the memory). A status word, then the codes.
	view, ok := inst.module.Memory().Read(ptr, n)
	if !ok || len(view) < 4+4*len(out) {
		failRest(fmt.Errorf("%s output of %d bytes at %d is unreadable", name, n, ptr))
		return
	}
	if binary.LittleEndian.Uint32(view) != batchOK {
		// The module could not parse the full context; the flags' filtered
		// contexts may be fine.
		e.evaluateEachOn(ctx, inst, items, evalCtx, out, run)
		return
	}
	view = view[4:]
	messages := view[4*len(out):]
	var misses []int
	for i := range out {
		code := binary.LittleEndian.Uint32(view[4*i:])
		var message string
		if code&binHasMessage != 0 {
			if len(messages) < 4 || uint64(len(messages)-4) < uint64(binary.LittleEndian.Uint32(messages)) {
				failRest(fmt.Errorf("%s output is truncated", name))
				return
			}
			m := binary.LittleEndian.Uint32(messages)
			message = string(messages[4 : 4+m])
			messages = messages[4+m:]
		}
		if cached && code == binCacheMiss {
			misses = append(misses, i)
			continue
		}
		var f *binaryFlag
		if cached {
			f = items.entries[i].bin
		} else {
			f = items.flags[i]
		}
		if f == nil || !decodeCode(code, message, f, &out[i]) {
			out[i] = EvaluationResult{Reason: ReasonError, ErrorCode: ErrorGeneral,
				ErrorMessage: fmt.Sprintf("binary result %#x does not fit the variant table", code)}
		}
	}
	for _, i := range misses {
		// As tidyCache does before a single evaluation (the forget log was
		// applied above; applying it here would overwrite the context).
		if e.compileCacheLimit > 0 && inst.cacheLen >= e.compileCacheLimit {
			if err := e.clearCache(ctx, inst); err != nil {
				failRest(err)
				return
			}
		}
		code, compiled, err := e.compileBin(ctx, inst, items.entries[i], contextPtr, contextLen, now)
		if err != nil {
			failRest(err)
			return
		}
		if compiled && run.prepared {
			inst.preparedLen++
		}
		if compiled {
			e.noteCompiled(inst, run.snap, run.key(i), items.entries[i].hash)
		}
		decodeBinaryOrError(ctx, inst, code, items.entries[i].bin, &out[i])
	}
}

// batchOK is the status word of a batch output whose context the module
// read and parsed (binary_result::BATCH_OK).
const batchOK = 0

// evaluateEachOn evaluates the items one by one on a checked-out instance,
// each with its filtered context, as single evaluations do (the batch's
// context cannot be sent in full).
func (e *FlagEvaluator) evaluateEachOn(ctx context.Context, inst *wasmInstance, items *batchItems, evalCtx map[string]interface{}, out []EvaluationResult, run batchRun) {
	cached := items.entries != nil
	for i := range out {
		contextBytes, cerr := serializeContext(inst, evalCtx, items.plans[i])
		if cerr != "" {
			run.fail(&out[i], ErrorInvalidContext, cerr)
			continue
		}
		var err error
		if cached {
			err = func() error {
				if err := e.tidyCache(ctx, inst); err != nil {
					return err
				}
				contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
				if err != nil {
					return err
				}
				compiled, err := e.evaluateCachedBin(ctx, inst, items.entries[i], contextPtr, contextLen, &out[i])
				if compiled && run.prepared {
					inst.preparedLen++
				}
				if compiled {
					e.noteCompiled(inst, run.snap, run.key(i), items.entries[i].hash)
				}
				return err
			}()
		} else {
			err = evaluateByIndexBin(ctx, inst, items.indices[i], items.flags[i], contextBytes, &out[i])
		}
		if err != nil {
			// A trap: the instance is retired, the rest cannot run on it.
			for j := i; j < len(out); j++ {
				run.fail(&out[j], ErrorGeneral, err.Error())
			}
			return
		}
	}
}

// fullContext serializes the whole context (but a caller's $flagd) into the
// instance's scratch buffer, for every flag of a batch. ok is false when it
// cannot be serialized or is over the limit: the flags' filtered contexts
// may still be fine.
func fullContext(inst *wasmInstance, evalCtx map[string]interface{}) (b []byte, ok bool) {
	if len(evalCtx) == 0 {
		return nil, true
	}
	b, err := appendFullContext(inst.ctxScratch[:0], evalCtx)
	inst.keepScratch(b)
	if err != nil || len(b) > maxContextSize {
		return nil, false
	}
	return b, true
}

// writeBatchIDs writes a batch's ids into the instance's batch buffer,
// allocating or growing it first when it is too small, and returns its
// pointer.
func (inst *wasmInstance) writeBatchIDs(ctx context.Context, ids []byte) (uint32, error) {
	if uint64(len(ids)) > uint64(inst.batchCap) {
		// Geometric growth: a host whose batches grow reallocates rarely.
		size := max(uint32(len(ids)), 2*inst.batchCap, 1024)
		if inst.batchCap > 0 {
			if _, err := inst.call(ctx, inst.deallocFn, uint64(inst.batchPtr), uint64(inst.batchCap)); err != nil {
				return 0, fmt.Errorf("dealloc call failed: %w", err)
			}
			inst.batchPtr, inst.batchCap = 0, 0
		}
		ptr, err := inst.call(ctx, inst.allocFn, uint64(size))
		if err != nil {
			return 0, fmt.Errorf("alloc call failed: %w", err)
		}
		if uint32(ptr) == 0 {
			inst.trapped = true
			return 0, fmt.Errorf("alloc of %d bytes failed", size)
		}
		inst.batchPtr, inst.batchCap = uint32(ptr), size
	}
	if len(ids) > 0 && !inst.module.Memory().Write(inst.batchPtr, ids) {
		inst.trapped = true
		return 0, fmt.Errorf("memory write failed at ptr=%d len=%d", inst.batchPtr, len(ids))
	}
	return inst.batchPtr, nil
}

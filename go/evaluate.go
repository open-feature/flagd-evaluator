package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"
)

// EvaluateFlag evaluates a flag and returns the full result. It never fails:
// an unknown flag, a context that cannot be serialized or is too large, a
// trap in the module and a call after Close are all ERROR results with an
// error code (see the README's error table). FlagMetadata is never nil, and
// Variant is "" when there is none. The result is the caller's: it, its
// FlagMetadata and an object or array Value may be modified without
// affecting later evaluations.
func (e *FlagEvaluator) EvaluateFlag(flagKey string, ctx map[string]interface{}) *EvaluationResult {
	res, shared, _ := e.evaluateFlagInto(flagKey, ctx, nil)
	if shared != nil {
		// Answered from the snapshot: hand out copies, never what it holds.
		res = shared.own(res)
	}
	if res.FlagMetadata == nil {
		// No metadata is an empty map, never nil (OF 1.4.14).
		res.FlagMetadata = map[string]interface{}{}
	}
	return res
}

// evaluateFlagInto evaluates a flag. A result produced by WASM is written to
// out (allocated when nil), so a caller that only reads the result can keep
// it on its stack. Results answered on the host are the snapshot's in whole
// (the cached result of a static or disabled flag) or in part (the metadata
// of FLAG_NOT_FOUND), and read-only: shared then says which, and callers
// that hand the result out copy those parts (sharedResult.own). With a nil
// shared the result, its Value and its FlagMetadata are the caller's.
// snap is the snapshot the result was answered from. Every failure is an
// ERROR result (errorResult).
func (e *FlagEvaluator) evaluateFlagInto(flagKey string, ctx map[string]interface{}, out *EvaluationResult) (res *EvaluationResult, shared *sharedResult, snap *cacheSnapshot) {
	if e.closed.Load() {
		snap = e.cache.Load()
		return errorResult(snap, out, ErrorGeneral, errClosedMessage), snap.notFound, snap
	}

	// Load caches atomically (lock-free)
	snap = e.cache.Load()

	// Fast path: pre-evaluated cache hit (static/disabled flags)
	if cached, ok := snap.preEvaluated[flagKey]; ok {
		return &cached.res, cached, snap
	}

	// Unknown flags (and every flag before the first configuration) are
	// answered here, without WASM (any key length).
	var entry cacheEntry
	if snap.cacheFlags != nil {
		var ok bool
		if entry, ok = snap.cacheFlags[flagKey]; !ok {
			return flagNotFound(snap, flagKey, out), snap.notFound, snap
		}
	} else if _, ok := snap.flagIndex[flagKey]; !ok {
		// Stateful mode: every flag of the configuration has an index.
		return flagNotFound(snap, flagKey, out), snap.notFound, snap
	}

	// Acquire an instance of the snapshot's generation. If an UpdateState
	// completed between cache.Load() and the acquire, the instance is newer:
	// reload the snapshot, whose indices match it. If one completes after the
	// acquire, the instance is older: return it (the pool retires it) and
	// take another. (Compile-cache mode: every generation has the same image.)
	inst, err := e.pool.get()
	if err != nil {
		return errorResult(snap, out, ErrorGeneral, "no WASM instance available: "+err.Error()), snap.notFound, snap
	}
	if inst.image != snap.image {
		for {
			snap = e.cache.Load()
			if inst.image == snap.image {
				break
			}
			e.pool.put(inst)
			if inst, err = e.pool.get(); err != nil {
				return errorResult(snap, out, ErrorGeneral, "no WASM instance available: "+err.Error()), snap.notFound, snap
			}
		}
		// Re-check pre-eval cache — flag may now be static, or gone
		if cached, ok := snap.preEvaluated[flagKey]; ok {
			e.pool.put(inst)
			return &cached.res, cached, snap
		}
		if _, ok := snap.flagIndex[flagKey]; !ok {
			e.pool.put(inst)
			return flagNotFound(snap, flagKey, out), snap.notFound, snap
		}
	}
	// A trapped instance is retired here, never pooled.
	defer func() { e.pool.put(inst) }()

	contextBytes, cerr := serializeContext(inst, ctx, snap.requiredCtxKey[flagKey])
	if cerr != "" {
		return errorResult(snap, out, ErrorInvalidContext, cerr), snap.notFound, snap
	}

	if out == nil {
		out = new(EvaluationResult)
	}
	if snap.cacheFlags != nil {
		err = e.evaluateCached(e.ctx, inst, snap, flagKey, entry, contextBytes, out)
	} else {
		flagIndex := snap.flagIndex[flagKey]
		var flag *binaryFlag
		if int(flagIndex) < len(snap.binTable) {
			flag = snap.binTable[flagIndex]
		}
		err = evaluateByIndexBin(e.ctx, inst, flagIndex, flag, contextBytes, out)
	}
	if err != nil {
		// A trap (the pool retires the instance) or a failed write.
		return errorResult(snap, out, ErrorGeneral, err.Error()), snap.notFound, snap
	}
	return out, nil, snap
}

// serializeContext serializes ctx into the instance's reusable scratch
// buffer: filtered to the flag's required keys when they are known (plan
// non-nil), else in full. An empty context is sent as none. The module adds
// $flagd (replacing a caller's), no default targetingKey. A value
// JSON cannot represent, and a context over the limit (measured on what is
// sent), return the INVALID_CONTEXT message instead, without calling the
// module.
func serializeContext(inst *wasmInstance, ctx map[string]interface{}, plan *contextPlan) ([]byte, string) {
	if len(ctx) == 0 {
		return nil, ""
	}
	var contextBytes []byte
	var err error
	if plan != nil {
		contextBytes, err = appendFilteredContext(inst.ctxScratch[:0], ctx, plan)
	} else {
		contextBytes, err = appendFullContext(inst.ctxScratch[:0], ctx)
	}
	inst.keepScratch(contextBytes)
	if err != nil {
		return nil, "evaluation context cannot be serialized: " + err.Error()
	}
	if len(contextBytes) > maxContextSize {
		return nil, "evaluation context of " + strconv.Itoa(len(contextBytes)) + " bytes exceeds the maximum of " + strconv.Itoa(maxContextSize) + " bytes"
	}
	return contextBytes, ""
}

// errorResult writes an ERROR result with the given code and message to out
// (allocated when nil). The failure is not the flag's, so its metadata is
// the flag set's, as for FLAG_NOT_FOUND: the snapshot's shared map, which
// snap.notFound says how to copy (return it as the shared result).
func errorResult(snap *cacheSnapshot, out *EvaluationResult, code, message string) *EvaluationResult {
	if out == nil {
		out = new(EvaluationResult)
	}
	*out = EvaluationResult{Reason: ReasonError, ErrorCode: code, ErrorMessage: message,
		FlagMetadata: snap.notFoundMeta}
	return out
}

// flagNotFound is the ERROR/FLAG_NOT_FOUND result of the core for a flag that is
// not in the configuration, written to out (allocated when nil). Its
// FlagMetadata is the snapshot's shared map (snap.notFound says how to copy
// it). Before the first configuration
// it is the core's error for an evaluation without state.
func flagNotFound(snap *cacheSnapshot, flagKey string, out *EvaluationResult) *EvaluationResult {
	if out == nil {
		out = new(EvaluationResult)
	}
	if !snap.loaded {
		*out = EvaluationResult{Reason: ReasonError, ErrorCode: ErrorFlagNotFound,
			ErrorMessage: "Flag state not initialized. Load a flag configuration first."}
		return out
	}
	*out = EvaluationResult{Reason: ReasonError, ErrorCode: ErrorFlagNotFound,
		ErrorMessage: "Flag '" + flagKey + "' not found in configuration",
		FlagMetadata: snap.notFoundMeta}
	return out
}

// evaluateByIndexBin calls the evaluate_by_index_bin WASM export and rebuilds
// the result from the code and the flag's variant table: one WASM call, no
// result memory.
func evaluateByIndexBin(ctx context.Context, inst *wasmInstance, flagIndex uint32, flag *binaryFlag, contextBytes []byte, out *EvaluationResult) (err error) {
	defer func() {
		if r := recover(); r != nil {
			inst.trapped = true
			err = fmt.Errorf("WASM panic: %v", r)
		}
	}()

	contextPtr, contextLen, err := inst.writeContext(ctx, contextBytes)
	if err != nil {
		return err
	}
	code, err := inst.call(ctx, inst.evalByIndexBinFn, uint64(flagIndex), uint64(contextPtr), uint64(contextLen), nowSeconds())
	if err != nil {
		return fmt.Errorf("evaluate_by_index_bin call failed: %w", err)
	}
	decodeBinaryOrError(ctx, inst, uint32(code), flag, out)
	return nil
}

// nowSeconds is the current Unix time in seconds, the evaluation exports'
// timestamp argument: the module sets $flagd.timestamp to it.
func nowSeconds() uint64 {
	return uint64(time.Now().Unix())
}

// appendFilteredContext appends a JSON context with only the flag's required
// keys to b; keys come pre-escaped from the plan. The module adds $flagd.
// It fails for a value JSON cannot represent.
func appendFilteredContext(b []byte, ctx map[string]interface{}, plan *contextPlan) ([]byte, error) {
	if plan.walkContext(len(ctx)) {
		return appendContextWalk(b, ctx, plan)
	}
	return appendPlanWalk(b, ctx, plan)
}

// appendPlanWalk writes the filtered context by looking up each plan key in
// the context.
func appendPlanWalk(b []byte, ctx map[string]interface{}, plan *contextPlan) ([]byte, error) {
	b = append(b, '{')
	for i, key := range plan.keys {
		val, exists := ctx[key]
		if !exists {
			continue
		}
		var err error
		if b, err = appendField(b, plan, i, val); err != nil {
			return b, err
		}
	}
	return closeObject(b), nil
}

// appendContextWalk writes the same document as appendPlanWalk by walking
// the context (#343): a rule may read thousands of keys of a context that
// has two. The plan positions of the context's keys (binary search in the
// sorted plan), sorted, give the plan walk's order and its first error.
// The plan must be sorted.
func appendContextWalk(b []byte, ctx map[string]interface{}, plan *contextPlan) ([]byte, error) {
	b = append(b, '{')
	var buf [16]int32
	found := buf[:0]
	for key := range ctx {
		if i, ok := slices.BinarySearch(plan.keys, key); ok {
			found = append(found, int32(i))
		}
	}
	slices.Sort(found)
	for _, i := range found {
		var err error
		if b, err = appendField(b, plan, int(i), ctx[plan.keys[i]]); err != nil {
			return b, err
		}
	}
	return closeObject(b), nil
}

// appendField appends the plan's i-th key with its value and a comma.
func appendField(b []byte, plan *contextPlan, i int, val interface{}) ([]byte, error) {
	b = append(b, plan.fields[i]...)
	b, err := appendJSONValue(b, val)
	if err != nil {
		return b, fmt.Errorf("key %q: %w", plan.keys[i], err)
	}
	return append(b, ','), nil
}

// appendFullContext appends the whole context but a caller's $flagd (the
// module replaces it anyway). Used for flags whose required keys are unknown.
// It fails for a value JSON cannot represent.
func appendFullContext(b []byte, ctx map[string]interface{}) ([]byte, error) {
	b = append(b, '{')
	for key, val := range ctx {
		if key == "$flagd" {
			continue
		}
		b = append(b, '"')
		b = appendEscapedJSONString(b, key)
		b = append(b, `":`...)
		var err error
		if b, err = appendJSONValue(b, val); err != nil {
			return b, fmt.Errorf("key %q: %w", key, err)
		}
		b = append(b, ',')
	}
	return closeObject(b), nil
}

// closeObject ends an object written as fields that each end with a comma.
func closeObject(b []byte) []byte {
	if b[len(b)-1] == ',' {
		b[len(b)-1] = '}'
		return b
	}
	return append(b, '}')
}

// appendJSONValue appends a JSON-encoded value to b. For simple types it
// avoids json.Marshal overhead. It fails, as json.Marshal does, for a value
// JSON cannot represent: NaN or an infinity, a cycle, a channel or a function.
func appendJSONValue(b []byte, val interface{}) ([]byte, error) {
	switch v := val.(type) {
	case string:
		b = append(b, '"')
		b = appendEscapedJSONString(b, v)
		return append(b, '"'), nil
	case bool:
		return strconv.AppendBool(b, v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return b, errUnsupportedFloat(v)
		}
		return strconv.AppendFloat(b, v, 'f', -1, 64), nil
	case float32:
		if f := float64(v); math.IsNaN(f) || math.IsInf(f, 0) {
			return b, errUnsupportedFloat(f)
		}
		return strconv.AppendFloat(b, float64(v), 'f', -1, 32), nil
	case int:
		return strconv.AppendInt(b, int64(v), 10), nil
	case int64:
		return strconv.AppendInt(b, v, 10), nil
	case nil:
		return append(b, "null"...), nil
	default:
		// Fall back to json.Marshal for complex types
		data, err := json.Marshal(v)
		if err != nil {
			return b, err
		}
		return append(b, data...), nil
	}
}

func errUnsupportedFloat(f float64) error {
	return fmt.Errorf("unsupported value: %v", f)
}

// appendEscapedJSONString appends s with JSON special characters escaped.
func appendEscapedJSONString(b []byte, s string) []byte {
	const hex = "0123456789abcdef"
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '"' && c != '\\' && c >= 0x20 {
			continue
		}
		b = append(b, s[start:i]...)
		switch c {
		case '"':
			b = append(b, '\\', '"')
		case '\\':
			b = append(b, '\\', '\\')
		case '\n':
			b = append(b, '\\', 'n')
		case '\r':
			b = append(b, '\\', 'r')
		case '\t':
			b = append(b, '\\', 't')
		default:
			b = append(b, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		}
		start = i + 1
	}
	return append(b, s[start:]...)
}

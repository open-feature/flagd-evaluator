package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// EvaluateFlag evaluates a flag and returns the full result. The result is
// the caller's: it, its FlagMetadata and an object or array Value may be
// modified without affecting later evaluations.
func (e *FlagEvaluator) EvaluateFlag(flagKey string, ctx map[string]interface{}) (*EvaluationResult, error) {
	res, shared, _, err := e.evaluateFlagInto(flagKey, ctx, nil)
	if shared != nil {
		// Answered from the snapshot: hand out copies, never what it holds.
		return shared.own(res), nil
	}
	return res, err
}

// EvaluateBool evaluates a boolean flag. Returns defaultValue on error.
func (e *FlagEvaluator) EvaluateBool(flagKey string, ctx map[string]interface{}, defaultValue bool) bool {
	result, err := e.evaluateFlag(flagKey, ctx)
	if err != nil || result.IsError() || result.Value == nil {
		return defaultValue
	}
	if v, ok := result.Value.(bool); ok {
		return v
	}
	return defaultValue
}

// EvaluateString evaluates a string flag. Returns defaultValue on error.
func (e *FlagEvaluator) EvaluateString(flagKey string, ctx map[string]interface{}, defaultValue string) string {
	result, err := e.evaluateFlag(flagKey, ctx)
	if err != nil || result.IsError() || result.Value == nil {
		return defaultValue
	}
	if v, ok := result.Value.(string); ok {
		return v
	}
	return defaultValue
}

// EvaluateInt evaluates an integer flag. Returns defaultValue on error.
func (e *FlagEvaluator) EvaluateInt(flagKey string, ctx map[string]interface{}, defaultValue int64) int64 {
	result, err := e.evaluateFlag(flagKey, ctx)
	if err != nil || result.IsError() || result.Value == nil {
		return defaultValue
	}
	// JSON numbers unmarshal as float64
	if v, ok := result.Value.(float64); ok {
		return int64(v)
	}
	return defaultValue
}

// EvaluateFloat evaluates a float flag. Returns defaultValue on error.
func (e *FlagEvaluator) EvaluateFloat(flagKey string, ctx map[string]interface{}, defaultValue float64) float64 {
	result, err := e.evaluateFlag(flagKey, ctx)
	if err != nil || result.IsError() || result.Value == nil {
		return defaultValue
	}
	if v, ok := result.Value.(float64); ok {
		return v
	}
	return defaultValue
}

// evaluateFlag is the internal evaluation pipeline.
func (e *FlagEvaluator) evaluateFlag(flagKey string, ctx map[string]interface{}) (*EvaluationResult, error) {
	res, _, _, err := e.evaluateFlagInto(flagKey, ctx, nil)
	return res, err
}

// evaluateFlagInto evaluates a flag. A result produced by WASM is written to
// out (allocated when nil), so a caller that only reads the result can keep
// it on its stack. Results answered on the host are the snapshot's in whole
// (the cached result of a static or disabled flag) or in part (the metadata
// of FLAG_NOT_FOUND), and read-only: shared then says which, and callers
// that hand the result out copy those parts (sharedResult.own). With a nil
// shared the result, its Value and its FlagMetadata are the caller's.
func (e *FlagEvaluator) evaluateFlagInto(flagKey string, ctx map[string]interface{}, out *EvaluationResult) (res *EvaluationResult, shared *sharedResult, snap *cacheSnapshot, err error) {
	// Load caches atomically (lock-free)
	snap = e.cache.Load()

	// Fast path: pre-evaluated cache hit (static/disabled flags)
	if cached, ok := snap.preEvaluated[flagKey]; ok {
		return &cached.res, cached, snap, nil
	}

	// Unknown flags (and every flag before the first configuration) are
	// answered here, without WASM (any key length).
	var entry cacheEntry
	if snap.cacheFlags != nil {
		var ok bool
		if entry, ok = snap.cacheFlags[flagKey]; !ok {
			return flagNotFound(snap, flagKey, out), snap.notFound, snap, nil
		}
	} else if _, ok := snap.flagIndex[flagKey]; !ok {
		// Stateful mode: every flag of the configuration has an index.
		return flagNotFound(snap, flagKey, out), snap.notFound, snap, nil
	}

	// Acquire an instance of the snapshot's generation. If an UpdateState
	// completed between cache.Load() and the acquire, the instance is newer:
	// reload the snapshot, whose indices match it. If one completes after the
	// acquire, the instance is older: return it (the pool retires it) and
	// take another. (Compile-cache mode: every generation has the same image.)
	inst, err := e.pool.get()
	if err != nil {
		return nil, nil, snap, err
	}
	if inst.image != snap.image {
		for {
			snap = e.cache.Load()
			if inst.image == snap.image {
				break
			}
			e.pool.put(inst)
			if inst, err = e.pool.get(); err != nil {
				return nil, nil, snap, err
			}
		}
		// Re-check pre-eval cache — flag may now be static, or gone
		if cached, ok := snap.preEvaluated[flagKey]; ok {
			e.pool.put(inst)
			return &cached.res, cached, snap, nil
		}
		if _, ok := snap.flagIndex[flagKey]; !ok {
			e.pool.put(inst)
			return flagNotFound(snap, flagKey, out), snap.notFound, snap, nil
		}
	}
	// A trapped instance is retired here, never pooled.
	defer func() { e.pool.put(inst) }()

	// Serialize the context into the instance's reusable scratch buffer:
	// filtered to the flag's required keys when they are known, else in full.
	// An empty context is sent as none. The module adds $flagd (replacing a
	// caller's) and targetingKey ("" when absent).
	var contextBytes []byte
	if len(ctx) > 0 {
		if plan, filtered := snap.requiredCtxKey[flagKey]; filtered {
			contextBytes = appendFilteredContext(inst.ctxScratch[:0], ctx, plan)
		} else {
			contextBytes = appendFullContext(inst.ctxScratch[:0], ctx)
		}
		inst.keepScratch(contextBytes)
	}

	if out == nil {
		out = new(EvaluationResult)
	}
	if snap.cacheFlags != nil {
		err = e.evaluateCached(e.ctx, inst, snap, entry, contextBytes, out)
	} else {
		flagIndex := snap.flagIndex[flagKey]
		var flag *binaryFlag
		if int(flagIndex) < len(snap.binTable) {
			flag = snap.binTable[flagIndex]
		}
		err = evaluateByIndexBin(e.ctx, inst, flagIndex, flag, contextBytes, out)
	}
	if err != nil {
		return nil, nil, snap, err
	}
	return out, nil, snap, nil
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
			ErrorMessage: "Flag state not initialized. Call update_state first."}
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

	contextPtr, contextLen, err := inst.writeContext(contextBytes)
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
// keys to b; keys come pre-escaped from the plan. The module adds $flagd and
// a default targetingKey.
func appendFilteredContext(b []byte, ctx map[string]interface{}, plan *contextPlan) []byte {
	b = append(b, '{')
	for i, key := range plan.keys {
		val, exists := ctx[key]
		if !exists {
			continue
		}
		b = append(b, plan.fields[i]...)
		b = appendJSONValue(b, val)
		b = append(b, ',')
	}
	return closeObject(b)
}

// appendFullContext appends the whole context but a caller's $flagd (the
// module replaces it anyway). Used for flags whose required keys are unknown.
func appendFullContext(b []byte, ctx map[string]interface{}) []byte {
	b = append(b, '{')
	for key, val := range ctx {
		if key == "$flagd" {
			continue
		}
		b = append(b, '"')
		b = appendEscapedJSONString(b, key)
		b = append(b, `":`...)
		b = appendJSONValue(b, val)
		b = append(b, ',')
	}
	return closeObject(b)
}

// closeObject ends an object written as fields that each end with a comma.
func closeObject(b []byte) []byte {
	if b[len(b)-1] == ',' {
		b[len(b)-1] = '}'
		return b
	}
	return append(b, '}')
}

// appendJSONValue appends a JSON-encoded value to b.
// For simple types it avoids json.Marshal overhead.
func appendJSONValue(b []byte, val interface{}) []byte {
	switch v := val.(type) {
	case string:
		b = append(b, '"')
		b = appendEscapedJSONString(b, v)
		return append(b, '"')
	case bool:
		return strconv.AppendBool(b, v)
	case float64:
		return strconv.AppendFloat(b, v, 'f', -1, 64)
	case float32:
		return strconv.AppendFloat(b, float64(v), 'f', -1, 32)
	case int:
		return strconv.AppendInt(b, int64(v), 10)
	case int64:
		return strconv.AppendInt(b, v, 10)
	case nil:
		return append(b, "null"...)
	default:
		// Fall back to json.Marshal for complex types
		data, err := json.Marshal(v)
		if err != nil {
			return append(b, "null"...)
		}
		return append(b, data...)
	}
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

package evaluator

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// EvaluateFlag evaluates a flag and returns the full result.
func (e *FlagEvaluator) EvaluateFlag(flagKey string, ctx map[string]interface{}) (*EvaluationResult, error) {
	return e.evaluateFlag(flagKey, ctx)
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
	res, _, err := e.evaluateFlagInto(flagKey, ctx, nil)
	return res, err
}

// evaluateFlagInto evaluates a flag. A result produced by WASM is written to
// out (allocated when nil), so a caller that only reads the result can keep
// it on its stack. Results answered on the host (pre-evaluated cache, unknown
// flags) are shared or carry shared metadata; fresh reports whether the
// returned result (and its FlagMetadata) is owned by the caller.
func (e *FlagEvaluator) evaluateFlagInto(flagKey string, ctx map[string]interface{}, out *EvaluationResult) (res *EvaluationResult, fresh bool, err error) {
	// Load caches atomically (lock-free)
	snap := e.cache.Load()

	// Fast path: pre-evaluated cache hit (static/disabled flags)
	if cached, ok := snap.preEvaluated[flagKey]; ok {
		return cached, false, nil
	}

	// Unknown flags (and every flag before the first configuration) are
	// answered here, without WASM (any key length).
	var entry cacheEntry
	if snap.cacheFlags != nil {
		var ok bool
		if entry, ok = snap.cacheFlags[flagKey]; !ok {
			return flagNotFound(snap, flagKey, out), false, nil
		}
	} else if _, ok := snap.flagIndex[flagKey]; !ok {
		// Stateful mode: every flag of the configuration has an index.
		return flagNotFound(snap, flagKey, out), false, nil
	}

	// Acquire an instance from the pool
	inst := e.pool.get()
	defer func() { e.pool.put(inst) }()

	// If an UpdateState completed between cache.Load() and pool acquire,
	// the snap has stale indices. Reload to match the instance's generation.
	// (Compile-cache mode: instances carry no state; the snapshot is used as is.)
	if !e.compileCache && snap.generation != inst.generation {
		snap = e.cache.Load()
		// Re-check pre-eval cache — flag may now be static, or gone
		if cached, ok := snap.preEvaluated[flagKey]; ok {
			return cached, false, nil
		}
		if _, ok := snap.flagIndex[flagKey]; !ok {
			return flagNotFound(snap, flagKey, out), false, nil
		}
	}

	// Serialize the context, enriched with targetingKey and $flagd, into the
	// instance's reusable scratch buffer: filtered to the flag's required keys
	// when they are known, else in full. An empty context is sent as none
	// (the module enriches it).
	var contextBytes []byte
	if len(ctx) > 0 {
		if plan, filtered := snap.requiredCtxKey[flagKey]; filtered {
			contextBytes = appendFilteredContext(inst.ctxScratch[:0], ctx, plan)
		} else {
			contextBytes = appendFullContext(inst.ctxScratch[:0], ctx, flagKey)
		}
		inst.keepScratch(contextBytes)
	}

	// Evaluate using the instance.
	// Wrap with a per-call timeout when configured to prevent goroutines from
	// hanging indefinitely inside the wazero interpreter under GC pressure.
	callCtx := e.ctx
	if e.evaluationTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(e.ctx, e.evaluationTimeout)
		defer cancel()
	}

	if out == nil {
		out = new(EvaluationResult)
	}
	if snap.cacheFlags != nil {
		err = e.evaluateCached(callCtx, inst, snap, entry, contextBytes, out)
	} else {
		flagIndex := snap.flagIndex[flagKey]
		var flag *binaryFlag
		if int(flagIndex) < len(snap.binTable) {
			flag = snap.binTable[flagIndex]
		}
		err = evaluateByIndexBin(callCtx, inst, flagIndex, flag, contextBytes, out)
	}
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

// flagNotFound is the FLAG_NOT_FOUND result of the core for a flag that is
// not in the configuration, written to out (allocated when nil). Its
// FlagMetadata is the snapshot's shared map. Before the first configuration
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
	*out = EvaluationResult{Reason: ReasonFlagNotFound, ErrorCode: ErrorFlagNotFound,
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
			err = fmt.Errorf("WASM panic: %v", r)
		}
	}()

	contextPtr, contextLen, err := inst.writeContext(contextBytes)
	if err != nil {
		return err
	}
	code, err := inst.call(ctx, inst.evalByIndexBinFn, uint64(flagIndex), uint64(contextPtr), uint64(contextLen))
	if err != nil {
		return fmt.Errorf("evaluate_by_index_bin call failed: %w", err)
	}
	decodeBinaryOrError(ctx, inst, uint32(code), flag, out)
	return nil
}

// appendFilteredContext appends a JSON context with only the flag's required
// keys, plus targetingKey and $flagd enrichment, to b. Keys and the flag key
// come pre-escaped from the plan.
func appendFilteredContext(b []byte, ctx map[string]interface{}, plan *contextPlan) []byte {
	b = append(b, '{')

	// Write required keys from context (targetingKey and $flagd.* are
	// excluded from the plan).
	for i, key := range plan.keys {
		val, exists := ctx[key]
		if !exists {
			continue
		}
		b = append(b, plan.fields[i]...)
		b = appendJSONValue(b, val)
		b = append(b, ',')
	}

	// Always include targetingKey
	b = append(b, `"targetingKey":`...)
	if tk, ok := ctx["targetingKey"]; ok {
		b = appendJSONValue(b, tk)
	} else {
		b = append(b, `""`...)
	}

	// $flagd enrichment
	b = append(b, plan.flagdPrefix...)
	b = strconv.AppendInt(b, time.Now().Unix(), 10)
	b = append(b, '}', '}')
	return b
}

// appendFullContext appends the whole context, enriched like
// appendFilteredContext: every key but targetingKey and $flagd (a caller's
// $flagd is replaced, as the module does), then targetingKey ("" when absent)
// and $flagd. Used for flags whose required keys are unknown.
func appendFullContext(b []byte, ctx map[string]interface{}, flagKey string) []byte {
	b = append(b, '{')
	for key, val := range ctx {
		if key == "targetingKey" || key == "$flagd" {
			continue
		}
		b = append(b, '"')
		b = appendEscapedJSONString(b, key)
		b = append(b, `":`...)
		b = appendJSONValue(b, val)
		b = append(b, ',')
	}
	b = append(b, `"targetingKey":`...)
	if tk, ok := ctx["targetingKey"]; ok {
		b = appendJSONValue(b, tk)
	} else {
		b = append(b, `""`...)
	}
	b = append(b, `,"$flagd":{"flagKey":"`...)
	b = appendEscapedJSONString(b, flagKey)
	b = append(b, `","timestamp":`...)
	b = strconv.AppendInt(b, time.Now().Unix(), 10)
	b = append(b, '}', '}')
	return b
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

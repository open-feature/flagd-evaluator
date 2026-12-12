package evaluator

// Binary evaluation result (ARCHITECTURE.md, "Binary Evaluation Result").
//
// evaluate_by_index_bin, eval_cached_bin and eval_compile_bin return one
// non-negative i32 instead of a JSON result: no result memory, no dealloc, no
// JSON parse. The host rebuilds the result from the code and a per-flag
// variant table: from the variant_table export after each successful
// update_state (stateful mode), or from the flag's prepare_flags payload
// (compile-cache mode).

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"sort"
)

const (
	binVariantMask = 0xFFFFFF // bits 0-23: variant index
	binNoVariant   = 0xFFFFFF // no variant (value null)
	binReasonShift = 24       // bits 24-26: reason
	binErrorShift  = 27       // bits 27-29: error code
	binFieldMask   = 0x7
	binHasMessage  = 1 << 30    // bit 30: read the message with binary_result_message
	binSignBit     = 1 << 31    // always 0 in a valid code
	binCacheMiss   = 0x07FFFFFF // eval_cached_bin: hash not cached
)

// binReasons maps reason codes 0-5; 6 is unassigned, 7 is not a reason
// (CACHE_MISS).
var binReasons = [8]string{
	ReasonStatic, ReasonDefault, ReasonTargetingMatch, ReasonDisabled,
	ReasonError, ReasonFallback, "", "",
}

// binErrorCodes maps error codes 1-5; 0 is "no error", 6-7 are unassigned.
var binErrorCodes = [8]string{
	"", ErrorFlagNotFound, ErrorParseError, ErrorTypeMismatch, ErrorGeneral, ErrorInvalidContext, "", "",
}

// binaryFlag is one flag's variant table, ready to build results. It is
// shared by all evaluations and never handed out: object and array values
// and the metadata are copied per result so callers get fresh values.
type binaryFlag struct {
	names    []string
	values   []interface{}
	copy     []bool // value is an object or array
	metadata map[string]interface{}
	deepMeta bool          // metadata has an object or array value (permissive validation)
	ints     map[int]int64 // exact values of integers beyond ±2^53, by variant index (exactInteger); nil without any
}

// setExactInts records the exact integers of the raw variant values.
func (f *binaryFlag) setExactInts(raw []json.RawMessage) {
	for i, v := range raw {
		if n, ok := exactInteger(v); ok {
			if f.ints == nil {
				f.ints = map[int]int64{}
			}
			f.ints[i] = n
		}
	}
}

// variantTableEntry is one entry of the variant_table export's JSON array.
type variantTableEntry struct {
	Key          string                 `json:"key"`
	Variants     [][]json.RawMessage    `json:"variants"`
	FlagMetadata map[string]interface{} `json:"flagMetadata"`
}

// newBinaryFlag builds a table entry from [name, value] pairs in table order.
func newBinaryFlag(names []string, values []interface{}, metadata map[string]interface{}) *binaryFlag {
	f := &binaryFlag{names: names, values: values, copy: make([]bool, len(values))}
	for i, v := range values {
		switch v.(type) {
		case map[string]interface{}, []interface{}:
			f.copy[i] = true
		}
	}
	if len(metadata) > 0 {
		f.metadata = metadata
		f.deepMeta = hasContainer(metadata)
	}
	return f
}

// parseVariantTable parses the variant_table export's JSON array and checks
// it against the flag indices of the same update_state. It returns an error
// when the table does not fit them.
func parseVariantTable(data []byte, flagIndices map[string]uint32) ([]*binaryFlag, error) {
	var entries []variantTableEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("failed to parse variant table: %w", err)
	}
	if len(entries) != len(flagIndices) {
		return nil, fmt.Errorf("variant table has %d entries, state has %d flags", len(entries), len(flagIndices))
	}
	table := make([]*binaryFlag, len(entries))
	for key, idx := range flagIndices {
		if int(idx) >= len(entries) || entries[idx].Key != key {
			return nil, fmt.Errorf("variant table does not match flag index %d (%q)", idx, key)
		}
		e := entries[idx]
		names := make([]string, len(e.Variants))
		values := make([]interface{}, len(e.Variants))
		raw := make([]json.RawMessage, len(e.Variants))
		for i, pair := range e.Variants {
			if len(pair) != 2 {
				return nil, fmt.Errorf("variant table entry %q: malformed variant", key)
			}
			if err := json.Unmarshal(pair[0], &names[i]); err != nil {
				return nil, fmt.Errorf("variant table entry %q: %w", key, err)
			}
			if err := json.Unmarshal(pair[1], &values[i]); err != nil {
				return nil, fmt.Errorf("variant table entry %q: %w", key, err)
			}
			raw[i] = pair[1]
		}
		table[idx] = newBinaryFlag(names, values, e.FlagMetadata)
		table[idx].setExactInts(raw)
	}
	return table, nil
}

// binaryFlagFromPayload builds a compile-cache flag's table entry from its
// prepare_flags payload: variants sorted by name byte-wise (sort.Strings,
// as the core does), metadata = the payload's merged metadata.
func binaryFlagFromPayload(payload []byte) (*binaryFlag, error) {
	var p struct {
		Variants map[string]json.RawMessage `json:"variants"`
		Metadata map[string]interface{}     `json:"metadata"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(p.Variants))
	for name := range p.Variants {
		names = append(names, name)
	}
	sort.Strings(names)
	values := make([]interface{}, len(names))
	raw := make([]json.RawMessage, len(names))
	for i, name := range names {
		raw[i] = p.Variants[name]
		if err := json.Unmarshal(raw[i], &values[i]); err != nil {
			return nil, err
		}
	}
	f := newBinaryFlag(names, values, p.Metadata)
	f.setExactInts(raw)
	return f, nil
}

// decodeBinary rebuilds the result a code stands for into out, reading the
// message from inst when the code has one. It returns false for a code that
// does not fit the layout or the table.
func decodeBinary(ctx context.Context, inst *wasmInstance, code uint32, f *binaryFlag, out *EvaluationResult) bool {
	var message string
	if code&binHasMessage != 0 {
		msg, ok := readBinaryMessage(ctx, inst)
		if !ok {
			return false
		}
		message = msg
	}
	return decodeCode(code, message, f, out)
}

// decodeCode rebuilds the result of code and its message (read when bit M is
// set: the error message with an error code, the resolve extras without one).
func decodeCode(code uint32, message string, f *binaryFlag, out *EvaluationResult) bool {
	if code&binSignBit != 0 {
		return false
	}
	reason := binReasons[(code>>binReasonShift)&binFieldMask]
	if reason == "" {
		return false
	}
	errBits := (code >> binErrorShift) & binFieldMask
	errorCode := binErrorCodes[errBits]
	if errBits != 0 && errorCode == "" {
		return false
	}
	*out = EvaluationResult{Reason: reason, ErrorCode: errorCode}
	if index := code & binVariantMask; index != binNoVariant {
		if int(index) >= len(f.names) {
			return false
		}
		out.Variant = f.names[index]
		out.Value = f.values[index]
		if f.ints != nil {
			out.exactInt, out.hasExactInt = f.ints[int(index)]
		}
		if f.copy[index] {
			out.Value = deepCopyJSON(out.Value)
		}
	}
	if f.metadata != nil {
		switch reason {
		case ReasonStatic, ReasonDefault, ReasonTargetingMatch, ReasonDisabled, ReasonFallback:
			out.FlagMetadata = copyMetadata(f.metadata, f.deepMeta)
		}
	}
	out.Reason = publicReason(reason)
	if code&binHasMessage != 0 {
		if errBits != 0 {
			out.ErrorMessage = message
		} else if !applyExtras(message, out) {
			return false
		}
	}
	return true
}

// binExtras is the message of a result without an error that has bit M set:
// the reason and metadata of a resolve targeting result.
type binExtras struct {
	Reason   *string                `json:"reason"`
	Metadata map[string]interface{} `json:"metadata"`
}

// applyExtras applies a resolve result's extras to out: the rule's reason
// replaces the reported reason as is (the FALLBACK to DEFAULT mapping is for
// the core's own reason only), and the rule's metadata is merged over the
// result's copy of the table metadata.
func applyExtras(message string, out *EvaluationResult) bool {
	var extras binExtras
	if err := json.Unmarshal([]byte(message), &extras); err != nil {
		return false
	}
	if extras.Reason != nil {
		out.Reason = *extras.Reason
		out.ruleReason = true
	}
	if len(extras.Metadata) > 0 {
		if out.FlagMetadata == nil {
			out.FlagMetadata = make(map[string]interface{}, len(extras.Metadata))
		}
		maps.Copy(out.FlagMetadata, extras.Metadata)
	}
	return true
}

// decodeBinaryOrError is decodeBinary for a code that must fit the flag's
// table (fetched from the same state): a code that doesn't, or a flag without
// a table entry, is a GENERAL error rather than a guess.
func decodeBinaryOrError(ctx context.Context, inst *wasmInstance, code uint32, f *binaryFlag, out *EvaluationResult) {
	if f != nil && decodeBinary(ctx, inst, code, f, out) {
		return
	}
	*out = EvaluationResult{Reason: ReasonError, ErrorCode: ErrorGeneral,
		ErrorMessage: fmt.Sprintf("binary result %#x does not fit the variant table", code)}
}

// readBinaryMessage copies the message (an error message or resolve extras)
// of the instance's last binary result (a module-owned buffer: not freed).
func readBinaryMessage(ctx context.Context, inst *wasmInstance) (string, bool) {
	packed, err := inst.call(ctx, inst.binMessageFn)
	if err != nil {
		return "", false
	}
	ptr, n := unpackPtrLen(packed)
	view, ok := inst.module.Memory().Read(ptr, n)
	if !ok {
		return "", false
	}
	return string(view), true
}

// fetchVariantTable reads the variant table of inst's current state.
func fetchVariantTable(ctx context.Context, inst *wasmInstance, flagIndices map[string]uint32) ([]*binaryFlag, error) {
	packed, err := inst.call(ctx, inst.variantTableFn)
	if err != nil {
		return nil, fmt.Errorf("variant_table call failed: %w", err)
	}
	ptr, n := unpackPtrLen(packed)
	defer inst.call(ctx, inst.deallocFn, uint64(ptr), uint64(n))
	view, ok := inst.module.Memory().Read(ptr, n)
	if !ok {
		return nil, fmt.Errorf("variant table read failed at ptr=%d len=%d", ptr, n)
	}
	return parseVariantTable(view, flagIndices)
}

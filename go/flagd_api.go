package evaluator

// The flagd-api method set: FlagEvaluator implements flagdapi.Evaluator from
// github.com/open-feature/flagd/api (the Go counterpart of Java's flagd-api
// Evaluator, which the Java FlagEvaluator implements), so the Go flagd provider
// (in-process mode) can use it in place of flagd/core's evaluator. The
// interface uses only builtin and standard-library types, so FlagEvaluator
// satisfies it structurally; this module does not import flagd/api.
// internal/conformance checks the interface at compile time and runs flagd's
// api-testkit against it.

import (
	"context"
	"errors"
	"fmt"
	"math"
)

// ResolutionError is the error the Resolve*Value methods return. ErrorCode is
// a flagd error code: FLAG_NOT_FOUND, PARSE_ERROR, TYPE_MISMATCH, GENERAL,
// INVALID_CONTEXT, or
// another code the core reports.
type ResolutionError struct {
	code    string
	message string
}

// ErrorCode returns the flagd error code.
func (e *ResolutionError) ErrorCode() string { return e.code }

// Message returns the human-readable detail; it may be empty.
func (e *ResolutionError) Message() string { return e.message }

func (e *ResolutionError) Error() string {
	if e.message == "" {
		return e.code
	}
	return e.code + ": " + e.message
}

func resolutionError(code, message string) error {
	return &ResolutionError{code: code, message: message}
}

// SetFlags replaces the flag configuration (flagd-api). On error the previous
// configuration stays in effect.
func (e *FlagEvaluator) SetFlags(flagConfigurationJSON string) error {
	_, err := e.SetFlagsAndGetChangedKeys(flagConfigurationJSON)
	return err
}

// SetFlagsAndGetChangedKeys replaces the flag configuration and returns the
// keys of the flags that were added, removed or changed (flagd-api). On error
// the previous configuration stays in effect.
func (e *FlagEvaluator) SetFlagsAndGetChangedKeys(flagConfigurationJSON string) ([]string, error) {
	res := e.UpdateState(flagConfigurationJSON)
	if !res.Success {
		// Not always the configuration's fault (a closed evaluator, a trap):
		// a neutral prefix, the reason after it.
		return nil, errors.New("flag configuration not applied: " + res.Error)
	}
	return res.ChangedFlags, nil
}

// FlagSetMetadata returns the flag-set (top-level) metadata of the current
// configuration, without $-prefixed keys. It is a copy the caller may modify,
// never nil (empty before the first successful UpdateState), and only a
// successful UpdateState replaces it.
func (e *FlagEvaluator) FlagSetMetadata() map[string]any {
	return flagSetMetadataOf(e.cache.Load())
}

// flagSetMetadataOf is FlagSetMetadata for a given snapshot.
func flagSetMetadataOf(snap *cacheSnapshot) map[string]any {
	if snap == nil || snap.notFoundMeta == nil {
		return map[string]any{}
	}
	return copyMetadata(snap.notFoundMeta, snap.notFound.deepMeta)
}

// resolveAPI evaluates a flag and maps the result onto the flagd-api
// conventions. ok is false when the caller's default value applies (errors,
// DISABLED, FALLBACK); reason and err are then final.
func (e *FlagEvaluator) resolveAPI(flagKey string, evalCtx map[string]any) (
	value any, variant string, reason string, metadata map[string]any, ok bool, err error,
) {
	// The result is read here only, so it can live on this stack frame; a
	// fresh result's metadata map is already caller-owned.
	var buf EvaluationResult
	res, shared, snap := e.evaluateFlagInto(flagKey, evalCtx, &buf)
	// Reasons never decide the outcome on their own: a targeting rule's
	// reason (resolve) may be spelled DISABLED, ERROR or FALLBACK and is
	// still a successful result.
	switch {
	case res.ErrorCode != "":
		md := res.FlagMetadata
		if md == nil {
			// "erroneous flags return the metadata of the associated flag set"
			// (flagd providers spec, Flag Metadata).
			return nil, "", ReasonError, flagSetMetadataOf(snap), false, resolutionError(res.ErrorCode, res.ErrorMessage)
		}
		return nil, "", ReasonError, ownMetadata(md, shared), false, resolutionError(res.ErrorCode, res.ErrorMessage)
	case res.Variant == "":
		// No variant (the core's FALLBACK, which the evaluator's results
		// report as DEFAULT): the flagd-api contract uses ReasonFallback for
		// "no value, the caller's default applies", so the adapter returns it,
		// unless a resolve rule gave its own reason, which is kept.
		// A disabled flag (reason DISABLED, no error, no variant) keeps its
		// reason too: the caller's default applies (testbed disabled.feature).
		reason := ReasonFallback
		if res.ruleReason || res.Reason == ReasonDisabled {
			reason = res.Reason
		}
		return nil, "", reason, ownMetadata(res.FlagMetadata, shared), false, nil
	}
	value = res.Value
	if res.hasExactInt {
		value = exactInt(res.exactInt)
	}
	return value, res.Variant, res.Reason, ownMetadata(res.FlagMetadata, shared), true, nil
}

// exactInt is resolveAPI's value for an integer beyond ±2^53 (its exact
// int64): ResolveIntValue returns it, ResolveFloatValue its float64, and
// every other method reports TYPE_MISMATCH, as for any number.
type exactInt int64

// ownMetadata returns md as a caller-owned, non-nil map without nil values.
// A fresh map (built for this call only) is handed over as is when it
// already qualifies; metadata that is the snapshot's (shared non-nil) is
// copied, as is anything else (cloneMetadata).
func ownMetadata(md map[string]any, shared *sharedResult) map[string]any {
	if shared != nil {
		out := cloneMetadata(md)
		if shared.deepMeta {
			for k, v := range out {
				out[k] = deepCopyJSON(v)
			}
		}
		return out
	}
	if md == nil {
		return cloneMetadata(md)
	}
	for _, v := range md {
		if v == nil {
			return cloneMetadata(md)
		}
	}
	return md
}

// cloneMetadata returns a fresh, non-nil map without nil values: callers may
// write into it (the flagd provider adds its own metadata), and cached
// results are shared between calls.
func cloneMetadata(md map[string]any) map[string]any {
	out := make(map[string]any, len(md))
	for k, v := range md {
		if v != nil {
			out[k] = v
		}
	}
	return out
}

func resolveTyped[T any](e *FlagEvaluator, flagKey string, evalCtx map[string]any) (
	value T, variant string, reason string, metadata map[string]any, err error,
) {
	v, variant, reason, metadata, ok, err := e.resolveAPI(flagKey, evalCtx)
	if !ok {
		return value, variant, reason, metadata, err
	}
	if exact, isExact := v.(exactInt); isExact {
		v = float64(exact)
	}
	t, isT := v.(T)
	if !isT {
		return value, variant, ReasonError, metadata,
			resolutionError(ErrorTypeMismatch, fmt.Sprintf("flag %s: variant %q is %T, not %T", flagKey, variant, v, value))
	}
	return t, variant, reason, metadata, nil
}

// ResolveBooleanValue resolves a boolean flag (flagd-api). On error and for
// the DISABLED and FALLBACK reasons the value is the zero value and the
// caller applies its default.
func (e *FlagEvaluator) ResolveBooleanValue(_ context.Context, flagKey string, evaluationContext map[string]any) (
	value bool, variant string, reason string, metadata map[string]any, err error,
) {
	return resolveTyped[bool](e, flagKey, evaluationContext)
}

// ResolveStringValue resolves a string flag (flagd-api).
func (e *FlagEvaluator) ResolveStringValue(_ context.Context, flagKey string, evaluationContext map[string]any) (
	value string, variant string, reason string, metadata map[string]any, err error,
) {
	return resolveTyped[string](e, flagKey, evaluationContext)
}

// ResolveFloatValue resolves a numeric flag as float64 (flagd-api).
func (e *FlagEvaluator) ResolveFloatValue(_ context.Context, flagKey string, evaluationContext map[string]any) (
	value float64, variant string, reason string, metadata map[string]any, err error,
) {
	return resolveTyped[float64](e, flagKey, evaluationContext)
}

// ResolveIntValue resolves a numeric flag as int64 (flagd-api). As in
// flagd/core, any number without a fractional part that fits in an int64 is
// accepted; anything else is TYPE_MISMATCH.
func (e *FlagEvaluator) ResolveIntValue(_ context.Context, flagKey string, evaluationContext map[string]any) (
	value int64, variant string, reason string, metadata map[string]any, err error,
) {
	v, variant, reason, md, ok, err := e.resolveAPI(flagKey, evaluationContext)
	if !ok {
		return 0, variant, reason, md, err
	}
	if exact, isExact := v.(exactInt); isExact {
		return int64(exact), variant, reason, md, nil
	}
	f, isFloat := v.(float64)
	if !isFloat {
		return 0, variant, ReasonError, md,
			resolutionError(ErrorTypeMismatch, fmt.Sprintf("flag %s: variant %q is %T, not int64", flagKey, variant, v))
	}
	if f != math.Trunc(f) || f < math.MinInt64 || f >= 1<<63 {
		return 0, variant, ReasonError, md,
			resolutionError(ErrorTypeMismatch, fmt.Sprintf("flag %s: variant %q (%v) is not an integer", flagKey, variant, f))
	}
	return int64(f), variant, reason, md, nil
}

// ResolveObjectValue resolves an object flag (flagd-api). A variant that is
// not a JSON object (e.g. an array) is TYPE_MISMATCH, as in flagd/core. The
// returned map is a copy the caller may modify.
func (e *FlagEvaluator) ResolveObjectValue(_ context.Context, flagKey string, evaluationContext map[string]any) (
	value map[string]any, variant string, reason string, metadata map[string]any, err error,
) {
	value, variant, reason, metadata, err = resolveTyped[map[string]any](e, flagKey, evaluationContext)
	if err == nil && variant != "" {
		value = deepCopyJSON(value).(map[string]any)
	}
	return value, variant, reason, metadata, err
}

func deepCopyJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			m[k] = deepCopyJSON(x)
		}
		return m
	case []any:
		s := make([]any, len(t))
		for i, x := range t {
			s[i] = deepCopyJSON(x)
		}
		return s
	default:
		return v
	}
}

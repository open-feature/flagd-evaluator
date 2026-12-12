package evaluator_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// The typed-evaluation golden fixture (tests/fixtures/typed-golden.jsonl,
// #252; format in ARCHITECTURE.md, "Typed golden results"): the details the
// Rust core's typed API returns for every flag, requested type and caller
// default. Go's typed family is the flagd-api Resolve*Value, which leaves the
// caller's default to the provider; the runner applies what the provider does
// (go-sdk-contrib in_process/service.go, also internal/conformance's
// providerView): on an error the default, no variant, reason ERROR; for
// DISABLED the default; for FALLBACK the default with reason DEFAULT. FALLBACK
// is the adapter's reason for "no value" (decided in #254), so a fixture line
// with reason DEFAULT and no variant must come back as FALLBACK.

type typedGoldenLine struct {
	Flag     string          `json:"flag"`
	Type     string          `json:"type"`
	Default  json.RawMessage `json:"default"`
	Expected struct {
		Value        json.RawMessage `json:"value"`
		Variant      string          `json:"variant"`
		Reason       string          `json:"reason"`
		ErrorCode    string          `json:"errorCode"`
		FlagMetadata json.RawMessage `json:"flagMetadata"`
	} `json:"expected"`
}

func loadTypedGolden(t *testing.T) (path string, lines []typedGoldenLine) {
	t.Helper()
	f, err := os.Open("../tests/fixtures/typed-golden.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(nil, 1<<20)
	for n := 0; scanner.Scan(); n++ {
		if n == 0 {
			var header struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &header); err != nil {
				t.Fatal(err)
			}
			path = header.Path
			continue
		}
		var line typedGoldenLine
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("line %d: %v", n+1, err)
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if path == "" || len(lines) == 0 {
		t.Fatal("empty typed golden fixture")
	}
	return path, lines
}

// typedOutcome is a resolution as the provider reports it.
type typedOutcome struct {
	Value     any
	Variant   string
	Reason    string
	ErrorCode string
	Metadata  any
}

// decodeUseNumber decodes JSON keeping numbers exact (json.Number).
func decodeUseNumber(t *testing.T, raw []byte) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return v
}

// numeric decodes JSON with numbers as float64: objects and metadata compare
// numerically (1 equals 1.0).
func numeric(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// expectedValue is the fixture's value in the Go type of the requested type:
// integers exactly as int64 (never through a double), floats as float64.
func expectedValue(t *testing.T, typ string, raw json.RawMessage) any {
	t.Helper()
	v := decodeUseNumber(t, raw)
	switch typ {
	case "integer":
		n, err := v.(json.Number).Int64()
		if err != nil {
			t.Fatalf("integer %s: %v", raw, err)
		}
		return n
	case "float":
		f, err := v.(json.Number).Float64()
		if err != nil {
			t.Fatalf("float %s: %v", raw, err)
		}
		return f
	case "object":
		return numeric(t, v)
	}
	return v
}

func resolveTypedGolden(t *testing.T, e *evaluator.FlagEvaluator, line typedGoldenLine) typedOutcome {
	t.Helper()
	ctx := context.Background()
	var (
		o   typedOutcome
		md  map[string]any
		err error
	)
	switch line.Type {
	case "boolean":
		o.Value, o.Variant, o.Reason, md, err = e.ResolveBooleanValue(ctx, line.Flag, nil)
	case "string":
		o.Value, o.Variant, o.Reason, md, err = e.ResolveStringValue(ctx, line.Flag, nil)
	case "integer":
		o.Value, o.Variant, o.Reason, md, err = e.ResolveIntValue(ctx, line.Flag, nil)
	case "float":
		o.Value, o.Variant, o.Reason, md, err = e.ResolveFloatValue(ctx, line.Flag, nil)
	case "object":
		var m map[string]any
		m, o.Variant, o.Reason, md, err = e.ResolveObjectValue(ctx, line.Flag, nil)
		o.Value = map[string]any{}
		if m != nil {
			o.Value = numeric(t, m)
		}
	default:
		t.Fatalf("unknown type %q", line.Type)
	}
	if md == nil {
		t.Errorf("%s/%s: nil metadata", line.Flag, line.Type)
	}
	o.Metadata = numeric(t, md)
	def := expectedValue(t, line.Type, line.Default)
	// The adapter's own output, before the provider applies the default: no
	// value (the zero value) and no variant when the default applies. The
	// one documented exception is the variant on TYPE_MISMATCH, as in
	// flagd/core.
	noValue := func(what string) {
		zero := reflect.ValueOf(o.Value).IsZero()
		if m, isMap := o.Value.(map[string]any); isMap {
			zero = len(m) == 0 // ResolveObjectValue's nil map, normalized above
		}
		if !zero {
			t.Errorf("%s/%s: %s with value %#v, want the zero value", line.Flag, line.Type, what, o.Value)
		}
		if o.Variant != "" && !(err != nil && code(err) == evaluator.ErrorTypeMismatch) {
			t.Errorf("%s/%s: %s with variant %q, want none", line.Flag, line.Type, what, o.Variant)
		}
	}
	if err != nil {
		var re *evaluator.ResolutionError
		if !errors.As(err, &re) {
			t.Errorf("%s/%s: error %v is not a *ResolutionError", line.Flag, line.Type, err)
		}
		noValue("error " + code(err))
		o.ErrorCode = code(err)
		o.Value, o.Variant = def, ""
		if o.Reason != evaluator.ReasonError {
			t.Errorf("%s/%s: reason %q with an error", line.Flag, line.Type, o.Reason)
		}
		return o
	}
	switch o.Reason {
	case evaluator.ReasonDisabled:
		noValue("DISABLED")
		o.Value, o.Variant = def, ""
	case evaluator.ReasonFallback:
		noValue("FALLBACK")
		o.Value, o.Variant, o.Reason = def, "", evaluator.ReasonDefault
	case evaluator.ReasonDefault:
		if o.Variant == "" {
			t.Errorf("%s/%s: DEFAULT without a variant, want FALLBACK from the flagd-api adapter", line.Flag, line.Type)
		}
	}
	return o
}

func TestTypedGolden(t *testing.T) {
	path, lines := loadTypedGolden(t)
	config, err := os.ReadFile(filepath.Join("..", path))
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range apiModes { // permissive: the array variant is not valid flagd schema
		t.Run(m.name, func(t *testing.T) {
			e := newAPIEvaluator(t, m.opts...)
			if err := e.SetFlags(string(config)); err != nil {
				t.Fatal(err)
			}
			for _, line := range lines {
				want := typedOutcome{
					Value:     expectedValue(t, line.Type, line.Expected.Value),
					Variant:   line.Expected.Variant,
					Reason:    line.Expected.Reason,
					ErrorCode: line.Expected.ErrorCode,
					Metadata:  map[string]any{},
				}
				if len(line.Expected.FlagMetadata) > 0 {
					want.Metadata = numeric(t, decodeUseNumber(t, line.Expected.FlagMetadata))
				}
				got := resolveTypedGolden(t, e, line)
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s/%s:\n got  %#v\n want %#v", line.Flag, line.Type, got, want)
				}
			}
		})
	}
}

package evaluator

// Generates tests/fixtures/fractional_cbor_flagd_core.json for flagd-evaluator.
//
// Usage (from a checkout of open-feature/flagd at tag core/v0.19.3):
//   cp gen_fractional_cbor_fixture_test.go core/pkg/evaluator/
//   cd core && FIXTURE_OUT=/path/to/fixture.json go test ./pkg/evaluator/ -run TestGenerateFractionalCborFixture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/open-feature/flagd/core/pkg/logger"
	"github.com/open-feature/flagd/core/pkg/store"
	"github.com/open-feature/flagd/core/pkg/sync"
)

type fixtureCase struct {
	Flag    string          `json:"flag"`
	Context json.RawMessage `json:"context"`
	Variant string          `json:"variant"`
	Reason  string          `json:"reason"`
}

type fixtureCbor struct {
	Input json.RawMessage `json:"input"`
	Hex   string          `json:"hex"`
}

func buckets(names []string, weights []int) []any {
	out := []any{}
	for i, n := range names {
		out = append(out, []any{n, weights[i]})
	}
	return out
}

func TestGenerateFractionalCborFixture(t *testing.T) {
	outPath := os.Getenv("FIXTURE_OUT")
	if outPath == "" {
		t.Skip("FIXTURE_OUT not set")
	}

	suits := []string{"clubs", "diamonds", "hearts", "spades"}
	letters := []string{"a", "b", "c", "d"}
	seven := []string{"b1", "b2", "b3", "b4", "b5", "b6", "b7"}

	mkFlag := func(variants []string, targeting any) map[string]any {
		v := map[string]any{"default": "default"}
		for _, n := range variants {
			v[n] = n
		}
		return map[string]any{
			"state":          "ENABLED",
			"defaultVariant": "default",
			"variants":       v,
			"targeting":      targeting,
		}
	}

	flags := map[string]any{
		// shorthand: implicit [flagKey, targetingKey]
		"shorthand-4": mkFlag(suits, map[string]any{"fractional": buckets(suits, []int{25, 25, 25, 25})}),
		// explicit string input, uneven weights
		"explicit-uneven": mkFlag(letters, map[string]any{"fractional": append([]any{map[string]any{"var": "targetingKey"}}, buckets(letters, []int{10, 20, 30, 40})...)}),
		// classic salted input
		"cat-seed": mkFlag([]string{"red", "blue"}, map[string]any{"fractional": append([]any{map[string]any{"cat": []any{map[string]any{"var": "$flagd.flagKey"}, map[string]any{"var": "email"}}}}, buckets([]string{"red", "blue"}, []int{50, 50})...)}),
		// high-resolution weights summing to MaxInt32
		"hi-res": mkFlag([]string{"x", "y", "z"}, map[string]any{"fractional": append([]any{map[string]any{"var": "targetingKey"}}, buckets([]string{"x", "y", "z"}, []int{715827883, 1000003, 1430655761})...)}),
		// any JSON type as explicit input
		"any-type": mkFlag(seven, map[string]any{"fractional": append([]any{map[string]any{"var": "input"}}, buckets(seven, []int{1, 2, 3, 4, 5, 6, 7})...)}),
	}

	flagsJSON, err := json.Marshal(map[string]any{"flags": flags})
	if err != nil {
		t.Fatal(err)
	}

	log := logger.NewLogger(nil, false)
	s, err := store.NewStore(log, []string{"fixture"})
	if err != nil {
		t.Fatal(err)
	}
	je := NewJSON(log, s)
	if err := je.SetState(sync.DataSync{FlagData: string(flagsJSON), Source: "fixture"}); err != nil {
		t.Fatal(err)
	}

	// targeting keys
	keys := []string{}
	for i := 0; i < 1000; i++ {
		keys = append(keys, fmt.Sprintf("user-%d", i))
	}
	for i := 0; i < 100; i++ {
		h := sha256.Sum256([]byte(fmt.Sprintf("seed-%d", i)))
		x := hex.EncodeToString(h[:16])
		keys = append(keys, fmt.Sprintf("%s-%s-%s-%s-%s", x[0:8], x[8:12], x[12:16], x[16:20], x[20:32]))
	}
	keys = append(keys, "a", "Z", " ", "jon@company.com", "jane@company.com",
		"café", "ÿ", "あいうえおかき", "😀", "é", "A\u0000B",
		strings.Repeat("a", 23), strings.Repeat("a", 24), strings.Repeat("x", 255), strings.Repeat("x", 256),
		strings.Repeat("é", 40))

	raw := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	type pending struct {
		flag string
		ctx  json.RawMessage
	}
	var pend []pending
	for _, k := range keys {
		pend = append(pend, pending{"shorthand-4", raw(map[string]any{"targetingKey": k})})
		pend = append(pend, pending{"explicit-uneven", raw(map[string]any{"targetingKey": k})})
	}
	for i := 0; i < 300; i++ {
		pend = append(pend, pending{"cat-seed", raw(map[string]any{"email": fmt.Sprintf("person%d@example.com", i)})})
	}
	for i := 0; i < 300; i++ {
		pend = append(pend, pending{"hi-res", raw(map[string]any{"targetingKey": fmt.Sprintf("hr-%d", i)})})
	}

	// explicit inputs of every JSON type, written as raw JSON text so both
	// sides parse the exact same bytes
	inputs := []string{
		`true`, `false`, `""`, `"null"`, `"123"`, `"true"`, `"1.23"`,
		`0`, `-0`, `0.0`, `-0.0`, `1`, `1.0`, `1.0000000000000001`, `-1`, `-2.0`,
		`23`, `24`, `-24`, `-25`, `255`, `256`, `65535`, `65536`, `4294967295`, `4294967296`,
		`2147483647`, `2147483648`, `-2147483648`, `-2147483649`, `9007199254740991`, `9007199254740992`, `9007199254740992.0`,
		`1.23`, `4.56`, `0.1`, `0.5`, `1.25`, `-1.5`, `3.14`, `65504.0`, `-65504.0`, `65505.0`,
		`0.00006103515625`, `0.000000059604644775390625`, `0.0000000298023223876953125`, `0.00006097555160522461`,
		`3.4028234663852886e+38`, `-3.4028234663852886e+38`, `1.1754943508222875e-38`, `3.5e+38`, `-3.5e+38`,
		`1.7976931348623157e+308`, `-1.7976931348623157e+308`, `2.2250738585072014e-308`, `4.9406564584124654e-324`,
		`-9223372036854775808.0`, `9223372036854775808.0`, `1e19`, `18446744073709549568.0`, `18446744073709551616.0`, `1e20`, `-1e20`,
		`{}`, `{"a": 1, "b": 2}`, `{"b": 2, "a": 1}`, `{"z": 1, "aa": 2}`, `{"aaa": 1, "ÿ": 2}`, `{"": 2, "abc": 1}`,
		`{"key": -0.0}`, `{"key": 0.5}`, `{"a": {"b": 1}, "b": 2}`, `{"a": true, "bbb": 1, "c": "text", "dddd": 2.5}`,
		`{"café": "façade", "b": {"résumé": {"ÿ": true}}}`, `{"a": [1, "two", true, [], null]}`,
		`{"a": [false, 2.5, ""], "b": [], "c": [{}]}`, `{"x": [{"a": 1}, {"b": 2}, {"b": null}]}`,
		`{"a": [[[[[]]]]]}`, `{"a": {"b": {"c": {"d": null}}}}`, `{"user": {"id": 7, "admin": true}, "tags": ["x", "y"]}`,
		`{"n": 1e300, "m": -1e-300, "o": 100000, "p": -100000, "q": 3.0}`,
	}
	for i := -500; i <= 500; i += 7 {
		inputs = append(inputs, fmt.Sprintf("%d", i), fmt.Sprintf("%d.5", i))
	}
	for i := 0; i < 50; i++ {
		inputs = append(inputs, fmt.Sprintf(`{"id": %d, "tenant": "t%d"}`, i, i%3))
	}

	var cbor []fixtureCbor
	for _, in := range inputs {
		var v any
		if err := json.Unmarshal([]byte(in), &v); err != nil {
			t.Fatalf("bad input %s: %v", in, err)
		}
		b, err := encodeDeterministicCBOR(v)
		if err != nil {
			t.Fatalf("encode %s: %v", in, err)
		}
		cbor = append(cbor, fixtureCbor{Input: json.RawMessage(in), Hex: hex.EncodeToString(b)})
		pend = append(pend, pending{"any-type", json.RawMessage(`{"input": ` + in + `}`)})
	}

	// inputs that must fall back to the default variant
	pend = append(pend,
		pending{"any-type", json.RawMessage(`{}`)},
		pending{"any-type", json.RawMessage(`{"input": null}`)},
		pending{"shorthand-4", json.RawMessage(`{}`)},
		pending{"shorthand-4", json.RawMessage(`{"targetingKey": ""}`)},
		pending{"shorthand-4", json.RawMessage(`{"targetingKey": 12345}`)},
		pending{"shorthand-4", json.RawMessage(`{"targetingKey": true}`)},
		pending{"shorthand-4", json.RawMessage(`{"targetingKey": null}`)},
	)

	var cases []fixtureCase
	for _, p := range pend {
		var ctxMap map[string]any
		if err := json.Unmarshal(p.ctx, &ctxMap); err != nil {
			t.Fatal(err)
		}
		_, variant, reason, _, err := je.ResolveStringValue(context.Background(), "fixture", p.flag, ctxMap)
		if err != nil {
			t.Fatalf("%s %s: %v", p.flag, p.ctx, err)
		}
		cases = append(cases, fixtureCase{Flag: p.flag, Context: p.ctx, Variant: variant, Reason: reason})
	}

	out := map[string]any{
		"description": "Expected fractional bucket assignments and deterministic CBOR encodings produced by the Go reference " +
			"github.com/open-feature/flagd/core v0.19.3 (includes open-feature/flagd#2011). Generated by " +
			"tests/fixtures/gen_fractional_cbor_fixture_test.go; contexts and CBOR inputs are raw JSON text parsed by both sides.",
		"flagdCore": "v0.19.3",
		"flags":     flags,
		"cases":     cases,
		"cbor":      cbor,
	}
	// one case / vector per line keeps the fixture compact and diffable
	var sb strings.Builder
	sb.WriteString("{\n")
	for _, k := range []string{"description", "flagdCore", "flags"} {
		sb.WriteString(fmt.Sprintf(" %q: %s,\n", k, raw(out[k])))
	}
	sb.WriteString(" \"cases\": [\n")
	for i, c := range cases {
		sep := ","
		if i == len(cases)-1 {
			sep = ""
		}
		sb.WriteString("  " + string(raw(c)) + sep + "\n")
	}
	sb.WriteString(" ],\n \"cbor\": [\n")
	for i, c := range cbor {
		sep := ","
		if i == len(cbor)-1 {
			sep = ""
		}
		sb.WriteString("  " + string(raw(c)) + sep + "\n")
	}
	sb.WriteString(" ]\n}\n")
	if err := os.WriteFile(outPath, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %d cases, %d cbor vectors", len(cases), len(cbor))
}

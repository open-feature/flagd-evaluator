package evaluator_test

// Runs the testbed's evaluator suite (testbed/evaluator/gherkin/*.feature with
// testbed/evaluator/flags/testkit-flags.json, the scenarios behind Java's
// flagd-api-testkit) against the flagd-api methods of FlagEvaluator.
//
// The runner is a small, dependency-free Gherkin subset (Background, Scenario,
// Scenario Outline, tagged Examples, data tables) covering exactly the step
// vocabulary of those features; an unknown step fails the test. It talks to
// the evaluator only through the evaluatorUnderTest interface and a factory,
// so this module needs no test dependencies. internal/conformance runs the
// same features through flagd's api-testkit (github.com/open-feature/flagd/api-testkit).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// evaluatorUnderTest is the resolver part of flagdapi.Evaluator
// (github.com/open-feature/flagd/api), builtin types only.
type evaluatorUnderTest interface {
	SetFlags(flagConfigurationJSON string) error
	ResolveBooleanValue(ctx context.Context, flagKey string, evalCtx map[string]any) (bool, string, string, map[string]any, error)
	ResolveStringValue(ctx context.Context, flagKey string, evalCtx map[string]any) (string, string, string, map[string]any, error)
	ResolveIntValue(ctx context.Context, flagKey string, evalCtx map[string]any) (int64, string, string, map[string]any, error)
	ResolveFloatValue(ctx context.Context, flagKey string, evalCtx map[string]any) (float64, string, string, map[string]any, error)
	ResolveObjectValue(ctx context.Context, flagKey string, evalCtx map[string]any) (map[string]any, string, string, map[string]any, error)
}

var _ evaluatorUnderTest = (*evaluator.FlagEvaluator)(nil)

// excludedTags: scenarios carrying these tags do not run (same list and
// reasons as tests/gherkin_tests.rs and Java's FlagdEvaluatorComplianceTest).
var excludedTags = map[string]string{
	"fractional-v1": "superseded fractional bucketing algorithm (v1); the core implements v3 (CBOR, flagd#2011)",
	"fractional-v2": "superseded fractional bucketing algorithm (v2); the core implements v3 (CBOR, flagd#2011)",
}

func TestFlagdAPITestbedEvaluatorSuite(t *testing.T) {
	for _, mode := range apiModes {
		t.Run(mode.name, func(t *testing.T) {
			// Evaluations do not change state, so one evaluator serves every
			// scenario (creating a WASM pool per scenario dominates run time).
			var shared *evaluator.FlagEvaluator
			suiteT := t
			runEvaluatorSuite(t, func(t *testing.T, flagsJSON string) evaluatorUnderTest {
				if shared == nil {
					shared = newAPIEvaluator(suiteT, mode.opts...) // closed when the mode's test ends
					if err := shared.SetFlags(flagsJSON); err != nil {
						t.Fatal(err)
					}
				}
				return shared
			})
		})
	}
}

const testbedDir = "../testbed/evaluator"

func runEvaluatorSuite(t *testing.T, factory func(t *testing.T, flagsJSON string) evaluatorUnderTest) {
	flags, err := os.ReadFile(filepath.Join(testbedDir, "flags", "testkit-flags.json"))
	if err != nil {
		t.Fatalf("testbed submodule missing (git submodule update --init testbed): %v", err)
	}
	noDefault := flagsWithoutDefaultVariant(t, flags)
	features, _ := filepath.Glob(filepath.Join(testbedDir, "gherkin", "*.feature"))
	if len(features) == 0 {
		t.Fatal("no evaluator features in the testbed")
	}
	ran := 0
	for _, path := range features {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		feature := parseFeature(t, string(src))
		t.Run(filepath.Base(path), func(t *testing.T) {
			for _, sc := range feature.scenarios {
				if tag, skip := excluded(sc.tags); skip {
					t.Logf("excluded @%s: %s", tag, sc.name)
					continue
				}
				ran++
				t.Run(sc.name, func(t *testing.T) {
					w := &world{e: factory(t, string(flags)), noDefault: noDefault}
					for _, st := range append(slices.Clone(feature.background), sc.steps...) {
						w.step(t, st)
					}
				})
			}
		})
	}
	t.Logf("%d scenarios run", ran)
}

// flagsWithoutDefaultVariant returns the keys of the flags that have no (or
// an empty) defaultVariant.
func flagsWithoutDefaultVariant(t *testing.T, flagsJSON []byte) map[string]bool {
	var config struct {
		Flags map[string]struct {
			DefaultVariant *string `json:"defaultVariant"`
		} `json:"flags"`
	}
	if err := json.Unmarshal(flagsJSON, &config); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for key, flag := range config.Flags {
		if flag.DefaultVariant == nil || *flag.DefaultVariant == "" {
			keys[key] = true
		}
	}
	return keys
}

func excluded(tags []string) (string, bool) {
	for _, tag := range tags {
		if _, ok := excludedTags[tag]; ok {
			return tag, true
		}
	}
	return "", false
}

// --- Gherkin subset -------------------------------------------------------

type step struct {
	text  string
	table [][]string
}

type scenario struct {
	name  string
	tags  []string
	steps []step
}

type feature struct {
	background []step
	scenarios  []scenario
}

func parseTags(line string) []string {
	var tags []string
	for _, f := range strings.Fields(line) {
		tags = append(tags, strings.TrimPrefix(f, "@"))
	}
	return tags
}

func parseRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	cells := strings.Split(line, "|")
	for i, c := range cells {
		cells[i] = strings.ReplaceAll(strings.TrimSpace(c), `\"`, `"`)
	}
	return cells
}

var stepKeyword = regexp.MustCompile(`^(Given|When|Then|And|But) `)

func parseFeature(t *testing.T, src string) feature {
	var (
		f           feature
		featureTags []string
		pending     []string // tags awaiting the next Scenario/Examples
		cur         *scenario
		inBG        bool
		outline     *scenario // template while reading Examples
		exTags      []string
		header      []string
		lastSteps   *[]step
	)
	flushOutline := func() { outline, header = nil, nil }
	for _, raw := range strings.Split(src, "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "@"):
			pending = append(pending, parseTags(line)...)
		case strings.HasPrefix(line, "Feature:"):
			featureTags, pending = pending, nil
		case strings.HasPrefix(line, "Background:"):
			inBG, cur = true, nil
			lastSteps = &f.background
		case strings.HasPrefix(line, "Scenario Outline:"), strings.HasPrefix(line, "Scenario:"):
			flushOutline()
			inBG = false
			name := strings.TrimSpace(line[strings.Index(line, ":")+1:])
			tags := append(slices.Clone(featureTags), pending...)
			pending = nil
			s := scenario{name: name, tags: tags}
			if strings.HasPrefix(line, "Scenario Outline:") {
				outline = &s
				cur = nil
				lastSteps = &outline.steps
			} else {
				f.scenarios = append(f.scenarios, s)
				cur = &f.scenarios[len(f.scenarios)-1]
				lastSteps = &cur.steps
			}
		case strings.HasPrefix(line, "Examples:"):
			if outline == nil {
				t.Fatalf("Examples outside a Scenario Outline: %q", line)
			}
			exTags, pending, header = pending, nil, nil
			lastSteps = nil
		case strings.HasPrefix(line, "|"):
			row := parseRow(line)
			if lastSteps != nil && len(*lastSteps) > 0 {
				st := &(*lastSteps)[len(*lastSteps)-1]
				st.table = append(st.table, row)
				continue
			}
			if outline == nil {
				t.Fatalf("table row outside a step or Examples: %q", line)
			}
			if header == nil {
				header = row
				continue
			}
			s := scenario{
				name: outline.name + " [" + strings.Join(row, ",") + "]",
				tags: append(slices.Clone(outline.tags), exTags...),
			}
			for _, st := range outline.steps {
				text := st.text
				for i, h := range header {
					text = strings.ReplaceAll(text, "<"+h+">", row[i])
				}
				s.steps = append(s.steps, step{text: text, table: st.table})
			}
			f.scenarios = append(f.scenarios, s)
		case stepKeyword.MatchString(line):
			st := step{text: stepKeyword.ReplaceAllString(line, "")}
			switch {
			case inBG:
				f.background = append(f.background, st)
				lastSteps = &f.background
			case outline != nil && header == nil && lastSteps != nil:
				outline.steps = append(outline.steps, st)
			case cur != nil:
				cur.steps = append(cur.steps, st)
			default:
				t.Fatalf("step outside a scenario: %q", line)
			}
		default:
			// Feature description text.
		}
	}
	return f
}

// --- Steps ------------------------------------------------------------------

type result struct {
	value    any
	variant  string
	reason   string
	metadata map[string]any
	err      error
}

type world struct {
	e        evaluatorUnderTest
	flagType string
	flagKey  string
	fallback string
	// noDefault: the keys of the flags without a default variant.
	noDefault map[string]bool
	evalCtx   map[string]any
	res       *result
}

var (
	reFlag      = regexp.MustCompile(`^a (\w+)-flag with key "([^"]*)" and a fallback value "(.*)"$`)
	reCtxKey    = regexp.MustCompile(`^a context containing a key "([^"]*)", with type "([^"]*)" and with value "(.*)"$`)
	reCtxTK     = regexp.MustCompile(`^a context containing a targeting key with value "(.*)"$`)
	reCtxNested = regexp.MustCompile(`^a context containing a nested property with outer key "([^"]*)" and inner key "([^"]*)", with value "(.*)"$`)
	reValue     = regexp.MustCompile(`^the resolved details value should be "(.*)"$`)
	reReason    = regexp.MustCompile(`^the reason should be "(.*)"$`)
	reErrCode   = regexp.MustCompile(`^the error-code should be "(.*)"$`)
)

func (w *world) ctx() map[string]any {
	if w.evalCtx == nil {
		w.evalCtx = map[string]any{}
	}
	return w.evalCtx
}

func (w *world) step(t *testing.T, st step) {
	t.Helper()
	switch m := []string(nil); {
	case st.text == "an evaluator":
		// The factory has loaded the testkit flags.
	case func() bool { m = reFlag.FindStringSubmatch(st.text); return m != nil }():
		w.flagType, w.flagKey, w.fallback = m[1], m[2], m[3]
	case func() bool { m = reCtxKey.FindStringSubmatch(st.text); return m != nil }():
		w.ctx()[m[1]] = typedValue(t, m[2], m[3])
	case func() bool { m = reCtxTK.FindStringSubmatch(st.text); return m != nil }():
		w.ctx()["targetingKey"] = m[1]
	case func() bool { m = reCtxNested.FindStringSubmatch(st.text); return m != nil }():
		w.ctx()[m[1]] = map[string]any{m[2]: m[3]}
	case st.text == "the flag was evaluated with details":
		w.res = w.evaluate(t)
	case func() bool { m = reValue.FindStringSubmatch(st.text); return m != nil }():
		want := typedValue(t, w.flagType, m[1])
		if !reflect.DeepEqual(w.res.value, want) {
			t.Fatalf("value: got %#v, want %#v (result %+v)", w.res.value, want, *w.res)
		}
	case func() bool { m = reReason.FindStringSubmatch(st.text); return m != nil }():
		want := m[1]
		// Temporary, until the testbed changes: its no-default-variant
		// scenarios expect DEFAULT where the flagd-api reports FALLBACK. Only
		// for flags without a default variant, as the Go, Java and .NET
		// flagd-api testkits do.
		if want == evaluator.ReasonDefault && w.noDefault[w.flagKey] {
			want = evaluator.ReasonFallback
		}
		if w.res.reason != want {
			t.Fatalf("reason: got %q, want %q (result %+v)", w.res.reason, want, *w.res)
		}
	case func() bool { m = reErrCode.FindStringSubmatch(st.text); return m != nil }():
		var code string
		if ec, ok := w.res.err.(interface{ ErrorCode() string }); ok {
			code = ec.ErrorCode()
		}
		if code != m[1] {
			t.Fatalf("error code: got %q (err %v), want %q", code, w.res.err, m[1])
		}
	case st.text == "the resolved metadata is empty":
		if len(w.res.metadata) != 0 {
			t.Fatalf("metadata: got %v, want empty", w.res.metadata)
		}
	case st.text == "the resolved metadata should contain":
		for _, row := range st.table[1:] {
			want := typedValue(t, row[1], row[2])
			got := w.res.metadata[row[0]]
			if f, ok := got.(float64); ok && row[1] == "Integer" {
				got = int64(f)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("metadata %q: got %#v, want %#v", row[0], got, want)
			}
		}
	default:
		t.Fatalf("unknown step: %q", st.text)
	}
}

// evaluate resolves the flag and applies what the flagd provider (and the
// flagd-api-testkit) does with the result: the fallback value on errors and
// for DISABLED and FALLBACK.
func (w *world) evaluate(t *testing.T) *result {
	ctx := context.Background()
	r := &result{}
	switch w.flagType {
	case "Boolean":
		r.value, r.variant, r.reason, r.metadata, r.err = w.e.ResolveBooleanValue(ctx, w.flagKey, w.evalCtx)
	case "String":
		r.value, r.variant, r.reason, r.metadata, r.err = w.e.ResolveStringValue(ctx, w.flagKey, w.evalCtx)
	case "Integer":
		r.value, r.variant, r.reason, r.metadata, r.err = w.e.ResolveIntValue(ctx, w.flagKey, w.evalCtx)
	case "Float":
		r.value, r.variant, r.reason, r.metadata, r.err = w.e.ResolveFloatValue(ctx, w.flagKey, w.evalCtx)
	case "Object":
		r.value, r.variant, r.reason, r.metadata, r.err = w.e.ResolveObjectValue(ctx, w.flagKey, w.evalCtx)
	default:
		t.Fatalf("unknown flag type %q", w.flagType)
	}
	switch {
	case r.err != nil, r.reason == evaluator.ReasonDisabled, r.reason == evaluator.ReasonFallback:
		r.value = typedValue(t, w.flagType, w.fallback)
	}
	return r
}

func typedValue(t *testing.T, typ, s string) any {
	t.Helper()
	switch typ {
	case "String":
		return s
	case "Boolean":
		return s == "true"
	case "Integer":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("integer %q: %v", s, err)
		}
		return n
	case "Float":
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			t.Fatalf("float %q: %v", s, err)
		}
		return f
	case "Object":
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatalf("object %q: %v", s, err)
		}
		return m
	}
	panic(fmt.Sprintf("unknown type %q", typ))
}

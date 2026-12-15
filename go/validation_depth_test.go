package evaluator

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

// maxRuleDepth mirrors the core's MAX_RULE_DEPTH: the deepest nesting of
// objects in a targeting rule that schema validation accepts. An array
// directly inside an array counts as a level too (#353).
const maxRuleDepth = 20

// ruleShape nests an operation `n` times around a leaf: pre*n leaf post*n.
type ruleShape struct{ name, pre, post, leaf string }

// The shapes that cost the validator the most stack: per operation (object)
// every operator costs about the same, so the shapes that pack the most
// operations into the fewest JSON levels are the worst (#303).
var deepRuleShapes = []ruleShape{
	{"not-object", `{"!":`, `}`, `{"var":"x"}`},
	{"notnot-object", `{"!!":`, `}`, `{"var":"x"}`},
	{"not-array", `{"!":[`, `]}`, `{"var":"x"}`},
	{"and", `{"and":[`, `]}`, `{"var":"x"}`},
	{"if", `{"if":[`, `,true,false]}`, `{"var":"x"}`},
	{"fractional-bucket", `{"fractional":[["a",`, `]]}`, `true`},
	{"not-object-invalid-leaf", `{"!":`, `}`, `{"bogus":1}`},
	// A rule as a fractional bucket's variant costs the most stack per
	// operation; it validated in exponential time until #308.
	{"fractional-variant", `{"fractional":[{"var":"k"},[`, `,1]]}`, `{"var":"x"}`},
	{"not-fractional-variant", `{"!":{"fractional":[{"var":"k"},[`, `,1]]}}`, `{"var":"x"}`},
	// The unary shorthand mixed with the other deep paths (#316 made it an
	// if/then/else: an array frame and a branch per level).
	{"not-array-fractional-variant", `{"!":[{"fractional":[{"var":"k"},[`, `,1]]}]}`, `{"var":"x"}`},
	{"if-not-array", `{"if":[{"var":"x"},{"!":[`, `]},false]}`, `{"var":"x"}`},
	{"fractional-variant-resolve", `{"fractional":[{"var":"k"},[`, `,1]]}`, `{"resolve":["on"]}`},
	{"fractional-variant-invalid-leaf", `{"fractional":[{"var":"k"},[`, `,1]]}`, `{"bogus":1}`},
	// The default of var is an argument too (#353): a chain of defaults.
	{"var-default", `{"var":["x",`, `]}`, `{"var":"x"}`},
	{"if-else-resolve", `{"if":[{"var":"x"},"on",`, `]}`, `{"resolve":["on"]}`},
	// Literal arrays (#353): each is looked into, an object and an array
	// inside the arguments array per step.
	{"cat-literal-array", `{"cat":[[`, `]]}`, `{"var":"x"}`},
	{"not-array-cat-literal-array", `{"!":[{"cat":[[`, `]]}]}`, `{"var":"x"}`},
	{"cat-literal-array-invalid-leaf", `{"cat":[[`, `]]}`, `{"bogus":1}`},
}

// extraLevels is, per shape, the arrays inside arrays a step holds besides
// its objects (a fractional bucket inside the arguments array): each counts
// as a level at maxRuleDepth.
var extraLevels = map[string]int{
	"fractional-bucket":               1,
	"fractional-variant":              1,
	"not-fractional-variant":          1,
	"not-array-fractional-variant":    1,
	"fractional-variant-resolve":      1,
	"fractional-variant-invalid-leaf": 1,
	"cat-literal-array":               1,
	"not-array-cat-literal-array":     1,
	"cat-literal-array-invalid-leaf":  1,
}

// rule nests the shape so that it holds `objects` levels (the leaf's
// included when it is an object): objects, and the arrays inside arrays
// that extraLevels counts.
func (s ruleShape) rule(objects int) string {
	n := objects
	if strings.HasPrefix(s.leaf, "{") {
		n--
	}
	// Each step nests the objects `pre` leaves open: two for `{"!":{"fractional":...`.
	n /= strings.Count(s.pre, "{") - strings.Count(s.pre, "}") + extraLevels[s.name]
	return strings.Repeat(s.pre, n) + s.leaf + strings.Repeat(s.post, n)
}

func deepRuleConfig(rule string, inEvaluators bool) string {
	// A rule's boolean result names a variant: "true" / "false".
	const flag = `"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false,"true":true,"false":false}`
	if inEvaluators {
		return `{"$evaluators":{"e":` + rule + `},"flags":{"f":{` + flag + `,"targeting":{"if":[{"$ref":"e"},"on","off"]}}}}`
	}
	return `{"flags":{"f":{` + flag + `,"targeting":` + rule + `}}}`
}

// #303: schema validation recursed ~14.6 KiB of WASM shadow stack per
// operation and trapped on ~70 levels of {"!": {...}} (and other shapes)
// within MAX_JSON_DEPTH, failing the load and retiring the instance in both
// validation modes. A rule deeper than MAX_RULE_DEPTH is now a validation
// error: strict mode rejects the configuration cleanly, permissive mode loads
// and evaluates it.
func TestRuleDeeperThanValidationSupports(t *testing.T) {
	const valid = `{"flags":{"g":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}}}`
	for _, shape := range deepRuleShapes[:5] {
		for _, objects := range []int{maxRuleDepth + 1, 70} {
			// At most the given objects, within MAX_JSON_DEPTH (128).
			rule := shape.rule(objects)
			for depthOf(deepRuleConfig(rule, false)) > 128 {
				objects--
				rule = shape.rule(objects)
			}
			if objects <= maxRuleDepth {
				continue
			}
			for _, cache := range []bool{false, true} {
				for _, permissive := range []bool{false, true} {
					for _, inEvaluators := range []bool{false, true} {
						name := fmt.Sprintf("%s/%d/cache=%v/permissive=%v/evaluators=%v", shape.name, objects, cache, permissive, inEvaluators)
						t.Run(name, func(t *testing.T) {
							opts := []Option{WithCompileCache(cache)}
							if permissive {
								opts = append(opts, WithPermissiveValidation())
							}
							e, err := NewFlagEvaluator(opts...)
							if err != nil {
								t.Fatal(err)
							}
							defer e.Close()
							r := e.UpdateState(deepRuleConfig(rule, inEvaluators))
							if permissive {
								if !r.Success {
									t.Fatalf("permissive load failed: %s", r.Error)
								}
								res := e.EvaluateFlag("f", map[string]interface{}{"x": true})
								if res.ErrorCode != "" || res.Reason == ReasonError {
									t.Fatalf("evaluation: %+v", res)
								}
							} else {
								if r.Success {
									t.Fatal("strict mode accepted a rule deeper than MAX_RULE_DEPTH")
								}
								if !strings.Contains(r.Error, fmt.Sprintf("deeper than the maximum of %d objects", maxRuleDepth)) {
									t.Fatalf("want the rule depth error, got: %s", r.Error)
								}
							}
							// The loader did not trap: the evaluator keeps loading.
							if r := e.UpdateState(valid); !r.Success {
								t.Fatalf("next update: %s", r.Error)
							}
						})
					}
				}
			}
		}
	}
}

// At exactly MAX_JSON_DEPTH, where the whole document is too deep for
// serde_json, strict mode still reports the rule depth error (with the
// rule's path, not "Invalid JSON"), and permissive mode loads.
func TestRuleDeeperThanValidationSupportsAtJSONDepthLimit(t *testing.T) {
	rule := deepRuleShapes[0].rule(125)
	cfg := deepRuleConfig(rule, false)
	if d := depthOf(cfg); d != 128 {
		t.Fatalf("depth %d, want 128", d)
	}
	for _, permissive := range []bool{false, true} {
		var opts []Option
		if permissive {
			opts = append(opts, WithPermissiveValidation())
		}
		e, err := NewFlagEvaluator(opts...)
		if err != nil {
			t.Fatal(err)
		}
		r := e.UpdateState(cfg)
		if r.Success != permissive {
			t.Errorf("permissive=%v: %+v", permissive, r)
		}
		if !permissive && !(strings.Contains(r.Error, "/flags/f/targeting") && strings.Contains(r.Error, "deeper than the maximum")) {
			t.Errorf("want the rule depth error with its path, got: %s", r.Error)
		}
		e.Close()
	}
}

// lowestDataOffset is the lowest offset of the module's active data
// segments (all `i32.const` offsets in memory 0).
func lowestDataOffset(t *testing.T, b []byte) int64 {
	t.Helper()
	ids, payloads := wasmSections(t, b)
	lowest := int64(-1)
	for s, id := range ids {
		if id != 11 { // data section
			continue
		}
		p := payloads[s]
		n, k := binary.Uvarint(p)
		p = p[k:]
		for ; n > 0; n-- {
			mode, k := binary.Uvarint(p)
			p = p[k:]
			switch mode {
			case 1: // passive: no offset
			case 0, 2:
				if mode == 2 {
					_, k = binary.Uvarint(p) // memory index
					p = p[k:]
				}
				if p[0] != 0x41 { // i32.const
					t.Fatalf("data segment offset is not an i32.const (opcode %#x)", p[0])
				}
				off, k := readSLEB128(p[1:])
				if lowest < 0 || off < lowest {
					lowest = off
				}
				p = p[1+k+1:] // the opcode, the constant and `end`
			default:
				t.Fatalf("unknown data segment mode %d", mode)
			}
			size, k := binary.Uvarint(p)
			p = p[k+int(size):]
		}
	}
	if lowest < 0 {
		t.Fatal("no active data segment")
	}
	return lowest
}

// readSLEB128 decodes a signed LEB128 number and returns it with its length.
func readSLEB128(p []byte) (int64, int) {
	var v int64
	var shift uint
	for i, b := range p {
		v |= int64(b&0x7f) << shift
		shift += 7
		if b&0x80 == 0 {
			if shift < 64 && b&0x40 != 0 {
				v |= -1 << shift
			}
			return v, i + 1
		}
	}
	return 0, len(p)
}

// depthOf is the JSON nesting depth of s (no brackets in strings).
func depthOf(s string) int {
	d, m := 0, 0
	for _, c := range s {
		switch c {
		case '{', '[':
			d++
			m = max(m, d)
		case '}', ']':
			d--
		}
	}
	return m
}

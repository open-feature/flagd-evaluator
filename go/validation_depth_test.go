package evaluator

import (
	"fmt"
	"strings"
	"testing"
)

// maxRuleDepth mirrors the core's MAX_RULE_DEPTH: the deepest nesting of
// objects in a targeting rule that schema validation accepts.
const maxRuleDepth = 48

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
}

// rule nests the shape so that it holds `objects` objects (the leaf's
// included when it is one).
func (s ruleShape) rule(objects int) string {
	n := objects
	if strings.HasPrefix(s.leaf, "{") {
		n--
	}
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
			// At most the given objects, and below MAX_JSON_DEPTH (128): at
			// exactly 128 levels strict mode's whole-document fallback stops
			// at serde_json's recursion limit instead (still a clean
			// rejection, checked below).
			rule := shape.rule(objects)
			for depthOf(deepRuleConfig(rule, false)) > 127 {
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
								if !strings.Contains(r.Error, "deeper than the maximum of 48 objects") {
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

// At exactly MAX_JSON_DEPTH, a too-deep rule is still rejected cleanly in
// strict mode (by serde_json's recursion limit in the whole-document
// fallback) and loads in permissive mode.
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
		if strings.Contains(r.Error, "out of bounds") || strings.Contains(r.Error, "panic") || r.Success != permissive {
			t.Errorf("permissive=%v: %+v", permissive, r)
		}
		e.Close()
	}
}

// The worst shapes at exactly MAX_RULE_DEPTH validate with stack to spare:
// the high-water mark of the loader's shadow stack stays under 85%. A boon,
// schema or compiler change that makes validation frames larger fails here
// before it brings back the trap.
func TestValidationStackHeadroom(t *testing.T) {
	var stackSize int64
	for _, g := range parseGlobals(t, wasmBytes) {
		if g.mutable {
			stackSize = g.init // __stack_pointer starts at the top of the stack, which starts at 0
		}
	}
	if stackSize <= 0 {
		t.Fatal("no stack pointer global")
	}
	for _, shape := range deepRuleShapes {
		for _, permissive := range []bool{false, true} {
			for _, inEvaluators := range []bool{false, true} {
				objects := maxRuleDepth
				for depthOf(deepRuleConfig(shape.rule(objects), false)) > 128 {
					objects-- // fractional-bucket: 3 JSON levels per object
				}
				cfg := deepRuleConfig(shape.rule(objects), inEvaluators)
				used, msg := validationStackUsed(t, cfg, permissive, int(stackSize))
				pct := float64(used) * 100 / float64(stackSize)
				t.Logf("%-24s objects=%d permissive=%-5v evaluators=%-5v %7d bytes (%.0f%%)", shape.name, objects, permissive, inEvaluators, used, pct)
				if strings.Contains(msg, "out of bounds") || strings.Contains(msg, "deeper than") || strings.Contains(msg, "nesting depth") {
					t.Fatalf("%s: %s", shape.name, msg)
				}
				if pct > 85 {
					t.Errorf("%s permissive=%v evaluators=%v: %d of %d bytes of stack (%.0f%%), want at most 85%%",
						shape.name, permissive, inEvaluators, used, stackSize, pct)
				}
			}
		}
	}
}

// validationStackUsed loads cfg into a fresh loader instance whose stack was
// zeroed after a warm-up load (which compiles the schema) and returns the
// stack's high-water mark: the stack grows down from stackSize, so it is
// stackSize minus the lowest non-zero byte.
func validationStackUsed(t *testing.T, cfg string, permissive bool, stackSize int) (int, string) {
	t.Helper()
	var opts []Option
	if permissive {
		opts = append(opts, WithPermissiveValidation())
	}
	e, err := NewFlagEvaluator(opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	inst, err := e.spawnFrom(e.cache.Load().image)
	if err != nil {
		t.Fatal(err)
	}
	defer e.closeInstance(inst)
	if _, err := updateInstance(e.ctx, inst, []byte(`{"flags":{}}`)); err != nil {
		t.Fatal(err)
	}
	mem := inst.module.Memory()
	if !mem.Write(0, make([]byte, stackSize)) {
		t.Fatal("cannot zero the stack")
	}
	msg := ""
	if res, err := updateInstance(e.ctx, inst, []byte(cfg)); err != nil {
		msg = err.Error()
	} else if !res.Success {
		msg = res.Error
	}
	stack, ok := mem.Read(0, uint32(stackSize))
	if !ok {
		t.Fatal("cannot read the stack")
	}
	for i, b := range stack {
		if b != 0 {
			return stackSize - i, msg
		}
	}
	return 0, msg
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

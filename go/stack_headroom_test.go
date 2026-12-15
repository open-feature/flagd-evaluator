package evaluator

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// stackPath is one input that drives a code path deep: a configuration, the
// flag to evaluate and the context to evaluate it with.
type stackPath struct {
	name       string
	config     string
	flag       string
	ctx        map[string]interface{}
	permissive bool // only permissive and off modes load it (deeper than MAX_RULE_DEPTH)
	cold       bool // the instance's first call (the validator's compiles the schema)
}

// refChain nests wraps copies of open...close around leaf, spread over
// evaluators e0, e1, ... of at most perEval wraps each, chained by $ref;
// flag f's targeting is {"if":[{"$ref":"e0"},"on","off"]}.
func refChain(open, close, leaf string, wraps, perEval int) string {
	var b strings.Builder
	for h := 0; wraps > 0; h++ {
		n := min(wraps, perEval)
		wraps -= n
		l := leaf
		if wraps > 0 {
			l = fmt.Sprintf(`{"$ref":"e%d"}`, h+1)
		}
		if h > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"e%d":%s%s%s`, h, strings.Repeat(open, n), l, strings.Repeat(close, n))
	}
	return `{"$evaluators":{` + b.String() + `},"flags":{"f":{"state":"ENABLED","defaultVariant":"off",` +
		`"variants":{"on":true,"off":false,"true":true,"false":false},"targeting":{"if":[{"$ref":"e0"},"on","off"]}}}}`
}

// nestArray is n nested arrays around leaf.
func nestArray(n int, leaf interface{}) interface{} {
	v := leaf
	for i := 0; i < n; i++ {
		v = []interface{}{v}
	}
	return v
}

func stackPaths() []stackPath {
	x := map[string]interface{}{"x": true, "k": "user-1"}
	var paths []stackPath
	// Validation: the worst shapes at MAX_RULE_DEPTH, in a flag and in $evaluators.
	for _, shape := range deepRuleShapes {
		objects := maxRuleDepth
		for depthOf(deepRuleConfig(shape.rule(objects), false)) > 128 {
			objects--
		}
		for _, inEvaluators := range []bool{false, true} {
			paths = append(paths, stackPath{
				name:   fmt.Sprintf("validate/%s/%d/evaluators=%v", shape.name, objects, inEvaluators),
				config: deepRuleConfig(shape.rule(objects), inEvaluators), flag: "f", ctx: x,
			})
		}
	}
	// Past MAX_RULE_DEPTH, up to MAX_JSON_DEPTH: permissive and off modes
	// parse, compile and evaluate what validation does not see, and the
	// background validation (validate_flags) sees it whole.
	for _, shape := range deepRuleShapes {
		objects := 200
		for depthOf(deepRuleConfig(shape.rule(objects), true)) > 127 {
			objects--
		}
		paths = append(paths, stackPath{
			name:   fmt.Sprintf("json-depth/%s/%d", shape.name, objects),
			config: deepRuleConfig(shape.rule(objects), true), flag: "f", ctx: x, permissive: true,
		})
	}
	// $ref chains resolved to MAX_RESOLVED_DEPTH (256) and just past it.
	for _, c := range []struct{ name, open, close string }{
		{"not-object", `{"!":`, `}`},
		{"not-array", `{"!":[`, `]}`},
		{"and", `{"and":[true,`, `]}`},
		{"if-else", `{"if":[{"var":"x"},true,`, `]}`},
		{"fractional-variant", `{"fractional":[{"var":"k"},[`, `,1]]}`},
	} {
		perLevel := depthOf(c.open + c.close)
		for _, levels := range []int{254, 258} {
			wraps := (levels - 3) / perLevel
			paths = append(paths, stackPath{
				name:   fmt.Sprintf("resolved/%s/%d", c.name, 3+wraps*perLevel),
				config: refChain(c.open, c.close, `{"var":"x"}`, wraps, max(1, 6/perLevel)), flag: "f", ctx: x,
			})
		}
	}
	// Deep values: a context and a variant nested to MAX_JSON_DEPTH.
	deepCtx := map[string]interface{}{"x": nestArray(126, true), "y": nestArray(126, true)}
	paths = append(paths,
		stackPath{name: "context/var", config: deepRuleConfig(`{"if":[{"var":"x"},"on","off"]}`, false), flag: "f", ctx: deepCtx},
		stackPath{name: "context/equal", config: deepRuleConfig(`{"if":[{"==":[{"var":"x"},{"var":"y"}]},"on","off"]}`, false), flag: "f", ctx: deepCtx},
		stackPath{name: "context/in", config: deepRuleConfig(`{"if":[{"in":[{"var":"x"},[{"var":"y"}]]},"on","off"]}`, false), flag: "f", ctx: deepCtx},
	)
	// An object variant: the document's 4 levels, the object and 122 arrays.
	deep, _ := json.Marshal(map[string]interface{}{"v": nestArray(122, true)})
	paths = append(paths,
		stackPath{name: "variant/static", config: `{"flags":{"f":{"state":"ENABLED","defaultVariant":"on","variants":{"on":` + string(deep) + `,"off":{}}}}}`, flag: "f", ctx: x},
		stackPath{name: "variant/targeted", config: `{"flags":{"f":{"state":"ENABLED","defaultVariant":"off","variants":{"on":` + string(deep) + `,"off":{}},"targeting":{"if":[{"var":"x"},"on","off"]}}}}`, flag: "f", ctx: x},
	)
	// The first validation of a validator module instance compiles the
	// schema, then validates: its peak is the larger of the two, not their
	// sum. The evaluator module's first load is measured cold too.
	var worst ruleShape // the deepest for validation
	for _, shape := range deepRuleShapes {
		if shape.name == "fractional-variant" {
			worst = shape
		}
	}
	paths = append(paths,
		stackPath{name: "cold/empty", config: `{"flags":{}}`, flag: "f", ctx: x, cold: true},
		stackPath{name: "cold/" + worst.name, config: deepRuleConfig(worst.rule(maxRuleDepth), false), flag: "f", ctx: x, cold: true},
	)
	// YAML (update_state and prepare_flags take it when the text does not
	// start with `{`): the worst validation shape, and an object variant
	// nested to MAX_JSON_DEPTH in flow style (a rule cannot hold that many
	// arrays: they count at MAX_RULE_DEPTH, #353).
	paths = append(paths,
		stackPath{name: "yaml/" + worst.name, config: yamlConfig(worst.rule(maxRuleDepth)), flag: "f", ctx: x},
		stackPath{name: "yaml/arrays-122", flag: "f", ctx: x, config: "flags:\n  f:\n    state: ENABLED\n    defaultVariant: \"on\"\n" +
			"    variants: {\"on\": " + string(deep) + ", \"off\": {}}\n"},
	)
	return paths
}

// yamlConfig is deepRuleConfig's flag as a YAML document, with the rule in
// flow style (JSON is valid flow-style YAML).
func yamlConfig(rule string) string {
	return "flags:\n  f:\n    state: ENABLED\n    defaultVariant: \"off\"\n" +
		"    variants: {\"on\": true, \"off\": false, \"true\": true, \"false\": false}\n" +
		"    targeting: " + rule + "\n"
}

// stackSize is the shadow stack size of the module bin; it checks the
// stack lies first in memory, below the data, so zeroing [0, size) clears
// only it.
func stackSize(t *testing.T, bin []byte) int {
	t.Helper()
	var size int64
	for _, g := range parseGlobals(t, bin) {
		if g.mutable {
			size = g.init // __stack_pointer starts at the top of the stack, which starts at 0
		}
	}
	if size <= 0 {
		t.Fatal("no stack pointer global")
	}
	if lowest := lowestDataOffset(t, bin); lowest < size {
		t.Fatalf("data segment at %d, below the stack top %d: the stack is not first", lowest, size)
	}
	return int(size)
}

// paint zeroes an instance's stack; used returns its high-water mark since:
// the stack grows down from size, so size minus the lowest non-zero byte.
func paint(t *testing.T, inst *wasmInstance, size int) {
	t.Helper()
	if !inst.module.Memory().Write(0, make([]byte, size)) {
		t.Fatal("cannot zero the stack")
	}
}

func used(t *testing.T, inst *wasmInstance, size int) int {
	t.Helper()
	stack, ok := inst.module.Memory().Read(0, uint32(size))
	if !ok {
		t.Fatal("cannot read the stack")
	}
	for i, b := range stack {
		if b != 0 {
			return size - i
		}
	}
	return 0
}

// stackUse loads p on a fresh evaluator module instance (after a warm-up
// load, unless p.cold) and evaluates its flag there, and returns the stack
// high-water mark of the load and of the evaluation, with what went wrong.
// The evaluator module never validates (#348): its loads are the same in
// every validation mode.
func stackUse(t *testing.T, p stackPath, cache bool, size int) (load, eval int, problem string) {
	t.Helper()
	e, err := NewFlagEvaluator(WithCompileCache(cache), WithPoolMin(1), WithValidationMode(ValidationOff))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	inst, err := e.spawnFrom(e.cache.Load().image)
	if err != nil {
		t.Fatal(err)
	}
	defer e.closeInstance(inst)
	ctxBytes, err := json.Marshal(p.ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := new(EvaluationResult)
	if !cache {
		if !p.cold {
			if _, err := loadInstance(e.ctx, inst, []byte(`{"flags":{}}`)); err != nil {
				t.Fatal(err)
			}
		}
		paint(t, inst, size)
		res, err := loadInstance(e.ctx, inst, []byte(p.config))
		load = used(t, inst, size)
		if err != nil {
			return load, 0, "load failed: " + err.Error()
		}
		if !res.Success {
			return load, 0, "rejected: " + res.Error
		}
		update, table, _, err := res.caches()
		if err != nil {
			return load, 0, err.Error()
		}
		idx, ok := update.FlagIndices[p.flag]
		if !ok || update.PreEvaluated[p.flag] != nil {
			return load, 0, "" // no such flag, or a static one answered on the host
		}
		paint(t, inst, size)
		err = evaluateByIndexBin(e.ctx, inst, idx, table[idx], ctxBytes, out)
		eval = used(t, inst, size)
		if err != nil {
			return load, eval, err.Error()
		}
	} else {
		if !p.cold {
			if _, err := prepareInstance(e.ctx, inst, []byte(`{"flags":{}}`), nil); err != nil {
				t.Fatal(err)
			}
		}
		paint(t, inst, size)
		res, err := prepareInstance(e.ctx, inst, []byte(p.config), nil)
		load = used(t, inst, size)
		if err != nil {
			return load, 0, "load failed: " + err.Error()
		}
		if !res.Success {
			return load, 0, "rejected: " + res.Error
		}
		f, ok := res.CacheFlags[p.flag]
		if !ok {
			return load, 0, ""
		}
		entry := cacheEntry{hash: f.Hash, payload: []byte(f.Payload)}
		if entry.bin, err = binaryFlagFromPayload(entry.payload); err != nil {
			return load, 0, err.Error()
		}
		ptr, n, err := inst.writeContext(e.ctx, ctxBytes)
		if err != nil {
			t.Fatal(err)
		}
		paint(t, inst, size)
		_, err = e.evaluateCachedBin(e.ctx, inst, entry, ptr, n, out)
		eval = used(t, inst, size)
		if err != nil {
			return load, eval, err.Error()
		}
	}
	if out.ErrorCode != "" {
		problem = fmt.Sprintf("eval: %s %s", out.ErrorCode, out.ErrorMessage)
	} else {
		problem = "variant " + out.Variant
	}
	return load, eval, problem
}

// validateStackUse validates p.config on the validator module (#348), as
// ValidationStrict (validate_flags_since, no records) and the background
// validation of ValidationPermissive (validate_flags) do: on a spawn of the
// validator image, or on a fresh instance for p.cold (its first call
// compiles the schema). It returns each call's stack high-water mark, with
// what went wrong.
func validateStackUse(t *testing.T, e *FlagEvaluator, p stackPath, since bool, size int) (int, string) {
	t.Helper()
	var inst *wasmInstance
	var err error
	if p.cold {
		inst, err = e.instantiateValidator()
	} else {
		var img *image
		if img, err = e.validatorImage(); err == nil {
			inst, err = e.spawnValidator(img)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	defer e.closeInstance(inst)
	paint(t, inst, size)
	// validate_flags_since with a record that matches no flag: the module
	// splits the configuration and validates the reduced one, as a Strict
	// update with held tokens does (no records would validate it whole).
	var known []byte
	if since {
		known = make([]byte, len(reuseToken{}))
		known[0] = 1
	}
	res, _, err := validateInstance(e.ctx, inst, []byte(p.config), known, since)
	n := used(t, inst, size)
	if err != nil {
		return n, "validate failed: " + err.Error()
	}
	msgs := make([]string, 0, len(res.Errors))
	for _, ve := range res.Errors {
		msgs = append(msgs, ve.Message)
	}
	return n, fmt.Sprintf("valid=%v errors=%d %s", res.Valid, len(res.Errors), strings.Join(msgs, "; "))
}

// Every code path, driven to the limits that bound its recursion, stays
// under 85% of its module's shadow stack. On the validator module: schema
// validation (validate_flags and validate_flags_since) at MAX_RULE_DEPTH
// and, past it, at MAX_JSON_DEPTH, and the first validation, which
// compiles the schema. On the evaluator module: parsing at MAX_JSON_DEPTH,
// $ref resolution, compilation and evaluation at MAX_RESOLVED_DEPTH, deep
// contexts and variants. A boon, schema, compiler or toolchain change that
// makes frames larger fails here before it brings back a trap (#303, #309).
func TestStackHeadroom(t *testing.T) {
	size := stackSize(t, wasmBytes)
	valSize := stackSize(t, validatorBytes)
	t.Logf("shadow stack: evaluator module %d bytes, validator module %d bytes", size, valSize)
	val, err := NewFlagEvaluator(WithPoolMin(1)) // strict: compiles the validator module
	if err != nil {
		t.Fatal(err)
	}
	defer val.Close()
	worst := map[string]int{}
	for _, p := range stackPaths() {
		for _, since := range []bool{false, true} {
			what := "validate_flags"
			if since {
				what = "validate_flags_since"
			}
			n, problem := validateStackUse(t, val, p, since, valSize)
			t.Logf("%-46s %-20s                  %7d (%3.0f%%) %.120s", p.name, what, n, pct(n, valSize), problem)
			// No call fails (a trap would); within MAX_RULE_DEPTH no error
			// is a depth limit's.
			if !strings.HasPrefix(problem, "valid=") ||
				!p.permissive && (strings.Contains(problem, "deeper than") || strings.Contains(problem, "nesting depth")) {
				t.Errorf("%s %s: %s", p.name, what, problem)
			}
			worst[what] = max(worst[what], n)
			if pct(n, valSize) > 85 {
				t.Errorf("%s %s: %d of %d bytes of stack (%.0f%%), want at most 85%%", p.name, what, n, valSize, pct(n, valSize))
			}
		}
		for _, cache := range []bool{false, true} {
			load, eval, problem := stackUse(t, p, cache, size)
			t.Logf("%-46s cache=%-5v load %7d (%3.0f%%) eval %7d (%3.0f%%) %s",
				p.name, cache, load, pct(load, size), eval, pct(eval, size), problem)
			// No call fails (a trap would): a load is accepted (the
			// evaluator module does not validate), and an evaluation
			// returns a result (a flag resolved too deep is a
			// PARSE_ERROR).
			if problem != "" && !strings.HasPrefix(problem, "variant ") && !strings.HasPrefix(problem, "eval: ") {
				t.Errorf("%s cache=%v: %s", p.name, cache, problem)
			}
			group := p.name[:strings.Index(p.name, "/")]
			worst[group+"/load"] = max(worst[group+"/load"], load)
			worst[group+"/eval"] = max(worst[group+"/eval"], eval)
			for what, n := range map[string]int{"load": load, "eval": eval} {
				if pct(n, size) > 85 {
					t.Errorf("%s cache=%v %s: %d of %d bytes of stack (%.0f%%), want at most 85%%",
						p.name, cache, what, n, size, pct(n, size))
				}
			}
		}
	}
	for _, k := range slices.Sorted(maps.Keys(worst)) {
		t.Logf("worst %-20s %7d bytes", k, worst[k])
	}
}

func pct(n, size int) float64 { return float64(n) * 100 / float64(size) }

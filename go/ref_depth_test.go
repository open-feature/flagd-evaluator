package evaluator_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// Per-evaluator nesting stays at most ~22 JSON levels: the schema bounds the
// nesting of each rule text (#303). The resolved rules are what is deep.

// withPlainFlag is a configuration with evaluators (the inside of
// $evaluators), flag f with targeting, and flag plain, which uses no $ref
// and must keep working whatever happens to f.
func withPlainFlag(evaluators, targeting string) string {
	return `{"$evaluators":{` + evaluators + `},"flags":{` +
		`"f":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":` + targeting + `},` +
		`"plain":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"var":"x"},"on","off"]}}}}`
}

// chainConfig nests wraps copies of open...close around {"var":"x"}, spread
// over evaluators e0, e1, ... of at most perEval wraps each, chained by
// $ref. Flag f's targeting is {"if":[{"$ref":"e0"},"on","off"]}.
func chainConfig(open, close string, wraps, perEval int) string {
	var b strings.Builder
	for h := 0; wraps > 0; h++ {
		n := min(wraps, perEval)
		wraps -= n
		leaf := `{"var":"x"}`
		if wraps > 0 {
			leaf = fmt.Sprintf(`{"$ref":"e%d"}`, h+1)
		}
		if h > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"e%d":%s%s%s`, h, strings.Repeat(open, n), leaf, strings.Repeat(close, n))
	}
	return withPlainFlag(b.String(), `{"if":[{"$ref":"e0"},"on","off"]}`)
}

// refChainConfig is the configuration from #297: 64 evaluators e0..e63, each
// wrapping the next in depth nested `!`. f resolves to 64*depth*2 levels.
func refChainConfig(depth int) string {
	return chainConfig(`{"!":[`, `]}`, 64*depth, depth)
}

// evaluatorOptions are the four combinations of evaluation and validation
// modes.
func evaluatorOptions() map[string][]evaluator.Option {
	out := map[string][]evaluator.Option{}
	for _, cache := range []bool{false, true} {
		for _, permissive := range []bool{false, true} {
			opts := []evaluator.Option{evaluator.WithCompileCache(cache)}
			if permissive {
				opts = append(opts, evaluator.WithPermissiveValidation())
			}
			out[fmt.Sprintf("cache=%v/permissive=%v", cache, permissive)] = opts
		}
	}
	return out
}

// assertOnlyFFails loads config and checks that f is a PARSE_ERROR whose
// message contains reason, and that plain evaluates, through EvaluateFlag and
// EvaluateAll.
func assertOnlyFFails(t *testing.T, e *evaluator.FlagEvaluator, config, reason string) {
	t.Helper()
	if r := e.UpdateState(config); !r.Success {
		t.Fatalf("load failed: %s", r.Error)
	}
	ctx := map[string]interface{}{"x": true}
	all := e.EvaluateAll(ctx)
	for name, f := range map[string]*evaluator.EvaluationResult{"EvaluateFlag": e.EvaluateFlag("f", ctx), "EvaluateAll": all["f"]} {
		if f == nil || f.ErrorCode != evaluator.ErrorParseError || !strings.Contains(f.ErrorMessage, reason) {
			t.Errorf("%s f: got %+v, want PARSE_ERROR with %q", name, f, reason)
		}
	}
	for name, p := range map[string]*evaluator.EvaluationResult{"EvaluateFlag": e.EvaluateFlag("plain", ctx), "EvaluateAll": all["plain"]} {
		if p == nil || p.ErrorCode != "" || p.Value != true {
			t.Errorf("%s plain: got %+v", name, p)
		}
	}
}

// A $ref chain that resolves deeper than the core's MAX_RESOLVED_DEPTH (256)
// used to overflow the WASM stack in update_state / prepare_flags (a trap
// that failed the whole load). Now only that flag fails, with PARSE_ERROR
// naming the limit, in every mode (#297).
func TestRefChainResolvingTooDeepFailsOnlyItsFlag(t *testing.T) {
	for name, opts := range evaluatorOptions() {
		for _, depth := range []int{10, 11} {
			t.Run(fmt.Sprintf("%s/depth=%d", name, depth), func(t *testing.T) {
				assertOnlyFFails(t, newAPIEvaluator(t, opts...), refChainConfig(depth), "deeper than the maximum of 256 levels")
			})
		}
	}
}

// An evaluator that refers to the next one twice doubles the resolved rule
// at every hop (2^63 leaves at 64 hops) at a depth within the limit. The
// resolution budget stops it fast, with bounded memory, and only f fails: in
// a small configuration the shared budget (16x its size) runs out first; in
// a 4 MiB one, f's own 1 MiB cap does (without it, f grew the module to
// ~2.6 GB).
func TestRefFanOutFailsOnlyItsFlag(t *testing.T) {
	const hops = 64
	var b strings.Builder
	for h := 0; h < hops; h++ {
		if h > 0 {
			b.WriteByte(',')
		}
		if h < hops-1 {
			fmt.Fprintf(&b, `"e%d":{"and":[{"$ref":"e%d"},{"$ref":"e%d"}]}`, h, h+1, h+1)
		} else {
			fmt.Fprintf(&b, `"e%d":{"var":"x"}`, h)
		}
	}
	config := withPlainFlag(b.String(), `{"if":[{"$ref":"e0"},"on","off"]}`)
	padded := strings.TrimSuffix(config, "}}") +
		`,"pad":{"state":"ENABLED","defaultVariant":"p","variants":{"p":"` + strings.Repeat("p", 4<<20) + `"}}}}`
	for _, c := range []struct{ name, config, reason string }{
		{"small", config, "16x the configuration's size"},
		{"padded", padded, "1024 KB for this flag"},
	} {
		for name, opts := range evaluatorOptions() {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				e := newAPIEvaluator(t, opts...)
				start := time.Now()
				assertOnlyFFails(t, e, c.config, c.reason)
				if d := time.Since(start); d > 5*time.Second {
					t.Errorf("took %v", d)
				}
				// Telling in stateful mode; in compile-cache mode a loader
				// grown by prepare_flags is retired, not pooled.
				if m := e.MaxInstanceMemoryBytes(); m > 128<<20 {
					t.Errorf("instance memory %d MiB", m>>20)
				}
			})
		}
	}
}

// The chain resolving within the limit loads and evaluates: 64 hops x 1
// `{"!":[...]}` resolve to 131 levels.
func TestRefChainWithinResolvedDepthEvaluates(t *testing.T) {
	ctx := map[string]interface{}{"x": true}
	for name, opts := range evaluatorOptions() {
		t.Run(name, func(t *testing.T) {
			e := newAPIEvaluator(t, opts...)
			if r := e.UpdateState(refChainConfig(1)); !r.Success {
				t.Fatalf("load failed: %s", r.Error)
			}
			// An even number of negations of x is x.
			if r := e.EvaluateFlag("f", ctx); r.ErrorCode != "" || r.Value != true {
				t.Errorf("f: got %+v", r)
			}
			if r := e.EvaluateAll(ctx)["f"]; r == nil || r.ErrorCode != "" || r.Value != true {
				t.Errorf("EvaluateAll f: got %+v", r)
			}
		})
	}
}

// An `and` chain keeps its argument arrays when printed, so it is as deep in
// the compile-cache payload as resolved. At 255 levels it evaluates in both
// evaluation modes; at 257 both report the limit: the modes agree (#304 F2).
func TestRefAndChainAtResolvedDepthLimitModesAgree(t *testing.T) {
	ctx := map[string]interface{}{"x": true}
	// if (2 levels) + 2 per `and` + the leaf {"var":"x"} (1).
	for _, tc := range []struct {
		wraps int
		ok    bool
	}{{126, true}, {127, false}} {
		config := chainConfig(`{"and":[true,`, `]}`, tc.wraps, 11)
		results := map[string]*evaluator.EvaluationResult{}
		for name, opts := range evaluatorOptions() {
			t.Run(fmt.Sprintf("levels=%d/%s", 3+2*tc.wraps, name), func(t *testing.T) {
				e := newAPIEvaluator(t, opts...)
				if r := e.UpdateState(config); !r.Success {
					t.Fatalf("load failed: %s", r.Error)
				}
				r := e.EvaluateFlag("f", ctx)
				if tc.ok && (r.ErrorCode != "" || r.Value != true) {
					t.Errorf("f: got %+v", r)
				}
				if !tc.ok && (r.ErrorCode != evaluator.ErrorParseError || !strings.Contains(r.ErrorMessage, "256 levels")) {
					t.Errorf("f: got %+v, want PARSE_ERROR naming the limit", r)
				}
				results[name] = r
			})
		}
		type outcome struct {
			Value                                    interface{}
			Variant, Reason, ErrorCode, ErrorMessage string
		}
		var first *outcome
		for name, r := range results {
			o := outcome{r.Value, r.Variant, r.Reason, r.ErrorCode, r.ErrorMessage}
			if first == nil {
				first = &o
			} else if !reflect.DeepEqual(o, *first) {
				t.Errorf("levels=%d: %s gives %+v, another mode %+v", 3+2*tc.wraps, name, o, *first)
			}
		}
	}
}

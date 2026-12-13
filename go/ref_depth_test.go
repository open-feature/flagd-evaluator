package evaluator_test

import (
	"fmt"
	"strings"
	"testing"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

// refChainConfig is the configuration from #297: 64 evaluators e0..e63, each
// wrapping the next in depth nested `!`, the last wrapping {"var":"x"}. Every
// text is within the limits, but flag f resolves to a rule hops*depth*2
// levels deep. Flag plain must keep working whatever happens to f.
func refChainConfig(hops, depth int) string {
	var b strings.Builder
	b.WriteString(`{"$evaluators":{`)
	for h := 0; h < hops; h++ {
		if h > 0 {
			b.WriteByte(',')
		}
		leaf := `{"var":"x"}`
		if h < hops-1 {
			leaf = fmt.Sprintf(`{"$ref":"e%d"}`, h+1)
		}
		fmt.Fprintf(&b, `"e%d":%s%s%s`, h, strings.Repeat(`{"!":[`, depth), leaf, strings.Repeat(`]}`, depth))
	}
	b.WriteString(`},"flags":{` +
		`"f":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false},"targeting":{"if":[{"$ref":"e0"},"on","off"]}},` +
		`"plain":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"var":"x"},"on","off"]}}}}`)
	return b.String()
}

// A $ref chain that resolves deeper than the core's MAX_RESOLVED_DEPTH (512)
// used to overflow the WASM stack in update_state / prepare_flags (a trap
// that failed the whole load). Now only that flag fails, with PARSE_ERROR,
// in both validation modes and both evaluation modes (#297).
func TestRefChainResolvingTooDeepFailsOnlyItsFlag(t *testing.T) {
	ctx := map[string]interface{}{"x": true}
	for _, cache := range []bool{false, true} {
		for _, permissive := range []bool{false, true} {
			for _, depth := range []int{50, 60} {
				t.Run(fmt.Sprintf("cache=%v/permissive=%v/depth=%d", cache, permissive, depth), func(t *testing.T) {
					opts := []evaluator.Option{evaluator.WithCompileCache(cache)}
					if permissive {
						opts = append(opts, evaluator.WithPermissiveValidation())
					}
					e := newAPIEvaluator(t, opts...)
					if r := e.UpdateState(refChainConfig(64, depth)); !r.Success {
						t.Fatalf("load failed: %s", r.Error)
					}
					if r := e.EvaluateFlag("f", ctx); r.ErrorCode != evaluator.ErrorParseError {
						t.Errorf("f: got %+v, want PARSE_ERROR", r)
					}
					if r := e.EvaluateFlag("plain", ctx); r.ErrorCode != "" || r.Value != true {
						t.Errorf("plain: got %+v", r)
					}
					all := e.EvaluateAll(ctx)
					if r := all["f"]; r == nil || r.ErrorCode != evaluator.ErrorParseError {
						t.Errorf("EvaluateAll f: got %+v, want PARSE_ERROR", r)
					}
					if r := all["plain"]; r == nil || r.ErrorCode != "" || r.Value != true {
						t.Errorf("EvaluateAll plain: got %+v", r)
					}
				})
			}
		}
	}
}

// The same chain resolving within the limit loads and evaluates: 64 hops x
// 1 and x 3 `{"!":[...]}` resolve to 131 and 387 levels.
func TestRefChainWithinResolvedDepthEvaluates(t *testing.T) {
	ctx := map[string]interface{}{"x": true}
	for _, cache := range []bool{false, true} {
		for _, depth := range []int{1, 3} {
			t.Run(fmt.Sprintf("cache=%v/depth=%d", cache, depth), func(t *testing.T) {
				e := newAPIEvaluator(t, evaluator.WithCompileCache(cache))
				if r := e.UpdateState(refChainConfig(64, depth)); !r.Success {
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
}

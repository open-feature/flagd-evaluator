package evaluator

import (
	"encoding/json"
	"reflect"
	"testing"
)

// The update result contract (ARCHITECTURE.md, Update result and Flag-set
// metadata getter): the public result is success, error and changedFlags; the
// module's plumbing feeds the host caches only.

const updateResultConfig = `{"metadata": {"flagSet": "set-a", "$internal": "x"}, "flags": {
  "static": {"state": "ENABLED", "variants": {"on": true}, "defaultVariant": "on"},
  "targeted": {"state": "ENABLED", "variants": {"on": true, "off": false}, "defaultVariant": "off",
    "targeting": {"if": [{"==": [{"var": "tier"}, "gold"]}, "on", "off"]}}}}`

func TestUpdateResultHasOnlyPublicFields(t *testing.T) {
	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			e, res := newIsolationEvaluator(t, updateResultConfig, m.opts...)
			b, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]interface{}
			if err := json.Unmarshal(b, &fields); err != nil {
				t.Fatal(err)
			}
			want := map[string]interface{}{"success": true, "changedFlags": []interface{}{"static", "targeted"}}
			if !reflect.DeepEqual(fields, want) {
				t.Fatalf("got %s", b)
			}

			// Nothing changed: still a list, not nil.
			res, err = e.UpdateState(updateResultConfig)
			if err != nil || !res.Success || res.ChangedFlags == nil || len(res.ChangedFlags) != 0 {
				t.Fatalf("unchanged update: %+v, %v", res, err)
			}

			// The host caches are still built from the module's output.
			snap := e.cache.Load()
			if _, ok := snap.preEvaluated["static"]; !ok {
				t.Error("static flag is not answered on the host")
			}
			if p, ok := snap.requiredCtxKey["targeted"]; !ok {
				t.Error("targeted flag has no context plan")
			} else {
				assertContains(t, p.keys, "tier")
			}
			if r, err := e.EvaluateFlag("targeted", map[string]interface{}{"tier": "gold"}); err != nil || r.Variant != "on" {
				t.Errorf("targeted: %+v, %v", r, err)
			}
			if r, err := e.EvaluateFlag("static", nil); err != nil || r.Reason != ReasonStatic {
				t.Errorf("static: %+v, %v", r, err)
			}
		})
	}
}

func TestUpdateResultRejectedConfig(t *testing.T) {
	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			e, _ := newIsolationEvaluator(t, updateResultConfig, m.opts...)
			res, err := e.UpdateState(`{"flags": {"bad": {"state": "NOPE"}}}`)
			if err != nil {
				t.Fatal(err)
			}
			if res.Success || res.Error == "" || res.ChangedFlags == nil || len(res.ChangedFlags) != 0 {
				t.Fatalf("got %+v", res)
			}
			if got := e.FlagSetMetadata(); !reflect.DeepEqual(got, map[string]interface{}{"flagSet": "set-a"}) {
				t.Fatalf("flag-set metadata after a rejected update: %v", got)
			}
		})
	}
}

func TestFlagSetMetadataGetter(t *testing.T) {
	for _, m := range isolationModes {
		t.Run(m.name, func(t *testing.T) {
			e, err := NewFlagEvaluator(m.opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { e.Close() })
			if md := e.FlagSetMetadata(); md == nil || len(md) != 0 {
				t.Fatalf("before the first update: %#v", md)
			}
			// A rejected first update leaves it empty.
			if res, err := e.UpdateState(`not json`); err != nil || res.Success {
				t.Fatalf("got %+v, %v", res, err)
			}
			if md := e.FlagSetMetadata(); md == nil || len(md) != 0 {
				t.Fatalf("after a rejected first update: %#v", md)
			}

			if res, err := e.UpdateState(updateResultConfig); err != nil || !res.Success {
				t.Fatalf("got %+v, %v", res, err)
			}
			want := map[string]interface{}{"flagSet": "set-a"} // without $internal
			md := e.FlagSetMetadata()
			if !reflect.DeepEqual(md, want) {
				t.Fatalf("got %v", md)
			}
			md["flagSet"] = "mallory"
			if got := e.FlagSetMetadata(); !reflect.DeepEqual(got, want) {
				t.Fatalf("not a copy: %v", got)
			}
		})
	}
}

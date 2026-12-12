package evaluator

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
)

// footprintConfig generates n flags in a realistic mix: static, simple
// targeting, fractional, semver and disabled, some with metadata.
func footprintConfig(n int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}`, i)
		case 1:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"premium"]},{"in":[{"var":"email"},["a@x.io","b@x.io"]]}]},"on","off"]},"metadata":{"team":"t%d"}}`, i, i%7)
		case 2:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0","blue":"#00f"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",50],["green",30],["blue",20]]}}`, i)
		case 3:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"v1","variants":{"v1":{"limit":10,"name":"basic"},"v2":{"limit":100,"name":"pro"}},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.1.0"]},"v2",{"starts_with":[{"var":"email"},"admin"]},"v2","v1"]}}`, i)
		case 4:
			fmt.Fprintf(&b, `"flag-%d":{"state":"DISABLED","defaultVariant":"off","variants":{"on":1,"off":0}}`, i)
		}
	}
	b.WriteString(`},"metadata":{"flagSetId":"footprint"}}`)
	return b.String()
}

func rssBytes() int64 {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return -1
	}
	f := strings.Fields(string(data))
	pages, _ := strconv.ParseInt(f[1], 10, 64)
	return pages * int64(os.Getpagesize())
}

func mib(b int64) string { return fmt.Sprintf("%.2f", float64(b)/(1<<20)) }

// TestFootprint reports the per-instance memory at 100/1k/10k flags in both
// modes (#277). Opt-in: FLAGD_FOOTPRINT=1 go test -run TestFootprint -v.
//
// Columns, in 64 KiB pages unless noted: base is a fresh instance; load is
// the instance that loaded the configuration (stateful: the image every
// instance is spawned from; compile-cache: the prepare_flags loader); pool
// is the largest idle instance right after the load; warm is an instance
// after evaluating every flag once; rss is the resident memory (MiB) per
// instance spawned from the generation's image.
func TestFootprint(t *testing.T) {
	if os.Getenv("FLAGD_FOOTPRINT") == "" {
		t.Skip("set FLAGD_FOOTPRINT=1 to measure the instance footprint")
	}
	const spawn = 16
	keys := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("flag-%d", i)
		}
		return out
	}
	maxPages := func(fps []footprint) uint32 {
		var m uint32
		for _, fp := range fps {
			m = max(m, fp.Pages)
		}
		return m
	}
	evalCtx := map[string]interface{}{"targetingKey": "user-1", "tier": "premium", "email": "admin@x.io", "version": "2.3.0"}
	fmt.Printf("%-13s %6s %5s %5s %5s %5s %8s\n", "mode", "flags", "base", "load", "pool", "warm", "rss_MiB")
	for _, cc := range []bool{false, true} {
		for _, n := range []int{100, 1000, 10000} {
			e, err := NewFlagEvaluator(WithPermissiveValidation(), WithCompileCache(cc), WithPoolMin(1), WithPoolMax(4))
			if err != nil {
				t.Fatal(err)
			}
			base := e.ImageFootprint().Pages
			if r := e.UpdateState(footprintConfig(n)); !r.Success {
				t.Fatalf("update failed: %+v", r.Error)
			}
			mode, load := "stateful", e.ImageFootprint().Pages
			if cc {
				mode, load = "compile-cache", e.RecyclePages()
			}
			pool := maxPages(e.IdleFootprints())
			// Every idle instance evaluates every flag once (warm cache).
			if err := e.EvaluateOnEveryInstance(keys(n), evalCtx); err != nil {
				t.Fatal(err)
			}
			for _, k := range keys(n) {
				e.EvaluateFlag(k, evalCtx)
			}
			warm := maxPages(e.IdleFootprints())
			runtime.GC()
			debug.FreeOSMemory()
			before := rssBytes()
			closeAll, err := e.SpawnFromImage(spawn)
			if err != nil {
				t.Fatal(err)
			}
			after := rssBytes()
			closeAll()
			fmt.Printf("%-13s %6d %5d %5d %5d %5d %8s\n", mode, n, base, load, pool, warm, mib((after-before)/spawn))
			e.Close()
		}
	}
}

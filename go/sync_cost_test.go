package evaluator

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// syncCostConfig is n flags of the #309 footprint kinds with no two rules
// alike; the flags i with i%every == 0 (every > 0) are changed (their
// variant or rule), so a sync between version 0 and 1 changes n/every flags.
func syncCostConfig(n, every, version int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		v := 0
		if every > 0 && i%every == 0 {
			v = version
		}
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":%d,"off":0}}`, i, v+1)
		case 1:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"premium-%d-%d"]},{"in":[{"var":"email"},["a%d@x.io","b@x.io"]]}]},"on","off"]},"metadata":{"team":"t%d"}}`, i, i, v, i, i%7)
		case 2:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0","blue":"#00f"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",50],["green",%d],["blue",%d]]}}`, i, 30+v, 20+i)
		case 3:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"v1","variants":{"v1":{"limit":10,"name":"basic"},"v2":{"limit":100,"name":"pro"}},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.%d.%d"]},"v2",{"starts_with":[{"var":"email"},"admin%d"]},"v2","v1"]}}`, i, i, v, i)
		case 4:
			fmt.Fprintf(&b, `"flag-%d":{"state":"DISABLED","defaultVariant":"off","variants":{"on":%d,"off":0}}`, i, v+1)
		}
	}
	b.WriteString(`},"metadata":{"flagSetId":"sync-cost"}}`)
	return b.String()
}

func peakRSS() int64 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmHWM:") {
			kb, _ := strconv.ParseInt(strings.Fields(line)[1], 10, 64)
			return kb << 10
		}
	}
	return -1
}

func median(d []time.Duration) time.Duration {
	s := append([]time.Duration(nil), d...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// TestSyncCost measures what a sync costs in compile-cache mode (#274), or
// in stateful mode with FLAGD_SYNC_MODE=stateful (#330): UpdateState, and
// then evaluating every flag once on every pool instance (what the
// instances compile again after the sync, in compile-cache mode), for n
// flags with 1, 10% or 100% of them changed. Opt-in: FLAGD_SYNC_COST=1;
// FLAGD_SYNC_CASE picks one case ("1000/1", "20000/10pct", ...), so a
// driver runs each in a process of its own for its peak RSS.
//
// Columns: update and recompile are medians over the syncs (alternating
// between two versions of the configuration), in ms; heap is the Go heap in
// use and rss the resident memory after the syncs (MiB), peak the process
// peak RSS during the syncs (MiB; VmHWM, reset after the first load),
// recycle the recycle reference (pages), inst the largest
// instance memory (MiB). In stateful mode the recycle reference is the
// generation image's pages.
func TestSyncCost(t *testing.T) {
	if os.Getenv("FLAGD_SYNC_COST") == "" {
		t.Skip("set FLAGD_SYNC_COST=1 to measure the cost of a sync")
	}
	const pool = 4
	type change struct {
		name  string
		every func(n int) int
	}
	changes := []change{
		{"1", func(n int) int { return n }},
		{"10pct", func(int) int { return 10 }},
		{"100pct", func(int) int { return 1 }},
	}
	only := os.Getenv("FLAGD_SYNC_CASE")
	fmt.Printf("| flags | changed | update_ms | recompile_ms | heap_MiB | rss_MiB | sync_peak_MiB | recycle | inst_MiB |\n|---:|---|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, n := range []int{1000, 20000} {
		for _, c := range changes {
			name := fmt.Sprintf("%d/%s", n, c.name)
			if only != "" && only != name {
				continue
			}
			every := c.every(n)
			configs := [2]string{syncCostConfig(n, every, 0), syncCostConfig(n, every, 1)}
			keys := make([]string, n)
			for i := range keys {
				keys[i] = fmt.Sprintf("flag-%d", i)
			}
			ctx := map[string]interface{}{"targetingKey": "u-1", "tier": "premium", "email": "a1@x.io", "version": "2.1.0"}

			opts := []Option{WithPoolMin(pool), WithPoolMax(pool)}
			if os.Getenv("FLAGD_SYNC_MODE") == "stateful" {
				opts = append(opts, WithCompileCache(false))
			}
			e, err := NewFlagEvaluator(opts...)
			if err != nil {
				t.Fatal(err)
			}
			if r := e.UpdateState(configs[0]); !r.Success {
				t.Fatal(r.Error)
			}
			if err := e.EvaluateOnEveryInstance(keys, ctx); err != nil {
				t.Fatal(err)
			}
			runtime.GC()
			if err := os.WriteFile("/proc/self/clear_refs", []byte("5"), 0); err != nil { // resets VmHWM
				t.Log(err)
			}
			syncs := 21
			if n > 1000 {
				syncs = 7
			}
			var update, recompile []time.Duration
			for i := 1; i <= syncs; i++ {
				start := time.Now()
				r := e.UpdateState(configs[i%2])
				update = append(update, time.Since(start))
				if !r.Success {
					t.Fatal(r.Error)
				}
				if want := (n + every - 1) / every; len(r.ChangedFlags) != want {
					t.Fatalf("%s: %d changed flags, want %d", name, len(r.ChangedFlags), want)
				}
				start = time.Now()
				if err := e.EvaluateOnEveryInstance(keys, ctx); err != nil {
					t.Fatal(err)
				}
				recompile = append(recompile, time.Since(start))
			}
			runtime.GC()
			debug.FreeOSMemory()
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			fmt.Printf("| %d | %s | %.1f | %.1f | %s | %s | %s | %d | %s |\n", n, c.name,
				float64(median(update).Microseconds())/1000, float64(median(recompile).Microseconds())/1000,
				mib(int64(ms.HeapInuse)), mib(rssBytes()), mib(peakRSS()), e.RecyclePages(),
				mib(int64(e.MaxInstanceMemoryBytes())))
			e.Close()
		}
	}
}

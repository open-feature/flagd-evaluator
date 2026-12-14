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
// alike; a sync between version 0 and 1 changes n/every flags (every > 0):
// all of them for every == 1, and otherwise one flag with targeting per
// block of every flags (syncCostChanged), so each changed flag has a rule
// to compile.
func syncCostConfig(n, every, version int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		v := 0
		if syncCostChanged(i, every) {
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

// syncCostChanged reports whether flag i changes between the versions: for
// every == 1 all flags; for every < 0 all but every -every-th flag (-10:
// 90%); otherwise the flag at offset 1 + j%3 of the j-th block of every
// flags, so (every being a multiple of 5) the changed flags take the three
// kinds with targeting in turn (i%5 = 1, 2, 3) and never a static or
// disabled one.
func syncCostChanged(i, every int) bool {
	if every < 0 {
		return i%(-every) != 0
	}
	if every == 0 {
		return false
	}
	if every == 1 {
		return true
	}
	j := i / every
	return i-j*every == 1+j%3
}

// syncCostCount is the number of flags of n that change.
func syncCostCount(n, every int) int {
	c := 0
	for i := 0; i < n; i++ {
		if syncCostChanged(i, every) {
			c++
		}
	}
	return c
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
// flags with 1, 10%, 90% or 100% of them changed. Opt-in: FLAGD_SYNC_COST=1;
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
		{"90pct", func(int) int { return -10 }},
		{"100pct", func(int) int { return 1 }},
	}
	only := os.Getenv("FLAGD_SYNC_CASE")
	// FLAGD_SYNC_HOST_HEAP (MiB): a live heap of the host's own, kept for
	// the whole run (pointer-free, touched so it is resident).
	var hostHeap [][]byte
	if v := os.Getenv("FLAGD_SYNC_HOST_HEAP"); v != "" {
		mb, err := strconv.Atoi(v)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < mb; i++ {
			b := make([]byte, 1<<20)
			for j := range b {
				b[j] = byte(j)
			}
			hostHeap = append(hostHeap, b)
		}
	}
	defer runtime.KeepAlive(hostHeap)
	// FLAGD_SYNC_GC_SHARE (percent of the live heap) overrides
	// collectRetired's share.
	if v := os.Getenv("FLAGD_SYNC_GC_SHARE"); v != "" {
		pct, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		defer func(old uint64) { retiredGCShare = old }(retiredGCShare)
		retiredGCShare = pct
	}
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
				if want := syncCostCount(n, every); len(r.ChangedFlags) != want {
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
			t.Logf("%s: %d incremental updates, %d forced GCs", name, e.incrementalLoads.Load(), e.forcedGCs.Load())
			e.Close()
		}
	}
}

// The sync-cost cases change the flags they say, all with targeting.
func TestSyncCostChanged(t *testing.T) {
	for _, c := range []struct{ n, every, want int }{{1000, 1000, 1}, {1000, 10, 100}, {20000, 20000, 1}, {20000, 10, 2000}, {1000, 1, 1000}, {1000, -10, 900}} {
		got, kinds := 0, map[int]int{}
		for i := 0; i < c.n; i++ {
			if syncCostChanged(i, c.every) {
				got++
				kinds[i%5]++
			}
		}
		if got != c.want {
			t.Errorf("n=%d every=%d: %d changed, want %d", c.n, c.every, got, c.want)
		}
		if syncCostCount(c.n, c.every) != c.want {
			t.Errorf("n=%d every=%d: count %d", c.n, c.every, syncCostCount(c.n, c.every))
		}
		if c.every > 1 && (kinds[0] > 0 || kinds[4] > 0) {
			t.Errorf("n=%d every=%d: static or disabled flags changed: %v", c.n, c.every, kinds)
		}
	}
	a, b := syncCostConfig(1000, 10, 0), syncCostConfig(1000, 10, 1)
	if a == b {
		t.Fatal("versions equal")
	}
}

// driftConfig is n flags of the sync-cost kinds whose rules are shared: the
// rule of flag i depends on i%10 only, so a whole load compiles 30 rules.
// ver[i] changes flag i's variants, not its rule.
func driftConfig(ver []int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i, v := range ver {
		if i > 0 {
			b.WriteByte(',')
		}
		r := i % 10
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":%d,"off":0}}`, i, v+1)
		case 1:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":%d,"off":0},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"premium-%d"]},{"in":[{"var":"email"},["a%d@x.io","b@x.io"]]}]},"on","off"]}}`, i, v+1, r, r)
		case 2:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0","blue":"%d"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",50],["green",30],["blue",%d]]}}`, i, v, 20+r)
		case 3:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"v1","variants":{"v1":{"limit":%d},"v2":{"limit":100}},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.%d.0"]},"v2",{"starts_with":[{"var":"email"},"admin%d"]},"v2","v1"]}}`, i, v, r, r)
		case 4:
			fmt.Fprintf(&b, `"flag-%d":{"state":"DISABLED","defaultVariant":"off","variants":{"on":%d,"off":0}}`, i, v+1)
		}
	}
	b.WriteString(`},"metadata":{"flagSetId":"drift"}}`)
	return b.String()
}

// TestSyncDrift measures how far incremental generations drift above a
// whole load in stateful mode (#330): a loaded flag does not share its rule
// with the kept flags, so syncs that touch flags with shared rules add
// copies of them until a sync loads whole. Opt-in: FLAGD_SYNC_DRIFT=1.
// Each sync changes the variants of 1% of the flags (the next 1% in turn,
// so 100 syncs touch every flag once); prints the image after a whole load
// and after 10, 50, 100 and 200 syncs (pages), the syncs that loaded whole
// (the page guard tripped), and a fresh whole load of the last
// configuration.
func TestSyncDrift(t *testing.T) {
	if os.Getenv("FLAGD_SYNC_DRIFT") == "" {
		t.Skip("set FLAGD_SYNC_DRIFT=1")
	}
	newEv := func() *FlagEvaluator {
		e, err := NewFlagEvaluator(WithPoolMin(1), WithPoolMax(1), WithCompileCache(false))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	pages := func(e *FlagEvaluator) uint32 { return e.cache.Load().image.pages }
	fmt.Println("| flags | whole | 10 syncs | 50 | 100 | 200 | syncs that loaded whole | fresh whole load |")
	fmt.Println("|---|---|---|---|---|---|---|---|")
	for _, n := range []int{1000, 20000} {
		e := newEv()
		ver := make([]int, n)
		if r := e.UpdateState(driftConfig(ver)); !r.Success {
			t.Fatal(r.Error)
		}
		row := []string{strconv.Itoa(n), strconv.Itoa(int(pages(e)))}
		step := n / 100
		var whole []string
		for s := 1; s <= 200; s++ {
			loads := e.incrementalLoads.Load()
			start := ((s - 1) % 100) * step
			for i := start; i < start+step; i++ {
				ver[i]++
			}
			if r := e.UpdateState(driftConfig(ver)); !r.Success || len(r.ChangedFlags) != step {
				t.Fatalf("sync %d: %+v", s, r.Error)
			}
			if e.incrementalLoads.Load() == loads {
				whole = append(whole, strconv.Itoa(s))
			}
			if s == 10 || s == 50 || s == 100 || s == 200 {
				row = append(row, strconv.Itoa(int(pages(e))))
			}
		}
		fresh := newEv()
		if r := fresh.UpdateState(driftConfig(ver)); !r.Success {
			t.Fatal(r.Error)
		}
		row = append(row, strings.Join(whole, ", "), strconv.Itoa(int(pages(fresh))))
		fmt.Println("| " + strings.Join(row, " | ") + " |")
		e.Close()
		fresh.Close()
	}

	// A sync that leaves 10% of the flags: the image after it, and a fresh
	// whole load of the 10%.
	fmt.Println("\n| flags | whole | after a sync to 10% | fresh whole load of the 10% |")
	fmt.Println("|---|---|---|---|")
	for _, n := range []int{1000, 20000} {
		e, fresh := newEv(), newEv()
		ver := make([]int, n)
		if r := e.UpdateState(driftConfig(ver)); !r.Success {
			t.Fatal(r.Error)
		}
		full := pages(e)
		small := driftConfig(ver[:n/10])
		if r := e.UpdateState(small); !r.Success || len(r.ChangedFlags) != n-n/10 {
			t.Fatalf("shrink: %+v", r.Error)
		}
		if r := fresh.UpdateState(small); !r.Success {
			t.Fatal(r.Error)
		}
		fmt.Printf("| %d | %d | %d | %d |\n", n, full, pages(e), pages(fresh))
		e.Close()
		fresh.Close()
	}
}

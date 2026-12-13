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

// A module built with the alloc-stats feature can replace the embedded one
// for the footprint harness: FLAGD_WASM=path/to/flagd_evaluator.wasm.
func init() {
	if p := os.Getenv("FLAGD_WASM"); p != "" {
		b, err := os.ReadFile(p)
		if err != nil {
			panic(fmt.Sprintf("FLAGD_WASM: %v", err))
		}
		wasmBytes = b
	}
}

// footprintConfigDistinct is footprintConfig with per-flag literals, so no
// two targeting rules are equal (rule sharing is not overstated). With
// changeEvery > 0, every changeEvery-th flag gets a different rule (a reload
// with that share of flags changed): flags 1, 1+changeEvery, ..., which
// have rules when changeEvery is a multiple of 5.
func footprintConfigDistinct(n, changeEvery int) string {
	var b strings.Builder
	b.WriteString(`{"flags":{`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		tier := "premium"
		if changeEvery > 0 && i%changeEvery == 1 {
			tier = "gold"
		}
		switch i % 5 {
		case 0:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"on","variants":{"on":true,"off":false}}`, i)
		case 1:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"off","variants":{"on":true,"off":false},"targeting":{"if":[{"and":[{"==":[{"var":"tier"},"%s-%d"]},{"in":[{"var":"email"},["a%d@x.io","b@x.io"]]}]},"on","off"]},"metadata":{"team":"t%d"}}`, i, tier, i, i, i%7)
		case 2:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"red","variants":{"red":"#f00","green":"#0f0","blue":"#00f"},"targeting":{"fractional":[{"cat":[{"var":"$flagd.flagKey"},{"var":"targetingKey"}]},["red",50],["green",30],["blue",%d]]}}`, i, 20+i)
		case 3:
			fmt.Fprintf(&b, `"flag-%d":{"state":"ENABLED","defaultVariant":"v1","variants":{"v1":{"limit":10,"name":"basic"},"v2":{"limit":100,"name":"pro"}},"targeting":{"if":[{"sem_ver":[{"var":"version"},">=","2.%d.0"]},"v2",{"starts_with":[{"var":"email"},"%s%d"]},"v2","v1"]}}`, i, i, tier, i)
		case 4:
			fmt.Fprintf(&b, `"flag-%d":{"state":"DISABLED","defaultVariant":"off","variants":{"on":1,"off":0}}`, i)
		}
	}
	b.WriteString(`},"metadata":{"flagSetId":"footprint"}}`)
	return b.String()
}

// withInvalidFlag adds a flag the schema rejects (an unknown state), so
// validation falls back to the whole document.
func withInvalidFlag(config string) string {
	return strings.Replace(config, `{"flags":{`, `{"flags":{"bad":{"state":"BOGUS","defaultVariant":"on","variants":{"on":true}},`, 1)
}

const kib = 1 << 10

// TestFootprintStats reports where the memory of a load goes (#309), with a
// module built with the alloc-stats feature:
//
//	./scripts/build-wasm.sh --features alloc-stats --target-dir target/alloc-stats
//	FLAGD_FOOTPRINT_STATS=1 FLAGD_WASM=$PWD/../target/alloc-stats/wasm32-unknown-unknown/release/flagd_evaluator.wasm \
//	  go test -run TestFootprintStats -v
//
// Tables: (1) live bytes vs pages after a load; (2) the phases of a load at
// 10k flags; (3) retained bytes per flag by component; (4) reloads; (5) a
// configuration with an invalid flag in permissive mode.
func TestFootprintStats(t *testing.T) {
	if os.Getenv("FLAGD_FOOTPRINT_STATS") == "" {
		t.Skip("set FLAGD_FOOTPRINT_STATS=1 (and FLAGD_WASM) to measure where a load's memory goes")
	}
	newEval := func(cc bool) *FlagEvaluator {
		e, err := NewFlagEvaluator(WithPermissiveValidation(), WithCompileCache(cc), WithPoolMin(1), WithPoolMax(2))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	modeName := func(cc bool) string {
		if cc {
			return "compile-cache"
		}
		return "stateful"
	}
	configs := []struct {
		name string
		gen  func(n int) string
	}{
		{"mixed", footprintConfig},
		{"distinct", func(n int) string { return footprintConfigDistinct(n, 0) }},
	}
	maxPeak := func(st *allocStats) int {
		m := st.Peak
		for _, p := range st.Phases {
			m = max(m, p.Peak)
		}
		return m
	}
	baseLive := func(st *allocStats, configLen int) int {
		for _, p := range st.Phases {
			if p.Name == "entry" {
				return p.Live - configLen
			}
		}
		return -1
	}

	fmt.Println("## (1) live bytes vs pages after a load (KiB; pages of 64 KiB)")
	fmt.Printf("| mode | config | flags | config text | base live | peak live | live after | pages | memory | held, not live |\n|---|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, cc := range []bool{false, true} {
		for _, c := range configs {
			for _, n := range []int{100, 1000, 10000} {
				e := newEval(cc)
				cfg := c.gen(n)
				st, pages, err := e.LoaderStats(cfg)
				if err != nil {
					t.Fatal(err)
				}
				mem := int(pages) * wasmPageSize
				fmt.Printf("| %s | %s | %d | %d | %d | %d | %d | %d | %d | %d |\n", modeName(cc), c.name, n,
					len(cfg)/kib, baseLive(st, len(cfg))/kib, maxPeak(st)/kib, st.Live/kib, pages, mem/kib, (mem-st.Live)/kib)
				e.Close()
			}
		}
	}

	fmt.Println("\n## (2) phases of a load, 10k flags, mixed config (KiB; peak = highest live bytes within the phase)")
	for _, cc := range []bool{false, true} {
		e := newEval(cc)
		cfg := footprintConfig(10000)
		st, _, err := e.LoaderStats(cfg)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("\n%s (config text %d KiB)\n\n| phase | live at end | peak | live blocks | pages at end |\n|---|---:|---:|---:|---:|\n", modeName(cc), len(cfg)/kib)
		for _, p := range st.Phases {
			fmt.Printf("| %s | %d | %d | %d | %d |\n", p.Name, p.Live/kib, p.Peak/kib, p.Blocks, p.Pages)
		}
		e.Close()
	}

	fmt.Println("\n## (3) retained bytes per flag by component (stateful evaluator, wasm32)")
	fmt.Printf("| config | flags | rules | evaluator | parsing_result | logic/rule | targeting_text | variants | metadata | key_copy | binary_plans | required_context_keys |\n|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, c := range configs {
		for _, n := range []int{1000, 10000} {
			e := newEval(false)
			bd, err := e.FootprintBreakdown(c.gen(n))
			if err != nil {
				t.Fatal(err)
			}
			per := func(k string) int { return bd[k] / bd["flags"] }
			fmt.Printf("| %s | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d | %d |\n", c.name, bd["flags"], bd["rules"],
				per("evaluator"), per("parsing_result"), bd["logic"]/max(1, bd["rules"]), per("targeting_text"), per("variants"),
				per("metadata"), per("key_copy"), per("binary_plans"), per("required_context_keys"))
			e.Close()
		}
	}

	fmt.Println("\n## (4) reloads, 10k flags, distinct config, 1% of flags changed per reload (pages)")
	fmt.Printf("| mode | load | reload 1 | reload 2 | reload 5 | reload loader peak live (KiB) |\n|---|---:|---:|---:|---:|---:|\n")
	for _, cc := range []bool{false, true} {
		e := newEval(cc)
		pages := func() uint32 {
			if cc {
				return e.RecyclePages()
			}
			return e.ImageFootprint().Pages
		}
		var row []uint32
		for i := 0; i <= 5; i++ {
			changeEvery := 0
			if i%2 == 1 {
				changeEvery = 100
			}
			if r := e.UpdateState(footprintConfigDistinct(10000, changeEvery)); !r.Success {
				t.Fatalf("update failed: %+v", r.Error)
			}
			row = append(row, pages())
		}
		st, _, err := e.LoaderStats(footprintConfigDistinct(10000, 100))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("| %s | %d | %d | %d | %d | %d |\n", modeName(cc), row[0], row[1], row[2], row[5], maxPeak(st)/kib)
		e.Close()
	}

	fmt.Println("\n## (5) one invalid flag, permissive mode, 10k flags, mixed config")
	fmt.Printf("| mode | valid: peak live (KiB) | pages | with an invalid flag: peak live (KiB) | pages |\n|---|---:|---:|---:|---:|\n")
	for _, cc := range []bool{false, true} {
		e := newEval(cc)
		cfg := footprintConfig(10000)
		st, pages, err := e.LoaderStats(cfg)
		if err != nil {
			t.Fatal(err)
		}
		stBad, pagesBad, err := e.LoaderStats(withInvalidFlag(cfg))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("| %s | %d | %d | %d | %d |\n", modeName(cc), maxPeak(st)/kib, pages, maxPeak(stBad)/kib, pagesBad)
		e.Close()
	}
}

// TestFootprintReloads reports the image after a first load and after
// reloads of 10k flags in both modes (#309), with the release module.
// Opt-in: FLAGD_FOOTPRINT=1 go test -run TestFootprintReloads -v.
//
// mixed changes one flag per reload, distinct 1% of the flags. Columns are
// pages of 64 KiB: the image (stateful) or the recycle reference (compile
// cache) after the first load and after reloads 1, 2 and 5; rss is the
// resident memory (MiB) per instance spawned after reload 5.
func TestFootprintReloads(t *testing.T) {
	if os.Getenv("FLAGD_FOOTPRINT") == "" {
		t.Skip("set FLAGD_FOOTPRINT=1 to measure the instance footprint")
	}
	const spawn = 16
	mixed := footprintConfig(10000)
	configs := []struct {
		name string
		gen  func(i int) string
	}{
		{"mixed", func(i int) string {
			if i%2 == 1 {
				return strings.Replace(mixed, `"flag-0":{"state":"ENABLED","defaultVariant":"on"`, `"flag-0":{"state":"ENABLED","defaultVariant":"off"`, 1)
			}
			return mixed
		}},
		{"distinct", func(i int) string { return footprintConfigDistinct(10000, 100*(i%2)) }},
	}
	fmt.Printf("| mode | config | load | reload 1 | reload 2 | reload 5 | rss_MiB | validator |\n|---|---|---:|---:|---:|---:|---:|---:|\n")
	for _, cc := range []bool{false, true} {
		for _, c := range configs {
			e, err := NewFlagEvaluator(WithPermissiveValidation(), WithCompileCache(cc), WithPoolMin(1), WithPoolMax(4))
			if err != nil {
				t.Fatal(err)
			}
			mode := "stateful"
			pages := func() uint32 { return e.ImageFootprint().Pages }
			if cc {
				mode, pages = "compile-cache", e.RecyclePages
			}
			var row []uint32
			for i := 0; i <= 5; i++ {
				r := e.UpdateState(c.gen(i))
				if !r.Success {
					t.Fatalf("update failed: %+v", r.Error)
				}
				if i > 0 && len(r.ChangedFlags) == 0 {
					t.Fatalf("%s reload %d changed no flag", c.name, i)
				}
				row = append(row, pages())
			}
			runtime.GC()
			debug.FreeOSMemory()
			before := rssBytes()
			closeAll, err := e.SpawnFromImage(spawn)
			if err != nil {
				t.Fatal(err)
			}
			after := rssBytes()
			closeAll()
			fmt.Printf("| %s | %s | %d | %d | %d | %d | %s | %d |\n", mode, c.name, row[0], row[1], row[2], row[5], mib((after-before)/spawn), e.ValidatorPages())
			e.Close()
		}
	}
}

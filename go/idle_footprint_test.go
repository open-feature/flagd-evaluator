package evaluator

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestIdleFootprint breaks down the process memory of an evaluator built
// the way the relay builds it (#324): NewFlagEvaluator(WithPermissiveValidation()),
// the default pool and the shared compilation cache, under GOMAXPROCS=4.
// Opt-in: FLAGD_IDLE_FOOTPRINT=1 go test -run 'TestIdleFootprint$' -v.
//
// Every case runs in a fresh child process (the test binary again), so each
// starts from the same resident memory. A case is a flag count and a mode:
//
//   - idle: nothing prepared, as in the relay's startup, fetch and streams
//     scenarios (the relay prepares a flag on its first evaluation only);
//   - warm: every flag prepared (one PrepareFlags per flag, as the relay
//     does) and evaluated once, as after the rpc and ofrep scenarios;
//   - update: one UpdateState of the whole configuration, the only path
//     that builds the validator image and a loader (the relay never calls it).
//
// Phases: base (before anything), compiled (the module compiled into the
// shared cache), ready (NewFlagEvaluator returned), warm/update (after the
// mode's work), +2s (the relay samples idle RSS 2 s after /readyz), gc
// (runtime.GC), freeOS (debug.FreeOSMemory). Columns are MiB unless noted:
//
//   - rss, pss: /proc/self/smaps_rollup;
//   - file: file-backed mappings (the test binary, libraries);
//   - code: anonymous executable mappings, wazero's machine code (rss/size);
//   - heap: the Go heap (mappings the runtime names [anon: Go: heap], Go
//     1.27 and later; linear memory lives here);
//   - gort: the Go runtime's other named mappings (metadata, os stacks);
//   - anon: every other anonymous mapping (wazero's non-code mmaps, the
//     main thread's stack);
//   - obj, free, rel, goal: runtime/metrics heap objects (live and not yet
//     swept garbage), free (mapped, unused, not returned to the OS),
//     released (returned) and the GC goal; rt: runtime metadata, os stacks
//     and other runtime memory;
//   - alloc: bytes allocated on the heap since process start (cumulative);
//   - inst: pool instances; lin: their linear memory (Go heap, wazero
//     allocates it with make); img: the generation image; val: the
//     validator image (UpdateState only).
func TestIdleFootprint(t *testing.T) {
	if os.Getenv("FLAGD_IDLE_FOOTPRINT") == "" {
		t.Skip("set FLAGD_IDLE_FOOTPRINT=1 to run")
	}
	cases := []string{"10:idle", "10000:idle", "10:warm", "10000:warm", "10000:update"}
	if c := os.Getenv("FLAGD_IDLE_FOOTPRINT_CASES"); c != "" {
		cases = strings.Split(c, ",")
	}
	fmt.Println(idleHeader)
	for _, c := range cases {
		cmd := exec.Command(os.Args[0], "-test.run=^TestIdleFootprintChild$", "-test.count=1")
		cmd.Env = append(os.Environ(), "GOMAXPROCS=4", "FLAGD_IDLE_FOOTPRINT_CHILD="+c)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("case %s: %v\n%s", c, err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if rest, ok := strings.CutPrefix(line, "IDLEFP "); ok {
				fmt.Println(rest)
			}
		}
	}
}

const idleHeader = "| case | phase | rss | pss | file | code rss/size | heap | gort | anon | obj | free | rel | goal | rt | alloc | inst | lin | img | val |\n" +
	"|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|"

// TestIdleFootprintChild is one case of TestIdleFootprint, in its own process.
func TestIdleFootprintChild(t *testing.T) {
	c := os.Getenv("FLAGD_IDLE_FOOTPRINT_CHILD")
	if c == "" {
		t.Skip("run by TestIdleFootprint")
	}
	nStr, mode, _ := strings.Cut(c, ":")
	n, err := strconv.Atoi(nStr)
	if err != nil {
		t.Fatalf("case %q: %v", c, err)
	}
	var e *FlagEvaluator
	report := func(phase string) {
		fmt.Printf("IDLEFP | %s | %s | %s\n", c, phase, sampleIdle(e))
	}

	report("base")
	if err := pinShared(); err != nil {
		t.Fatal(err)
	}
	report("compiled")
	e, err = NewFlagEvaluator(WithPermissiveValidation())
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	report("ready")

	switch mode {
	case "idle":
	case "warm":
		ctx := map[string]interface{}{"targetingKey": "user-1", "email": "a@example.com"}
		for _, def := range relayFlagDefs(n) {
			flags, err := e.PrepareFlags(`{"flags":{` + def + `}}`)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range flags {
				if r := e.EvaluatePrepared(p, ctx); r.ErrorCode != "" {
					t.Fatalf("%s: %s %s", p.key, r.ErrorCode, r.ErrorMessage)
				}
			}
		}
		report("warm")
	case "update":
		if res := e.UpdateState(`{"flags":{` + strings.Join(relayFlagDefs(n), ",") + `}}`); !res.Success {
			t.Fatal(res.Error)
		}
		report("update")
	default:
		t.Fatalf("unknown mode %q", mode)
	}

	time.Sleep(2 * time.Second)
	report("+2s")
	runtime.GC()
	report("gc")
	debug.FreeOSMemory()
	report("freeOS")
}

// relayFlagDefs is the relay perfcheck's flag file (test/perfcheck/flags.go):
// n-2 static flags, one with targeting (ends_with and fractional) and the
// "generation" flag the changer rewrites.
func relayFlagDefs(n int) []string {
	defs := make([]string, 0, n)
	for i := 0; i < n-2; i++ {
		defs = append(defs, fmt.Sprintf(`"static-%05d":{"state":"ENABLED","variants":{"v1":true,"v2":false},"defaultVariant":"v1"}`, i))
	}
	defs = append(defs,
		`"targeted":{"state":"ENABLED","variants":{"v1":true,"v2":false},"defaultVariant":"v2","targeting":`+
			`{"if":[{"ends_with":[{"var":"email"},"@example.com"]},"v1",{"fractional":[{"var":"targetingKey"},["v1",50],["v2",50]]}]}}`,
		`"generation":{"state":"ENABLED","variants":{"g":"t0000000000000"},"defaultVariant":"g"}`)
	return defs
}

// smapsClasses sums Rss and Pss of /proc/self/smaps per mapping class.
type smapsClasses struct {
	rss, pss                                int64 // smaps_rollup totals
	file, code, codeSize, arena, goRT, anon int64 // Rss, except codeSize
}

func readSmaps() smapsClasses {
	var s smapsClasses
	if b, err := os.ReadFile("/proc/self/smaps_rollup"); err == nil {
		s.rss = smapsField(b, "Rss:")
		s.pss = smapsField(b, "Pss:")
	}
	f, err := os.Open("/proc/self/smaps")
	if err != nil {
		return s
	}
	defer f.Close()
	var class *int64
	var exec bool
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !strings.HasSuffix(fields[0], ":") { // a mapping header: start-end perms offset dev inode [path]
			start, end, _ := strings.Cut(fields[0], "-")
			lo, _ := strconv.ParseUint(start, 16, 64)
			hi, _ := strconv.ParseUint(end, 16, 64)
			exec = strings.Contains(fields[1], "x")
			path := ""
			if len(fields) >= 6 {
				path = strings.Join(fields[5:], " ")
			}
			switch {
			case path == "[anon: Go: heap]":
				class = &s.arena
			case strings.HasPrefix(path, "[anon: Go:"):
				class = &s.goRT // runtime metadata, os stacks
			case path != "" && !strings.HasPrefix(path, "["):
				class = &s.file
			case exec && path == "":
				class = &s.code
				s.codeSize += int64(hi - lo)
			default:
				class = &s.anon // other anonymous mappings, [stack], [vdso]
			}
			continue
		}
		if fields[0] == "Rss:" && class != nil {
			v, _ := strconv.ParseInt(fields[1], 10, 64)
			*class += v << 10
		}
	}
	return s
}

func smapsField(b []byte, name string) int64 {
	for _, line := range bytes.Split(b, []byte("\n")) {
		if rest, ok := bytes.CutPrefix(line, []byte(name)); ok {
			f := strings.Fields(string(rest))
			if len(f) > 0 {
				v, _ := strconv.ParseInt(f[0], 10, 64)
				return v << 10
			}
		}
	}
	return 0
}

var idleMetrics = []string{
	"/memory/classes/heap/objects:bytes",
	"/memory/classes/heap/free:bytes",
	"/memory/classes/heap/released:bytes",
	"/gc/heap/goal:bytes",
	"/memory/classes/metadata/other:bytes",
	"/memory/classes/metadata/mcache/inuse:bytes",
	"/memory/classes/metadata/mspan/inuse:bytes",
	"/memory/classes/os-stacks:bytes",
	"/memory/classes/other:bytes",
	"/memory/classes/profiling/buckets:bytes",
	"/gc/heap/allocs:bytes",
}

func sampleIdle(e *FlagEvaluator) string {
	sm := readSmaps()
	s := make([]metrics.Sample, len(idleMetrics))
	for i, n := range idleMetrics {
		s[i].Name = n
	}
	metrics.Read(s)
	v := func(i int) int64 { return int64(s[i].Value.Uint64()) }
	rt := v(4) + v(5) + v(6) + v(7) + v(8) + v(9)

	inst, lin, img, val := 0, int64(0), int64(0), int64(0)
	if e != nil {
		for _, in := range e.pool.instances() {
			inst++
			lin += int64(in.module.Memory().Size())
		}
		img = int64(len(e.cache.Load().image.mem))
		if e.validator != nil {
			val = int64(len(e.validator.mem))
		}
	}
	m := func(b int64) string { return fmt.Sprintf("%.1f", float64(b)/(1<<20)) }
	return strings.Join([]string{
		m(sm.rss), m(sm.pss), m(sm.file), m(sm.code) + "/" + m(sm.codeSize), m(sm.arena), m(sm.goRT), m(sm.anon),
		m(v(0)), m(v(1)), m(v(2)), m(v(3)), m(rt), m(v(10)),
		strconv.Itoa(inst), m(lin), m(img), m(val),
	}, " | ") + " |"
}

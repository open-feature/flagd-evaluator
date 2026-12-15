# flagd-evaluator Go Package

Pure Go package for evaluating feature flags with the flagd-evaluator WASM module, run by
[wazero](https://wazero.io/) (no CGO, no native dependencies). The module is embedded with
`//go:embed` and imports no host functions.

## Installation

```bash
go get github.com/open-feature/flagd-evaluator/go
```

## Usage

```go
package main

import (
	"context"
	"fmt"
	"log"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

func main() {
	e, err := evaluator.NewFlagEvaluator(evaluator.WithPermissiveValidation())
	if err != nil {
		log.Fatal(err)
	}
	defer e.Close()

	result := e.UpdateState(`{
		"flags": {
			"my-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [{ "==": [{ "var": "email" }, "admin@example.com"] }, "on", "off"]
				}
			}
		}
	}`)
	if !result.Success {
		log.Fatal(result.Error) // the previous configuration keeps serving
	}
	fmt.Println("Changed flags:", result.ChangedFlags)

	ctx := map[string]interface{}{"targetingKey": "user-123", "email": "admin@example.com"}
	r := e.EvaluateFlag("my-flag", ctx)
	if r.IsError() {
		log.Printf("%s: %s", r.ErrorCode, r.ErrorMessage)
	}
	fmt.Printf("Value: %v, Variant: %s, Reason: %s\n", r.Value, r.Variant, r.Reason)

	// The typed family is the flagd-api Resolve*Value: details, with an
	// error (*ResolutionError) when the caller's default applies.
	v, _, reason, _, err := e.ResolveBooleanValue(context.Background(), "my-flag", ctx)
	fmt.Println("Bool value:", v, reason, err)
}
```

## API

The public API follows the [wrapper API contract](../ARCHITECTURE.md#wrapper-api-contract): typed methods, coercion, error signalling, update result, metadata getter, disabled flags and lifecycle.

```go
func NewFlagEvaluator(opts ...Option) (*FlagEvaluator, error)
func (e *FlagEvaluator) Close() error

func (e *FlagEvaluator) UpdateState(configJSON string) *UpdateStateResult // JSON or YAML text
func (e *FlagEvaluator) FlagSetMetadata() map[string]any

func (e *FlagEvaluator) EvaluateFlag(flagKey string, ctx map[string]interface{}) *EvaluationResult
func (e *FlagEvaluator) EvaluateAll(ctx map[string]interface{}) map[string]*EvaluationResult

// Prepared flags, for hosts with their own flag store (see below).
func (e *FlagEvaluator) PrepareFlags(configJSON string) (map[string]PreparedFlag, error)
func (e *FlagEvaluator) PrepareFlagsFrom(previous map[string]PreparedFlag, configJSON string) (map[string]PreparedFlag, error)
func (e *FlagEvaluator) EvaluatePrepared(p PreparedFlag, ctx map[string]interface{}) *EvaluationResult
func (e *FlagEvaluator) EvaluatePreparedFlags(flags []PreparedFlag, ctx map[string]interface{}) []*EvaluationResult
func (e *FlagEvaluator) Forget(flags ...PreparedFlag)
func (p PreparedFlag) Key() string
func (p PreparedFlag) Same(q PreparedFlag) bool
func (p PreparedFlag) IsZero() bool
```

`FlagEvaluator` is safe for concurrent use. `EvaluateFlag` is the untyped evaluation: its
`Value` is the raw JSON value. The typed family is the flagd-api
`Resolve{Boolean,String,Int,Float,Object}Value` (`int64` integers), described
[below](#using-with-the-go-flagd-provider-experimental); there are no methods that return a bare
value.

Results are the caller's: `EvaluateFlag` returns a new `EvaluationResult` on every call, also
for static and disabled flags, with its own `FlagMetadata` map (empty, never nil, when there is
no metadata) and a copy of an object or array value. `Variant` is `""` when there is none.
`EvaluationResult` has unexported fields (a `resolve` rule's reason, the exact value of an
integer beyond ±2^53), so compare results field by field rather than with `reflect.DeepEqual`
against a hand-built one.

### Bulk evaluation

`EvaluateAll` evaluates every flag of the current configuration (OFREP bulk, flagd's
`ResolveAll`), and `EvaluatePreparedFlags` evaluates a slice of prepared flags. Each result is the
one `EvaluateFlag` or `EvaluatePrepared` gives for that flag. Disabled flags are included, with
reason `DISABLED`; drop them if your protocol leaves them out. A batch takes one pool instance for
all its targeting flags, sends the context once, and in the steady state makes one call into the
module. That is much cheaper than a loop of single evaluations, above all when more goroutines
evaluate than the pool has instances. `EvaluateAll` takes all its results from one configuration,
even while an `UpdateState` runs.

### Errors

Only `NewFlagEvaluator` (invalid module or options) and `PrepareFlags` (the same cases as a
failed `UpdateState`) return an `error`. Everything else is a result; `EvaluatePrepared` fails
as `EvaluateFlag` does, except that its errors carry no metadata (the flag-set metadata is the
host's), and the zero `PreparedFlag` is `ERROR` / `GENERAL`:

| Case | `EvaluateFlag` | `UpdateState` |
|------|----------------|---------------|
| unknown or empty key, no configuration loaded | `ERROR` / `FLAG_NOT_FOUND`, flag-set metadata | |
| context over 1 MiB (measured on what is sent after filtering) | `ERROR` / `INVALID_CONTEXT`, flag-set metadata | |
| context value JSON cannot represent (NaN, ±Inf, a cycle, a channel, a function) | `ERROR` / `INVALID_CONTEXT`, flag-set metadata | |
| targeting error, invalid context JSON (from the core) | `ERROR` / `PARSE_ERROR` | |
| trap in the module (the instance is retired, the pool refills), failed spawn, undecodable result | `ERROR` / `GENERAL`, flag-set metadata | `Success: false` |
| rejected configuration (invalid JSON or YAML, schema error in strict mode, limits), over 100 MB, undecodable output | | `Success: false`, the reason in `Error` |
| after `Close` | `ERROR` / `GENERAL`, "evaluator is closed", flag-set metadata | `Success: false`, "evaluator is closed" |

A failed update changes nothing: the configuration, its flag-set metadata and the host-side
caches keep serving. The `Resolve*Value` methods turn every `ERROR` result into a
`*ResolutionError` with the same code, and `SetFlags*` return an `error` when `Success` is false:
the flagd-api idiom on top of these results.

### Close

`Close` is idempotent: later calls return nil. It waits for a running `UpdateState`. Afterwards
every evaluation, including static, disabled and unknown flags answered on the host, is an
`ERROR` / `GENERAL` result with an "evaluator is closed" message, and every update returns
`Success: false`. An evaluation already running finishes, or fails as a `GENERAL` result when its
instance is closed under it; one waiting for a pool instance stops waiting.

`UpdateStateResult` has `Success`, `Error` and `ChangedFlags` (never nil; empty when the update is
rejected). `FlagSetMetadata` returns a copy of the flag-set metadata without `$`-prefixed keys: an
empty map before the first successful update, and replaced only by a successful one.

### Options

| Option | Effect |
|--------|--------|
| `WithValidationMode(m)` | `ValidationStrict` (default), `ValidationPermissive` or `ValidationOff`, see [Validation](#validation) |
| `WithPermissiveValidation()` | Same as `WithValidationMode(ValidationPermissive)`; an explicit `WithValidationMode` wins |
| `WithValidationWarningHandler(h)` | `func(ValidationWarnings)` that `ValidationPermissive` reports schema errors to (default: a warning on `slog.Default()`), see [Validation](#validation) |
| `WithPoolMin(n)` | Instances the pool starts with and shrinks back to (default 2) |
| `WithPoolMax(n)` | Most instances, the limit of parallel targeting evaluations (default `runtime.GOMAXPROCS(0)` at construction, which respects container CPU limits; at least the minimum) |
| `WithIdleTimeout(d)` | Idle time after which an instance above the minimum is retired (default 60 s; negative: never) |
| `WithCompileCache(enabled)` | Compile-cache mode (default `true`); `false` selects stateful mode, see [Modes](#modes) |
| `WithCompileCacheLimit(n)` | Drop an instance's compile cache when it would exceed `n` flags (compile-cache mode and prepared flags; 0 = unbounded) |
| `WithCompileCacheBytes(n)` | Drop an instance's compile cache when it reaches `n` bytes, by the module's estimate of the compiled size; flags with the same rule share it (compile-cache mode and prepared flags; 0 = unbounded; needs a module with `cache_bytes`, #344) |
| `WithCompilationCache(c)` | Compile the WASM module through the wazero cache `c` (for example on disk) instead of the shared in-memory one, see [Startup](#startup) |
| `WithoutCompilationCache()` | Compile the WASM module for this evaluator alone, freed by `Close` (about 1 s per evaluator, and a process-wide memory release each time, see [Memory](#memory)) |
| `WithoutMemoryRelease()` | Don't run the process-wide `debug.FreeOSMemory()` after a cold compilation or a large `UpdateState`, nor the GC after incremental stateful updates, see [Memory](#memory) |

#### Validation

The validation mode decides whether a configuration is checked against the flagd flag schema. Every
mode applies the other checks: the size limit, the JSON depth limit, the parse, the `$ref` budget and
the resolved depth. The rule depth limit (`MAX_RULE_DEPTH`) is part of the schema validation: rules
deeper than it load and evaluate in `ValidationPermissive` and `ValidationOff`.

The package embeds two WASM modules (#348): `flagd_evaluator.wasm` loads and evaluates and never
validates; `flagd_validator.wasm` holds the flag schema (`validate_flags`).
Which mode loads the validator module, and when:

| Mode | Load | Schema errors | Validator module |
|------|------|---------------|------------------|
| `ValidationStrict` (default) | loads, then validates what it loaded before it serves | `UpdateState` rejects the configuration (`Success: false`, `Error` the validator's `{"valid":false,"errors":[...]}`); `PrepareFlags` returns an error with it | compiled by `NewFlagEvaluator`, at the same time as the evaluator module; a compile failure fails `NewFlagEvaluator` |
| `ValidationPermissive` | loads at once, without the schema | validated in the background afterwards; reported to the warning handler | compiled by the background goroutine on its first validation, off the update path |
| `ValidationOff` | loads at once, without the schema | never checked: for configurations validated upstream | never compiled |

On the shared compilation cache the validator module is compiled once per process and kept, like
the evaluator module; a cold compilation releases its garbage to the OS (see [Memory](#memory)).
Each validation runs in a throwaway validator instance spawned from the validator image (an
instance that has validated an empty configuration, so the schema is compiled in it). In
`ValidationStrict`, `UpdateState` and `PrepareFlagsFrom` validate what they loaded before they
publish it (#362): after a whole load or prepare, the whole configuration; after an incremental
one, only the changed flags and everything that is not a flag (the reduced configuration the
evaluator module hands over with `take_load_reduced`). The flags kept passed the same validation
when they were loaded. An invalid configuration is rejected (an incremental one without a fallback
to a whole load), and the current generation, with its caches and tokens, keeps serving; a
configuration the evaluator module rejects is reported as before, without a validation.
`PrepareFlagsFrom` reuses only values prepared in its own validation mode.

In `ValidationPermissive`, each successful `UpdateState` queues its configuration for one background
goroutine per evaluator, which validates it on a throwaway instance (`validate_flags`). The queue
holds one entry, the latest: a newer update supersedes a pending validation and the result of one
in flight. The handler is called only when the configuration applied last is invalid, with
`ValidationWarnings{Errors []ValidationError}` (`Path`, a JSON pointer such as
`/flags/my-flag/state`, and `Message`). It runs on that goroutine, one call at a time; a panic in it
is recovered and logged. An update with the same bytes as the last one queued (compared by SHA-256)
is not validated or reported again, so a poller re-sending an invalid configuration gets one report
per change.

`Close` drops a pending validation and waits for one in flight, and for a running handler call, so
no handler call happens after it returns; the handler must not call `Close`. A validation cannot be
interrupted: `Close` can block for up to one validation, seconds for a very large configuration.
Each in-flight validation holds a copy of the configuration and a throwaway validator instance,
outside the pool's accounting (not counted against `WithPoolMax`); for a very
large configuration that instance can take several times its size.

The validator module must export `memory`, `alloc`, `dealloc` and `validate_flags` and import
nothing; a missing export fails where the module is first
compiled, with an error naming `flagd_validator.wasm`. The evaluator module exports neither
`validate_flags` nor `set_validation_mode`.

```go
e, err := evaluator.NewFlagEvaluator(
	evaluator.WithValidationMode(evaluator.ValidationPermissive),
	evaluator.WithValidationWarningHandler(func(w evaluator.ValidationWarnings) {
		for _, ve := range w.Errors {
			log.Printf("flag config: %s: %s", ve.Path, ve.Message)
		}
	}),
)
```

A flag the schema would reject still evaluates in `ValidationPermissive` and `ValidationOff`: for
example an unknown `state` is treated as enabled. `PrepareFlags` validates in the evaluator's mode too
(`ValidationStrict` only), without a background validation.

#### Startup

Compiling the 3.9 MB WASM module to machine code takes about a second. Evaluators share the
compiled code through a process-wide in-memory wazero `CompilationCache`, so only the first
evaluator in a process pays for it; every later one decodes the module and sets up its pool in
tens of milliseconds. Evaluators created at once wait for one compilation instead of each
compiling. The shared code, about 16 MB of machine code, stays in memory for the life of the
process, also after the last evaluator is closed; `WithoutCompilationCache()` gives an evaluator
its own compilation, freed by `Close`.

To skip the compilation in later processes too, keep the compiled code on disk, in a directory
only the current user can write:

```go
base, err := os.UserCacheDir() // ~/.cache, ~/Library/Caches, %LocalAppData%
if err != nil { /* ... */ }
cache, err := wazero.NewCompilationCacheWithDir(filepath.Join(base, "flagd-evaluator"))
if err != nil { /* ... */ }
e, err := evaluator.NewFlagEvaluator(evaluator.WithCompilationCache(cache))
// Close the cache only after every evaluator using it is closed.
```

The first process on a machine still compiles. To fill the directory at build time, with a
command for container images and the CPU-feature caveat, see [PRECOMPILE.md](PRECOMPILE.md).

- **Trust.** wazero runs the machine code it finds in the directory as is, and accepts an
  existing directory without checking its owner or mode. A directory other users can write, such
  as one under `os.TempDir()`, lets them plant code the process runs. Use a per-user directory
  (created with mode `0700`) and keep other writers out of it.
- **Keys.** The directory has a subdirectory per wazero version, OS and architecture; an entry's
  key is the module's content and the CPU's features. A directory shared by machines with
  different CPUs gets one entry per kind of CPU. Processes can share a directory: wazero writes an
  entry to a temporary file and renames it.
- **Size.** An entry is about 16 MB. Every new module (each flagd-evaluator release) and wazero
  version adds one, and old entries are not removed: clear the directory on upgrades, or put the
  version in its path.
- **Failures.** The cache only saves time. If compiling through it fails (a write error such as
  a read-only directory or a full disk, a corrupt entry, or a cache already closed), the
  evaluator uses the shared in-memory cache instead. An evaluator whose cache is closed while it
  is in use keeps evaluating, and moves to the shared cache the next time it creates an instance
  (an update or pool growth).

`NewFlagEvaluator` on a 16-core machine (`BenchmarkNewFlagEvaluator`, a startup probe, 3 rounds):

| | before (#276) | now |
|---|---:|---:|
| first evaluator in a process | 1.0–1.2 s | 1.0–1.1 s |
| every later evaluator | 1.0–1.4 s | 25–35 ms |
| first evaluator, on-disk cache already filled | – | 42–50 ms |

#### Memory

An idle evaluator adds about 40 MiB to a process: 48.5 MiB in all against 8.4 MiB before it,
in the test binary. Measured on Linux with Go 1.27, `GOMAXPROCS=4` and the default pool, per
mapping, with `FLAGD_IDLE_FOOTPRINT=1 go test -run 'TestIdleFootprint$' -v .`:

| part | MiB | where |
|---|---:|---|
| machine code | 15.5 | off the Go heap (executable mmap), shared by every evaluator on a cache |
| decoded module | 2 × ~4.5 | Go heap: one per evaluator, plus one held by the shared in-memory cache[^pin] (one in all since #326, see below) |
| pool instances' linear memory | 2 × 1.25 | Go heap; two at idle by default |
| generation snapshot | 1.2 | Go heap |
| other heap (call stacks, exports) | ~1.5 | Go heap |
| Go runtime growth | ~4.6 | runtime metadata and stacks |
| binary pages touched | ~5 | the program's own file: wazero's code and the embedded module |
| **total** | **~40** | |

[^pin]: With `WithCompilationCache` the evaluator holds the only decoded copy: the
    shared cache isn't used.

Since #326, evaluators on the shared cache (no cache option) share one wazero runtime, with
one decoded copy of each module (the validator module too, once it's needed), and create
their instances in it. `Close` closes the evaluator's own instances; the runtime stays for the
next evaluator. Call `Close` when you are done with an evaluator: one dropped without it keeps
its instances (about 1.25 MiB of linear memory each, two at idle) open in the shared runtime
until the GC finds the evaluator unreachable and a cleanup (`runtime.AddCleanup`) closes them.
In the same harness (`10:idle`), one evaluator went from 37.3 to 34.2 MiB RSS.
Eight Permissive evaluators that each loaded a configuration went from 102.7 to 58.4 MiB of
live heap: each one after the first adds about 6.5 MiB instead of 12. With
`WithCompilationCache` or `WithoutCompilationCache`, every evaluator still has its own runtime
and decoded modules.

Compiling the module allocates about 120 MiB of short-lived garbage on the Go heap. When
`NewFlagEvaluator` compiled the module, rather than hitting a cache, it calls
`debug.FreeOSMemory()` once before it returns. That's the first evaluator on a compilation
cache, or every evaluator with `WithoutCompilationCache()`. An on-disk cache hit, which
allocates under 32 MiB, doesn't call it. Without the call, the garbage stays resident until the
next GC, which an idle process runs only every two minutes. An idle process then showed about
135–140 MiB instead of 48.5 MiB, or either one, depending on when the last GC ran during the
compilation.

`debug.FreeOSMemory()` is **process-wide**. It runs a full GC of the host's heap too, then returns
all free heap to the OS. Its cost grows with the host's live heap: 3–7 ms right after the
compilation in a small process, longer in a host that already holds a large heap. The relay
reached `/readyz` in the same time with and without it, though it ran 1–3 more GC cycles
before getting there. A host that manages the GC itself (`debug.SetGCPercent(-1)`) or creates
evaluators while serving can turn it off with `WithoutMemoryRelease()`.

In stateful mode (`WithCompileCache(false)`), an update that loads only the changed flags (#330)
takes milliseconds where a whole load took seconds. Back to back, the generations such updates
retire (the old image and the pool's instances of it, about 176 MB at 20,000 flags with four
instances) raised the process peak: the runtime's own GC cycles fell mid-update, with two or
three generations alive, and set the heap goal from that. So the evaluator runs `runtime.GC()`
(no `FreeOSMemory`) once the memory incremental updates retired since the last such GC reaches
**a quarter of the live heap** (`/gc/heap/live:bytes`). A GC costs in proportion to the live
heap, and a host with a large heap of its own retires more before the next one, so the GC work
stays in proportion to what the updates retire. Seven back-to-back syncs, sync peak:

| process | flags, changed | before #330 (whole loads) | no GC | this GC |
|---|---|---:|---:|---:|
| evaluator only | 1,000, 1 | 189 MiB | 202 MiB | 131 MiB (21 GCs in 21 syncs) |
| evaluator only | 20,000, 1 | 720 MiB | 910 MiB | 714 MiB (7 GCs in 7 syncs) |
| evaluator only | 20,000, 10% | 720 MiB | 915 MiB | 556 MiB (7 GCs) |
| 2 GiB live host heap | 1,000, 1 | 2,726 MiB | 2,776 MiB | 2,776 MiB (no GC) |
| 2 GiB live host heap | 20,000, 1 | 4,599 MiB | 3,882 MiB | 3,581 MiB (1 GC in 7 syncs) |

A host syncing every few seconds usually runs GC cycles of its own in between, which collect the
retired generations too; this one only runs when the updates' share of the heap adds up.
`WithoutMemoryRelease()` turns it off as well.

A large `UpdateState` leaves garbage of its own (#345): the loader instance's WASM memory, 3–8
bytes per configuration byte, the decoded response and, in stateful mode, the image and the
instances spawned from it. Two things keep it down:

- **A reserved loader memory.** wazero grows a module's memory with `append`, so each
  `memory.grow` past the capacity copied the whole memory, and the module grows it a few pages
  at a time. A loader's memory is instead reserved at once (wazero's `experimental`
  `MemoryAllocator`) for what the evaluator's last whole load needed, scaled to the new
  configuration's size, or a per-byte default for the first one. Growth past the reservation
  goes by half, not by a quarter. Only configurations of 1 MiB or more, and only whole loads:
  an incremental update reserves nothing. A compile-cache update after the first sends reuse
  tokens, and the module decides whether it prepares only the changed flags or everything
  (flag-set metadata or `$evaluators` changed), so its reservation is lazy: the memory grows by
  half up to what the last incremental prepare needed per configuration byte, plus a quarter
  (5 bytes per byte before one was measured; one flag changed needs about 1.7 on #336's
  configuration and 4 on 100,000 tiny flags), and the first growth past that takes the
  reservation.
- **A release after a large load.** A whole load of a configuration of 1 MiB or more whose
  loader grew by 16 MiB or more (`UpdateState` in either mode, and `PrepareFlags`) calls
  `debug.FreeOSMemory()` once before it returns, as after a cold compilation, at most once every
  10 seconds per evaluator. The gate is the load itself, not the process's allocation meanwhile,
  so the host's own allocation never triggers it. Rejected loads and incremental updates don't
  release. **This is on by default**: the caller of a large `UpdateState` waits for a full GC
  (20–60 ms on #336's configuration in a small process, more with a large host heap). A host that
  tunes the GC itself (`GOGC`, `GOMEMLIMIT`, `debug.SetGCPercent`) can turn it off with
  `WithoutMemoryRelease()`, which also turns off the release after a cold compilation and the GC
  after incremental updates.

#336's configuration (13.5 MiB, 64 flags of 4096-branch chains, Strict), first `UpdateState` of a
fresh process, median of 3 alternating rounds:

| | compile cache, before | after | stateful, before | after |
|---|---:|---:|---:|---:|
| load time | 1,637 ms | 1,462 ms (−11%) | 1,011 ms | 981 ms (−3%) |
| peak RSS during the load | 568 MiB | 290 MiB (−49%) | 292 MiB | 241 MiB (−17%) |
| RSS after the load | 568 MiB | 116 MiB | 292 MiB | 204 MiB |
| Go heap allocated by the load | 710 MiB | 255 MiB (−64%) | 248 MiB | 208 MiB (−16%) |
| RSS after an idle GC | 104 MiB | 106 MiB | 206 MiB | 206 MiB |

The release brings the RSS after the load to what one GC gives (104 and 203 MiB before this
change); without it, an idle process gets there at the forced GC, up to two minutes later. The
reservation alone gives the load time, peak and allocation figures. A later compile-cache update
that prepares whole (flag-set metadata changed) takes the lazy reservation (#360): on #336's
configuration it allocates 320 MiB instead of 624 and peaks at 451 MiB instead of 580, on 100,000
tiny flags 406 MiB instead of 813 and 523 MiB instead of 728. An update that changes one flag takes
no reservation and costs what it did (allocation 3-12% lower).

To keep the memory down further:

- An on-disk cache (above) skips the compilation and its garbage in every later process. A
  restart then takes about 50 ms and about 40 MiB (RSS), and the shared in-memory cache holds
  no second decoded module.
- In a container, set `GOMEMLIMIT` below the memory limit, so the GC runs before the limit
  rather than only at twice the live heap.

#### Steady high concurrency

The pool starts with `WithPoolMin` instances and grows by one only when a goroutine has waited
50 µs for an instance, so under constant load it takes a while to reach `WithPoolMax`. If many
goroutines evaluate targeting flags all the time, start the pool at full size instead:

```go
e, err := evaluator.NewFlagEvaluator(
	evaluator.WithPoolMin(runtime.GOMAXPROCS(0)), // the maximum follows the minimum
)
```

On a 16-core machine (`benchmarks/go`, 5 × 2 s per scenario; U6/U7 in stateful mode, compile-cache
mode is within 10 %):

| | default (min 2) | `WithPoolMin(16)` |
|---|---:|---:|
| U6, 4 goroutines, ns/op aggregate | 212 | 153 |
| U7, 16 goroutines, ns/op aggregate | 125 | 63 |
| M1 RSS after loading 10,000 flags, compile cache | 82 MB | 83 MB |
| M1 RSS after loading 10,000 flags, stateful | 165 MB | 786 MB |

The cost is memory: every instance stays resident, and with the minimum equal to the maximum
`WithIdleTimeout` never shrinks the pool. In compile-cache mode a fresh instance holds no flags
and each one grows only with the flags it evaluates; in stateful mode every instance holds the
whole configuration.

## How it works

- **Instance pool.** The module is compiled once per compilation cache, by default once per process
  (see [Startup](#startup)). The first instance is set up (context buffer); every
  other instance is *spawned*: instantiated, its memory grown to the snapshot's size, and the
  snapshot copied in, with no parsing or validation. The snapshot of a generation is the linear
  memory of an idle instance after a successful `UpdateState` (stateful mode) or after setup
  (compile-cache mode). A whole load runs in an instance spawned from the loader image (an
  instance after setup that has loaded an empty configuration), so a generation's snapshot holds
  its own load only. Validation runs before, in the validator module (see [Validation](#validation)). In stateful mode an
  update after the first loads only the flags that changed (`load_flags_since`, #330), in an
  instance spawned from the current generation's image, which holds the others; it falls back
  to a whole load when most flags or a top-level member (`$evaluators`, flag-set metadata)
  changed, on a rejection (for the whole configuration's error), when the flag count fell below
  3/4 of the last whole load's, and when that instance's memory is over the last whole load's
  image (scaled up for flags added; checked before the image is copied). WASM memory never
  shrinks, so a generation's image is so at most a whole load's of 4/3 of its flags. Whether
  the module would load incrementally is asked first in a throwaway instance spawned from the
  loader image (`load_flags_since_possible`), so an update that loads whole copies no
  image. After incremental updates have retired a quarter of the live heap, one runs
  `runtime.GC()` (see [Memory](#memory); not with `WithoutMemoryRelease`).
  `ChangedFlags` is
  computed on the host from each flag's 64-bit definition hash: the flags added, removed or
  changed since the configuration that was serving (every flag on the first load), sorted by
  Unicode code point (UTF-8 byte order, the same in every wrapper). The hash is not
  collision-resistant; a collision would hide a change, which assumes trusted configuration
  sources. Memory is all of an instance's state between calls: the module's only
  mutable global, the stack pointer, is back at its initial value then (`TestSnapshotGlobals` checks
  this). The pool is built from spawn and retire:
  - it starts with `WithPoolMin` instances;
  - it grows by one when a goroutine has waited 50 µs for an instance (sustained contention;
    a single collision waits about one evaluation), up to `WithPoolMax`;
  - it retires instances idle longer than `WithIdleTimeout`, down to the minimum, checked lazily
    when instances are returned;
  - an instance whose call failed (a trap) is retired, never pooled; that call returns an
    `ERROR` / `GENERAL` result;
  - an instance returned with more than twice the generation's recycle reference in memory is
    retired (WASM memory never shrinks). The reference is the snapshot's size in stateful mode;
    in compile-cache mode it is the larger of the setup snapshot and the memory `prepare_flags`
    needed for the current configuration, so instances holding a large compile cache are not
    retired over and over;
  - the goroutine that retires an instance (trap, recycle, old generation) spawns its replacement
    from the current snapshot while the pool is below the minimum, so evaluations do not pay for
    it; a replacement that fails to spawn is left to the next evaluation. The pool size stays
    between `WithPoolMin` and `WithPoolMax`, except while a replacement is being spawned and
    after one failed to spawn.

  Each instance serves one goroutine at a time. The pool prefers the instance last returned on
  the caller's P (per-P `sync.Pool` hints over an idle flag per instance), so an evaluation
  usually runs on an instance whose memory is still in the current core's cache, and uncontended
  get/put take no shared lock. When every instance is busy, waiting goroutines are served in
  arrival order.
- **Host-side answers.** Static and disabled flags come from the pre-evaluated results of the
  last `UpdateState` and unknown flags get the core's `ERROR`/`FLAG_NOT_FOUND` result, both without a
  WASM call.
- **Targeting flags.** The context is serialized into a per-instance scratch buffer, filtered to
  the flag's `requiredContextKeys` when the core reports them, and evaluated with
  `eval_cached_bin` / `eval_compile_bin` (compile-cache mode) or `evaluate_by_index_bin`
  (stateful mode) together with the current Unix time. The core adds `$flagd.flagKey` and
  `$flagd.timestamp` (no default `targetingKey`). The result comes back as a binary code that
  is rebuilt from the flag's variant table (built from its payload in compile-cache mode,
  fetched after each `UpdateState` in stateful mode): one WASM call, no result
  memory. An error message, or the reason and metadata of a `resolve` rule, takes one more call
  for the message. See [ARCHITECTURE.md](../ARCHITECTURE.md#binary-evaluation-result) for the ABI.

### Modes

- **Compile cache (default).** `UpdateState` parses the configuration once on one instance
  (`prepare_flags_since`), spawned for it while the pool keeps serving and retired afterwards, and keeps a self-contained
  payload and hash per targeting flag on the host. Instances hold no flag state: each compiles a
  flag on first use (`eval_compile_bin`) and serves later calls from its own cache
  (`eval_cached_bin`). Updates are incremental: only the flags that changed are prepared again,
  and the next generation is the current one with those replaced, stored at once, so an
  evaluation sees one generation or the other. Instances keep their compiled flags across
  updates and forget only those of flags that changed or went away, on their next use; every
  generation spawns from the setup snapshot, so instances are kept across updates. Preparing
  and recompiling cost in proportion to the flags a sync changes; reading the configuration,
  hashing each flag's text and copying the host-side maps still touch every flag (about 1 ms at
  20,000 flags). Memory stays proportional to the flags actually evaluated, and update time
  does not grow with the pool size. Any change to `$evaluators`, the flag-set metadata or another
  top-level member (even whitespace) prepares every flag again.
- **Stateful (`WithCompileCache(false)`).** `UpdateState` loads the configuration (validated
  first, see [Validation](#validation)) in one instance, spawned for it, while the pool keeps serving. On success the loading
  instance's memory becomes the new generation's snapshot and the pool serves only the new
  generation from then on: instances of the old one are retired when idle or when they are
  returned, so no instance ever mixes generations. Update time does not grow with the pool size.

In both modes a rejected configuration returns `UpdateStateResult{Success: false}` with the
reason in `Error`, and the current generation keeps serving (see [Errors](#errors)).

For measurements see [BENCHMARKS.md](../BENCHMARKS.md).

### Prepared flags (hosts with their own store)

A host that keeps its own flag store, such as flagd with its sources, priorities and selectors,
uses the evaluator as its rule engine only. It prepares the flags it received and keeps each
`PreparedFlag` next to its own flag record. Then it evaluates the one flag its lookup returns:

```go
prepared, err := e.PrepareFlags(flagSetJSON) // {"flags": {...}, "metadata": {...}}, real keys
// store prepared[key] with the host's record for key …
res := e.EvaluatePrepared(record.prepared, evalCtx)
// when a sync changes the flag set: prepare only what changed, then forget
// only what changed or went away
current, err := e.PrepareFlagsFrom(previous, flagSetJSON)
for key, old := range previous {
	if next, ok := current[key]; !ok || !old.Same(next) {
		e.Forget(old)
	}
}
```

- **Values, not handles.** A `PreparedFlag` is an immutable value with unexported contents. The
  evaluator keeps no table of them, so there is nothing to free. It stays valid across
  `UpdateState`, other `PrepareFlags` calls and `Forget`. It isn't comparable with `==`: `Same`
  says whether two values are the same flag definition (same compiled entry), and `IsZero`
  whether a record holds one.
- **Real keys.** Each flag is prepared under its key in the configuration. `$flagd.flagKey` and
  the default `fractional` bucketing seed are that key's, so prepare each flag set under its
  own keys rather than under composite ones. `EvaluatePrepared` gives what `EvaluateFlag` gives
  for the same flag of the same configuration.
- **Fast path.** Static, disabled and context-independent flags are answered from the value
  without a pool instance. A targeting flag sends only the context keys its rule reads, then
  evaluates from the instance's compile cache, compiling from the value on a miss.
- **Incremental.** `PrepareFlagsFrom(previous, config)` prepares only the flags that changed
  since the values in `previous` and returns those very values for the others, so preparing
  costs in proportion to what a sync changes (the configuration is still read and hashed in
  full). Any change to `$evaluators`, the flag-set metadata or another top-level member prepares
  every flag again. Preparing a flag set again with `PrepareFlags` also gives unchanged flags a `Same`
  value, which keeps its compiled entry, but prepares every flag. A small configuration (up to 64 KiB) is prepared on a pool instance, so a
  call costs about its own size (~60 µs for one flag); a larger one gets a fresh loader instance
  (~10 ms more). `PrepareFlags` changes nothing in the evaluator's own configuration.
- **Eviction.** `Forget` drops the compiled entries of values the host no longer uses. Forget
  only the old values that aren't `Same` as their replacement: forgetting an unchanged one evicts
  the entry its replacement uses. Each instance applies `Forget` on its next use, so it never
  waits. Forgetting a value that is still in use is safe: it compiles again.
  `WithCompileCacheLimit` and `WithCompileCacheBytes` still bound every cache. After `Close`, `Forget` does nothing.
- **Bulk.** `EvaluatePreparedFlags(flags, ctx)` evaluates many values with one pool instance and
  one call into the module, with results in the order of `flags`.
- **Errors.** `EvaluatePrepared` results have `EvaluateFlag`'s shape, except that errors not
  from the flag (context, trap, zero value, closed) carry no metadata. Add the flag-set metadata
  on the host if your protocol needs it.

## Using with the Go flagd provider (experimental)

`FlagEvaluator` implements the Go flagd-api `Evaluator` interface (`flagdapi.Evaluator`, the Go
counterpart of the Java flagd-api `Evaluator`), so the Go flagd provider in in-process mode can
use it in place of flagd/core's evaluator:

```go
import (
	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
	flagd "github.com/open-feature/go-sdk-contrib/providers/flagd/pkg"
)

ev, err := flagdevaluator.NewFlagEvaluator()
if err != nil { ... }
defer ev.Close()
provider, err := flagd.NewProvider(flagd.WithInProcessResolver(), flagd.WithEvaluator(ev))
```

The interface uses only builtin and standard-library types, so `FlagEvaluator` satisfies it
structurally: this module imports neither the flagd-api module nor `github.com/open-feature/flagd/core`.
The default compile-cache mode suits provider use: the configuration is parsed once instead of
once per instance.

```go
func (e *FlagEvaluator) SetFlags(flagConfigurationJSON string) error
func (e *FlagEvaluator) SetFlagsAndGetChangedKeys(flagConfigurationJSON string) ([]string, error)
func (e *FlagEvaluator) FlagSetMetadata() map[string]any
func (e *FlagEvaluator) ResolveBooleanValue(ctx context.Context, flagKey string, evaluationContext map[string]any) (value bool, variant string, reason string, metadata map[string]any, err error)
func (e *FlagEvaluator) ResolveStringValue(ctx context.Context, flagKey string, evaluationContext map[string]any) (value string, variant string, reason string, metadata map[string]any, err error)
func (e *FlagEvaluator) ResolveIntValue(ctx context.Context, flagKey string, evaluationContext map[string]any) (value int64, variant string, reason string, metadata map[string]any, err error)
func (e *FlagEvaluator) ResolveFloatValue(ctx context.Context, flagKey string, evaluationContext map[string]any) (value float64, variant string, reason string, metadata map[string]any, err error)
func (e *FlagEvaluator) ResolveObjectValue(ctx context.Context, flagKey string, evaluationContext map[string]any) (value map[string]any, variant string, reason string, metadata map[string]any, err error)

type ResolutionError struct{ ... } // ErrorCode() string, Message() string, Error() = "CODE: message"
const ReasonFallback = "FALLBACK"
```

- **State.** `SetFlags*` wraps `UpdateState`. A rejected configuration returns an error and
  leaves the previous one in effect: flags, results and flag-set metadata. Changed keys (added,
  modified or removed) and the flag-set metadata come from the core, so the provider needs no
  store of its own.
- **Results** follow the flagd-api conventions (`github.com/open-feature/flagd/api`). The
  provider substitutes the caller's default value on errors and for `DISABLED` and `FALLBACK`.

  | Case | value | variant | reason | err (`ErrorCode()`) |
  |------|-------|---------|--------|-----|
  | static / default / targeting match | the variant's value | the variant | `STATIC` / `DEFAULT` / `TARGETING_MATCH` | nil |
  | no default variant and no match | zero | `""` | `FALLBACK` | nil |
  | disabled flag | zero | `""` | `DISABLED` | nil |
  | flag not found | zero | `""` | `ERROR` | `FLAG_NOT_FOUND` |
  | wrong type (a string for `ResolveBooleanValue`, a fraction for `ResolveIntValue`, an array for `ResolveObjectValue`, ...) | zero | the variant | `ERROR` | `TYPE_MISMATCH` |
  | targeting error / unknown variant | zero | `""` | `ERROR` | `PARSE_ERROR` / `GENERAL` |
  | oversized or unserializable context | zero | `""` | `ERROR` | `INVALID_CONTEXT` |
  | trap, after `Close` | zero | `""` | `ERROR` | `GENERAL` |
  | `resolve` with a reason | as without the reason | as without the reason | the rule's reason | as without the reason |

- **No default variant.** A flag without a default variant whose targeting (if any) selects no
  variant has no value and no variant: the caller's default applies. The core reports `FALLBACK`;
  the flagd-api methods return `ReasonFallback`, the flagd-api's reason for this case, and
  `EvaluateFlag` reports `DEFAULT`. This is the one documented exception to the contract's
  "`FALLBACK` is reported as `DEFAULT`" (decided in #254): flagd/core's evaluator returns
  `FALLBACK` at this level too, the flagd-api defines `ReasonFallback` for it, and the flagd
  api-testkit expects it; the provider reports it as `DEFAULT`.
- **Rule reasons.** A `resolve` targeting result may give a free-form reason, which every method
  returns as is, also when it is spelled like a standard reason (`DISABLED`, `ERROR`,
  `FALLBACK`, ...). It never changes the outcome: a rule reason `DISABLED` on a variant serves
  the variant, and a `null` variant without a default variant keeps the rule's reason instead
  of `FALLBACK`. Only the error code marks a failed evaluation.
- **Numbers.** As in flagd/core, `ResolveIntValue` accepts any number without a fractional part
  that fits in an int64 (`2.0` is 2); `1.5`, values outside the int64 range and `true` are
  `TYPE_MISMATCH`, never truncated. Integer variants beyond ±2^53 keep their exact value
  (`9223372036854775807` resolves as is), although `EvaluateFlag`'s `Value` is their
  `float64`. `ResolveFloatValue` accepts any number.
- **Metadata.** The flag-set metadata merged with the flag metadata, and a `resolve` rule's
  metadata on top, also on `TYPE_MISMATCH` (the flag resolved, its value has the wrong type).
  For missing flags and the core's errors it is the flag-set metadata ("best effort", flagd
  providers spec). Returned metadata
  maps and object values are copies the caller may modify.
- **Context.** The evaluation context is passed through as is. The core adds
  `$flagd.flagKey` and `$flagd.timestamp`, replacing a caller-supplied `$flagd`, so the
  provider must not add them. `ctx` is not used.

**Differences from flagd/core's `evaluator.NewJSON`.** `internal/conformance` is a separate,
test-only module (so flagd/core stays out of this module's `go.mod`). It runs both evaluators
side by side, in both modes, on every testbed flag file, every flag, every type and a set of
contexts. The results are identical except:

- **FLAG_NOT_FOUND** carries the flag-set metadata (flagd providers spec, "Flag Metadata");
  `NewJSON` returns empty metadata.
- **Other errors** carry the flag-set metadata only (same spec text); `NewJSON` returns the
  flag's merged metadata.
- **Arithmetic on a missing context value.** `+ - * / %` on a value the context lacks: the core
  takes `null` as 0 (as the JS provider's json-logic-engine does); `NewJSON` fails the flag with
  `PARSE_ERROR`; a non-numeric string operand is the reverse (`NewJSON` takes it as 0, the core
  fails with `PARSE_ERROR`). Kept by decision ([#280](https://github.com/open-feature/flagd-evaluator/issues/280)).
  The testbed scenarios always set the values.
- **The `resolve` operator.** It is in the flagd custom operations spec (testbed `@resolve`
  scenarios) but not in flagd/core v0.19.3, whose `NewJSON` fails those flags; the core resolves
  them.
- **Flags array with a duplicate key.** `NewJSON` accepts it (without distinct `flagSetId`s the
  last flag silently wins; with them its store keeps both); one `FlagEvaluator` holds one flag
  per key, so the core rejects the configuration
  ([#278](https://github.com/open-feature/flagd-evaluator/issues/278)).
- **No per-request selectors and no OpenTelemetry spans.** `NewJSON` can scope a request with a
  `store.Selector` in the `context.Context`. `FlagEvaluator` holds one flag set; selectors apply
  at sync time.

## Building and testing

```bash
make wasm    # build the module with ../scripts/build-wasm.sh and copy it here for go:embed
make test    # go test -v -count=1 ./...
make bench   # Go micro-benchmarks
make bench-unified   # cross-language comparison vs flagd/core (../benchmarks/go, see ../benchmarks/shared/SPEC.md)

cd internal/conformance && go test ./...   # flagd api-testkit and differential tests vs flagd/core (separate module)
```

`../scripts/build-wasm.sh` remaps local paths, so the module matches the committed
`flagd_evaluator.wasm` byte for byte.

Notable tests:

- `golden_results_test.go` compares every result, in both modes and on spawned instances, with
  the core's golden results
  (`../tests/fixtures/evaluation-golden.jsonl`, see
  [ARCHITECTURE.md](../ARCHITECTURE.md#golden-results-per-wrapper)).
- `internal/conformance/testkit_test.go` runs flagd's api-testkit
  (`github.com/open-feature/flagd/api-testkit`, the testbed's evaluator features from the
  `flagd-testbed/v4` Go module) against `FlagEvaluator` in both modes, and asserts
  `var _ flagdapi.Evaluator = (*FlagEvaluator)(nil)` at compile time. The `fractional-v1` and
  `fractional-v2` scenarios are excluded, as for flagd/core.
- `flagd_api_test.go` covers mapping, errors, changed keys, rejected configurations and
  concurrency (`go test -race`); `pool_test.go` covers the instance pool (growth, shrinking,
  recycling, trap recovery, atomic and failed updates) and `snapshot_test.go` the snapshot
  assumption.

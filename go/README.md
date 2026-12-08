# flagd-evaluator Go Package

Pure Go package for evaluating feature flags using the flagd-evaluator WASM module. Uses [wazero](https://wazero.io/) for zero-CGO WebAssembly execution.

## Features

- **Pure Go** — no CGO, no native dependencies
- **Embedded WASM** — binary bundled via `//go:embed` (~2.7MB)
- **Thread-safe** — safe for concurrent use from multiple goroutines
- **3 host-side optimizations**:
  - Pre-evaluation cache for static/disabled flags
  - Context key filtering (only serialize keys referenced by targeting rules)
  - Index-based WASM evaluation (O(1) flag lookup, no string serialization)

## Installation

```bash
go get github.com/open-feature/flagd-evaluator/go
```

## Usage

```go
package main

import (
	"fmt"
	"log"

	evaluator "github.com/open-feature/flagd-evaluator/go"
)

func main() {
	// Create evaluator (compiles WASM module)
	e, err := evaluator.NewFlagEvaluator(evaluator.WithPermissiveValidation())
	if err != nil {
		log.Fatal(err)
	}
	defer e.Close()

	// Load flag configuration
	config := `{
		"flags": {
			"my-flag": {
				"state": "ENABLED",
				"defaultVariant": "on",
				"variants": { "on": true, "off": false },
				"targeting": {
					"if": [
						{ "==": [{ "var": "email" }, "admin@example.com"] },
						"on", "off"
					]
				}
			}
		}
	}`
	result, err := e.UpdateState(config)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Changed flags:", result.ChangedFlags)

	// Evaluate with context
	ctx := map[string]interface{}{
		"targetingKey": "user-123",
		"email":        "admin@example.com",
	}
	evalResult, err := e.EvaluateFlag("my-flag", ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Value: %v, Variant: %s, Reason: %s\n",
		evalResult.Value, evalResult.Variant, evalResult.Reason)

	// Typed convenience methods (return default on error)
	val := e.EvaluateBool("my-flag", ctx, false)
	fmt.Println("Bool value:", val)
}
```

## Using with the Go flagd provider (experimental)

`FlagEvaluator` implements `flagdapi.Evaluator` from
`github.com/open-feature/go-sdk-contrib/tools/flagd-api`
([go-sdk-contrib#1153](https://github.com/open-feature/go-sdk-contrib/pull/1153)),
the Go counterpart of Java's flagd-api `Evaluator` that the Java
`FlagEvaluator` implements. The Go flagd provider (in-process mode) can then
use it in place of flagd/core's evaluator:

```go
import (
	flagdevaluator "github.com/open-feature/flagd-evaluator/go"
	flagd "github.com/open-feature/go-sdk-contrib/providers/flagd/pkg"
)

ev, err := flagdevaluator.NewFlagEvaluator(flagdevaluator.WithCompileCache())
if err != nil { ... }
defer ev.Close()
provider, err := flagd.NewProvider(flagd.WithInProcessResolver(), flagd.WithEvaluator(ev))
```

The interface uses only builtin and standard-library types, so
`FlagEvaluator` satisfies it structurally: this module does not import
go-sdk-contrib or `github.com/open-feature/flagd/core`.

**`WithCompileCache()` is recommended for in-process provider use.** The pool
instances then hold no flag state and compile a targeting rule on first use.
Per-evaluation cost is on par with the default stateful mode (unified
harness, #61: U2 1.57 µs vs 1.51 µs), but memory and update time are far lower
(M1 137 MB vs 819 MB, L1 43 ms vs 103 ms), because the stateful mode parses the
configuration into each of the `NumCPU` instances.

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

- **State.** `SetFlags*` wraps `UpdateState`. A rejected configuration
  returns an error and leaves the previous one in effect: flags, results and
  flag-set metadata. Changed keys (added, modified or removed) and the flag-set
  metadata come from the core, so the provider needs no store of its own.
- **Results** follow the flagd-api conventions. The provider substitutes the
  caller's default value on errors and for `DISABLED` and `FALLBACK`, and
  reports `FALLBACK` as `DEFAULT`.

  | Case | value | variant | reason | err (`ErrorCode()`) |
  |------|-------|---------|--------|-----|
  | static / default / targeting match | the variant's value | the variant | `STATIC` / `DEFAULT` / `TARGETING_MATCH` | nil |
  | no default variant and no match | zero | `""` | `FALLBACK` | nil |
  | disabled flag | zero | `""` | `DISABLED` | nil |
  | flag not found | zero | `""` | `ERROR` | `FLAG_NOT_FOUND` |
  | wrong type (a string for `ResolveBooleanValue`, a fraction for `ResolveIntValue`, an array for `ResolveObjectValue`, ...) | zero | the variant | `ERROR` | `TYPE_MISMATCH` |
  | targeting error / unknown variant | zero | `""` | `ERROR` | `PARSE_ERROR` / `GENERAL` |

- **No default variant.** For such a flag the core reports `DEFAULT` with no
  value and no variant. `FALLBACK` is returned instead because the provider
  would hand out the zero value for `DEFAULT` with an empty variant;
  `FALLBACK` gives the spec result (the caller's default, reason `DEFAULT`).
- **Numbers.** As in flagd/core, `ResolveIntValue` accepts any number without
  a fractional part that fits in an int64.
- **Metadata.** Metadata is the flag-set metadata merged with the flag
  metadata. For missing and erroneous flags it is the flag-set metadata
  ("best effort", flagd providers spec). Returned metadata maps and object
  values are copies the caller may modify; the provider writes its own
  metadata into the map.
- **Context.** The evaluation context is passed through as is. The core adds
  `$flagd.flagKey` and `$flagd.timestamp` itself, overwriting a
  caller-supplied `$flagd`, so the provider must not add them. `ctx` is not
  used yet; for a per-call deadline use `WithEvaluationTimeout`.

**Differences from flagd/core's `evaluator.NewJSON`.**
`internal/conformance` is a separate, test-only module, so flagd/core stays out
of this module's `go.mod`. It runs both evaluators side by side on every
testbed flag file, every flag, every type and 74 contexts (54,510 resolutions
per mode). The results are identical except:

- **FLAG_NOT_FOUND** carries the flag-set metadata (flagd providers spec,
  "Flag Metadata"); `NewJSON` returns empty metadata.
- **Other errors** carry the flag-set metadata only (same spec text);
  `NewJSON` returns the flag's merged metadata.
- **No `targetingKey` in the context.** The core injects `targetingKey: ""`,
  so a rule reading `{"var": "targetingKey"}` (e.g. `fractional`) sees `""`
  instead of `null`. Open question, not covered by the testbed.
- **`sem_ver` `^` with a pre-release** (`1.0.0-beta` vs `^1`). The core says
  no match (semver range rules); `NewJSON` says match (major version only).
  Open question, not covered by the testbed.
- **Accepted configurations.**
  - A default variant missing from `variants` makes `NewJSON` reject the
    whole set. The core loads it and reports `GENERAL` for that flag.
  - Flags given as an array are accepted by `NewJSON` and rejected by the
    core; the flagd schema only allows an object.
- **No per-request selectors and no OpenTelemetry spans.** `NewJSON` can scope
  a request with a `store.Selector` in the `context.Context`. `FlagEvaluator`
  holds one flag set; selectors apply at sync time.

**Tests.**

- `flagd_api_testbed_test.go` runs the testbed's evaluator suite
  (`testbed/evaluator/gherkin`, the scenarios of the flagd-api-testkit) with a
  small built-in Gherkin runner, through a factory. Once
  go-sdk-contrib's `tools/flagd-api-testkit` is released, it can be replaced by
  `testkit.Run(t, factory)`, with a compile-time
  `var _ flagdapi.Evaluator = (*FlagEvaluator)(nil)` in a test-only module.
- `flagd_api_test.go` covers mapping, errors, changed keys, rejected
  configurations and concurrency (`go test -race`).

## API

### Lifecycle

```go
func NewFlagEvaluator(opts ...Option) (*FlagEvaluator, error)
func (e *FlagEvaluator) Close() error
```

### Options

```go
func WithPermissiveValidation() Option  // Accept invalid configs with warnings
func WithCompileCache() Option          // Per-instance compile cache (recommended for the flagd provider)
```

### State Management

```go
func (e *FlagEvaluator) UpdateState(configJSON string) (*UpdateStateResult, error)
```

### Evaluation

```go
// Full result
func (e *FlagEvaluator) EvaluateFlag(flagKey string, ctx map[string]interface{}) (*EvaluationResult, error)

// Typed (return default on error)
func (e *FlagEvaluator) EvaluateBool(flagKey string, ctx map[string]interface{}, defaultValue bool) bool
func (e *FlagEvaluator) EvaluateString(flagKey string, ctx map[string]interface{}, defaultValue string) string
func (e *FlagEvaluator) EvaluateInt(flagKey string, ctx map[string]interface{}, defaultValue int64) int64
func (e *FlagEvaluator) EvaluateFloat(flagKey string, ctx map[string]interface{}, defaultValue float64) float64
```

## Building

```bash
# Build WASM from Rust source (requires Rust toolchain); runs ../scripts/build-wasm.sh,
# which remaps local paths so the binary matches the committed one byte for byte
make wasm

# Run tests
make test

# Run benchmarks
make bench

# Run the unified comparison benchmark (vs published github.com/open-feature/flagd/core,
# see ../benchmarks/shared/SPEC.md; lives in the separate ../benchmarks/go module)
make bench-unified
```

## Performance

The host-side optimizations provide significant speedups:

| Scenario | Description |
|----------|-------------|
| Static/disabled flags | ~0 ns (pre-evaluated cache, no WASM call) |
| Targeting (small context) | Filtered context + index-based evaluation |
| Targeting (large context) | Only needed keys serialized, massive savings |

Run `make bench` to see results on your hardware.

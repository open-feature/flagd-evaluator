# Precompiling the WASM modules (Go)

The first `NewFlagEvaluator` in a process compiles the embedded WASM modules to machine code:
about a second and a start-up memory peak of around 100 MiB (see [Startup](README.md#startup)).
A compilation cache on disk skips it, but only for the second process on a machine. This guide
fills that cache **at build time**, so no process compiles.

Measured once on a 16-core Intel Core Ultra X9 388H (Linux, amd64, wazero v1.12.0), the
`flagd-evaluator-precompile` command below, empty directory against filled directory:

| | time to get both modules ready |
|---|---:|
| empty directory (compiles, writes 2 entries) | ~0.85 s |
| filled directory (reads them) | ~0.03 s |

The entries are 11.3 MiB (evaluator) and 6.0 MiB (validator).

## The command

```sh
go run github.com/open-feature/flagd-evaluator/go/cmd/flagd-evaluator-precompile@<version> -dir ./flagd-cache
```

| Flag | |
|---|---|
| `-dir` | The cache directory to fill; created with mode `0700` if missing. Required. |
| `-validator` | Also compile the validator module (default `true`). Use `-validator=false` if every evaluator runs with `ValidationOff`. |

It creates an evaluator through the same public API your application uses, closes it, and exits
non-zero if no entries were written (wazero would otherwise fall back to compiling in memory
without telling anyone). It prints the entries and how long it took.

Which modules to compile follows the validation mode (see [Validation](README.md#validation)):

| Mode | Needs |
|---|---|
| `ValidationOff` | evaluator module only (`-validator=false`) |
| `ValidationStrict` (default), `ValidationPermissive` | evaluator and validator modules |

Compiling the validator when nothing uses it only costs 6 MiB of disk.

## Using the directory

```go
cache, err := wazero.NewCompilationCacheWithDir("/opt/flagd-cache/v0.3.1")
if err != nil { /* ... */ }
defer cache.Close(ctx) // after every evaluator is closed
e, err := evaluator.NewFlagEvaluator(evaluator.WithCompilationCache(cache))
```

The directory must be passed through `WithCompilationCache`; evaluators without the option use
the in-memory cache and ignore it.

## Container images

```dockerfile
FROM golang:1.26 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /app .
# Same go.mod as the application, so the same wazero version
RUN go run github.com/open-feature/flagd-evaluator/go/cmd/flagd-evaluator-precompile \
      -dir /flagd-cache/v0.3.1

FROM gcr.io/distroless/base-debian12
COPY --from=build /app /app
COPY --from=build --chown=root:root /flagd-cache/v0.3.1 /opt/flagd-cache/v0.3.1
USER 65532
ENTRYPOINT ["/app"]
```

- **Read-only at runtime.** Mount or leave the directory read-only (`chmod -R a-w`,
  `readOnlyRootFilesystem: true`). Reading a hit needs no write access (checked: a filled directory with all write bits removed is a hit). If an entry is missing
  (see the next section), wazero fails to write it, and the evaluator uses the in-memory cache:
  slower to start, not broken. The directory then never fills by itself; that is what the
  precompile step is for.
- Use the module version the application builds against. `go run ...@<version>` resolves wazero
  from the command's own `go.mod`; inside your module (as above, without `@version`) it uses
  your `go.sum`, which is the wazero your application runs. The cache's subdirectory name holds
  the wazero version, so a mismatch is a miss.

## CPU and platform keys

wazero v1.12.0 stores entries under `<dir>/wazero-<wazero version>-<GOARCH>-<GOOS>/`, and names
each file by a SHA-256 over the module's content and **the CPU's feature flags** of the machine
that compiled it (`fileCacheKey` in wazero's `internal/engine/wazevo/engine_cache.go`, with
`platform.CpuFeatures` from `cpuid_amd64.go` and `cpuid_arm64.go`; on other architectures the
flags are zero). The machine code is generated for the features it was compiled on (for example
SSE4.1 or AVX2 on amd64, atomics on arm64), so wazero will not load an entry from another kind of
CPU.

The consequence: **precompiling on a build machine whose CPU features differ from production's
gives a miss.** Nothing fails; the process compiles as before (and cannot write the entry if the
directory is read-only).

Check for a hit on the target:

- Run the command there with `-dir` on a copy of the shipped directory. A hit prints a time in
  tens of milliseconds, and no new file appears in the `wazero-...` subdirectory. A miss takes
  about a second and adds files whose names differ from the shipped ones.
- Or time `NewFlagEvaluator` in the application's start-up (a log line around the call).

If they differ, either:

- build on the target platform: the same instance type, or `docker buildx build --platform
  linux/arm64` on a builder of that architecture, never an emulated one (QEMU reports its own CPU features);
- or precompile at first start into a **persistent volume** (the cache directory on a volume
  that outlives the container) instead of at build time: the first process on each kind of CPU
  compiles and writes, the rest hit. A directory shared by machines with different CPUs holds
  one entry per kind of CPU.

## Versioning

Entries are named by content, one per module, wazero version and CPU kind; nothing removes old
ones. Put the flagd-evaluator version in the directory path (`/opt/flagd-cache/v0.3.1`), as in
the Dockerfile, so an upgrade starts from an empty directory and the image never carries old
entries.

## Trust

wazero executes the machine code it finds in the directory as is, and accepts an existing
directory without checking its owner or mode. Whoever can write there can run code in your
process. In an image: create it in the build stage, own it by root, make it read-only for the
application's user. On a host: a per-user directory with mode `0700`, never under `os.TempDir()`.
See also [Startup](README.md#startup).

## Measuring

The command prints how long the modules took. In the application, time the constructor:

```go
start := time.Now()
e, err := evaluator.NewFlagEvaluator(evaluator.WithCompilationCache(cache))
log.Printf("flagd evaluator ready in %s", time.Since(start))
```

Around 30-50 ms is a hit; around a second is a compile. `go test -run '^$' -bench
BenchmarkNewFlagEvaluator` in this package measures the same on your machine.

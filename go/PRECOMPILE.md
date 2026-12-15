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
go run github.com/open-feature/flagd-evaluator/go/cmd/flagd-evaluator-precompile@go/vX.Y.Z -dir ./flagd-cache
```

| Flag | |
|---|---|
| `-dir` | The cache directory to fill; created with mode `0700` if missing. Required. |
| `-validator` | Also compile the validator module (default `true`). Use `-validator=false` if every evaluator runs with `ValidationOff`. |

The command works on amd64 and arm64 only (it fails elsewhere): on other platforms wazero
interprets the modules, and there is no machine code to cache. `@go/vX.Y.Z` is a release of the
Go module that contains the command; with `@tag` wazero's version is the one in that tag's
`go.mod`, which must equal your application's (the cache path holds it), so inside your own
module run it without a version, as in the Dockerfile below.

It creates an evaluator through the same public API your application uses, closes it, and exits
non-zero unless the entries this run needs are in `-dir` (wazero would otherwise fall back to
compiling in memory without telling anyone). Other files in the directory, such as entries of
older versions, do not count.

The command compiles twice: into `-dir`, and into a scratch directory under `os.TempDir()` (about
17 MiB, removed on exit) whose entry names tell it what `-dir` must hold. A build stage needs a
writable `TMPDIR` (or `/tmp`) for it. It prints the entries and how long it took.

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
# The runtime user must be able to read the directory: wazero creates it 0700 and the
# entries 0600, owned by the build user (root)
RUN chmod -R a+rX /flagd-cache

FROM gcr.io/distroless/base-debian12
COPY --from=build /app /app
COPY --from=build --chown=root:root /flagd-cache/v0.3.1 /opt/flagd-cache/v0.3.1
USER 65532
ENTRYPOINT ["/app"]
```

- **Readable by the runtime user.** Without the `chmod`, the image looks fine and starts cold
  every time: user 65532 cannot open the root-owned `0700` directories and `0600` entries, and
  wazero's error is swallowed by the in-memory fallback. Checked with a rootless `podman build`
  and `podman run` (uid 65532, `--read-only`) of this Dockerfile on the machine above:
  37-40 ms with the `chmod`, 1.39 s without it.
- **Read-only at runtime.** Mount or leave the directory read-only (`chmod -R a-w`,
  `readOnlyRootFilesystem: true`). Reading a hit needs no write access (checked as the owner and as uid 65532 with `--read-only`). If an entry is missing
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
`platform.CpuFeatures` from `cpuid_amd64.go` and `cpuid_arm64.go`; other architectures are
unsupported, see above). The flags are few: on amd64 SSE4.1, BMI1 and ABM (set when BMI1, BMI2
and POPCNT are all present), on arm64 ATOMICS (v1.12.0). The key changes only when one of those differs, and most x86-64 servers of the last
decade have all three, so a cache built on one is likely to hit on another; arm64 hosts
(Graviton-class, Apple) all match unless one lacks atomics. A different architecture or OS, or
another wazero version, is always a different directory.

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
  linux/arm64` on a builder of that architecture, preferably not an emulated one (an emulator may report different CPU features than the host);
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
process. In an image: create it in the build stage, own it by root, and make it readable but
not writable for the application's user (`chmod -R a+rX`, as above). On a host: a per-user directory with mode `0700`, never under `os.TempDir()`.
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

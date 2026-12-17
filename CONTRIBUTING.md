# Contributing to flagd-evaluator

Thank you for your interest in contributing to flagd-evaluator! This document provides guidelines and instructions for contributing.

## Table of Contents

- [Code of Conduct](#code-of-conduct)
- [Development Environment Setup](#development-environment-setup)
- [Building the Project](#building-the-project)
- [Testing](#testing)
- [Code Style Guidelines](#code-style-guidelines)
- [Commit Message Guidelines](#commit-message-guidelines)
- [Pull Request Process](#pull-request-process)
- [Reporting Issues](#reporting-issues)

## Code of Conduct

This project adheres to the [OpenFeature Code of Conduct](https://github.com/open-feature/.github/blob/main/CODE_OF_CONDUCT.md). By participating, you are expected to uphold this code.

## Development Environment Setup

### Prerequisites

1. **Rust** via [rustup](https://rustup.rs). `rust-toolchain.toml` pins the toolchain, the
   `wasm32-unknown-unknown` target, clippy and rustfmt; rustup installs them on first use.
2. **For the wrappers** (only the ones you work on): JDK 11+ (Java), Go, .NET 8 SDK, Node.js
   22.12+ (JS), [uv](https://docs.astral.sh/uv/) (Python).

### Clone and Setup

```bash
git clone --recurse-submodules https://github.com/open-feature/flagd-evaluator.git
cd flagd-evaluator
cargo build
```

The `testbed` submodule ([flagd-testbed](https://github.com/open-feature/flagd-testbed)) is
required by the Gherkin and golden-result tests.

The flag JSON schemas in `schemas/` are vendored from
[flagd-schemas](https://github.com/open-feature/flagd-schemas). See
[schemas/README.md](schemas/README.md) for the upstream commit, local changes and how to update them.

## Building the Project

### Development Build

```bash
cargo build
```

### Release Build (Native)

```bash
cargo build --release
```

### Task runner

A root [`justfile`](justfile) is the one entry point for every language. Install [just](https://github.com/casey/just)
(`cargo install just --locked`) and run `just` to list the recipes: `build`, `build-wasm`, `check-wasm`,
`test-rust`, `test-go`, `test-js`, `test-dotnet`, `test-java` (both Java artifacts; `test-java-redline`,
`test-java-bytecode` for one), `test-python`, `test-python-wasm` (`test` runs all of them), `lint`, `fmt` and `fmt-check`. The recipes run the same commands as CI; CI calls the tools directly. The
Makefiles in `go/`, `js/` and `dotnet/` remain as per-language shortcuts. `just fmt-check` includes
`dotnet format whitespace`, so it needs the .NET SDK, and the test recipes need the `testbed` submodule and each
language's toolchain.

### WASM Build

```bash
just build-wasm        # or ./scripts/build-wasm.sh, then the two copies below by hand
```

The script runs `cargo build --target wasm32-unknown-unknown --release --lib`
and remaps `$CARGO_HOME` and the checkout path out of the binary, so the same commit builds a
byte-identical WASM on every machine. The outputs are
`target/wasm32-unknown-unknown/release/flagd_evaluator.wasm` and `flagd_validator.wasm` beside it.

After changing Rust code, a dependency, the build flags or the toolchain in `rust-toolchain.toml`,
copy both modules to the committed `flagd_evaluator.wasm`, `flagd_validator.wasm` and their `go/`
copies in the same PR (`just build-wasm` builds and copies). The
`wasm-staleness` job of the CI workflow fails when any of them differs from its own build; check
locally with `just check-wasm` (or `./scripts/check-wasm-staleness.sh`).

## Testing

### Run All Tests

```bash
cargo test
```

### Run Tests with Output

```bash
cargo test -- --nocapture
```

### Run Specific Test

```bash
cargo test test_name
```

### Run Integration Tests Only

```bash
cargo test --test integration_tests
```

### Golden Results

`tests/fixtures/evaluation-golden.jsonl` holds the core's results for the shared fixtures; every
wrapper compares its results with it (see [ARCHITECTURE.md](ARCHITECTURE.md#golden-results-per-wrapper)).
After a change to evaluation results, or a testbed bump, regenerate it:

```bash
UPDATE_GOLDEN=1 cargo test --test golden_results_tests
```

### Wrapper Tests

```bash
cd java && ./mvnw verify                               # both artifacts (redline, bytecode); builds the WASM itself
cd java && ./mvnw verify -pl bytecode -am               # one artifact
cd go && make test
cd dotnet && make wasm test
cd js && npm ci && make test
cd python && uv sync --group dev && maturin develop && pytest tests/ -v --ignore=tests/test_wasm_evaluator.py
```

The Java build has two modules, `java/redline` and `java/bytecode` (the two artifacts), that
compile the same shared sources in `java/src`, each with its own `WasmRuntime`. Put Java changes in
`java/src` unless they are backend specific. An IDE assigns a shared source folder to one of the
modules only; that is enough to edit and run the tests of that artifact.

See each wrapper's README for details.

### Test Coverage

We aim for >80% test coverage. Consider adding tests for:
- New functionality
- Edge cases
- Error conditions
- All public APIs

## Code Style Guidelines

### Formatting

All code must be formatted with `cargo fmt`:

```bash
cargo fmt --all
```

Check formatting without modifying files:

```bash
cargo fmt --all -- --check
```

### Linting

All code must pass `cargo clippy` with no warnings (CI runs it on the whole workspace):

```bash
cargo clippy --workspace --all-targets -- -D warnings
```

### Dependencies and other formatters

CI also checks dependency licenses, bans and sources (`cargo deny check bans licenses sources`, configured in
`deny.toml`), security advisories (`cargo deny check advisories`, a separate workflow that is not part of the
required check), `gofmt` for Go and `dotnet format whitespace dotnet/dotnet.sln --verify-no-changes`
for .NET. JavaScript, Java and Python have no
configured formatter.

### Documentation

- All public APIs must have documentation comments
- Use `///` for item documentation
- Use `//!` for module-level documentation
- Include examples where helpful

```rust
/// Returns the message of the last binary result on this instance.
///
/// # Returns
/// A packed u64 (pointer in the upper 32 bits, length in the lower 32 bits) of
/// the UTF-8 text, in a module-owned buffer the caller must not free.
#[no_mangle]
pub extern "C" fn binary_result_message() -> u64 {
    // implementation
}
```

### Safety Comments

All `unsafe` blocks must have a safety comment explaining why the code is safe:

```rust
// SAFETY: The pointer is guaranteed to be valid for `len` bytes
// by the caller, and the memory region does not overlap with any
// other mutable references.
unsafe {
    std::ptr::copy_nonoverlapping(src, dst, len);
}
```

### General Guidelines

- Use descriptive variable and function names
- Keep functions focused and small
- Prefer explicit error handling over panics
- Avoid unwrap() in production code - use proper error handling
- Add comments for complex logic

## Commit Message Guidelines

We follow [Conventional Commits](https://www.conventionalcommits.org/) for commit messages. This enables automated changelog generation and semantic versioning via [Release Please](https://github.com/googleapis/release-please).

### Commit Message Format

```
<type>(<scope>): <description>

[optional body]

[optional footer]
```

### Types

**Types that trigger releases:**
- `feat:` - New feature (minor version bump)
- `fix:` - Bug fix (patch version bump)
- `feat!:` or `BREAKING CHANGE:` - Breaking change (major version bump)
- `perf:` - Performance improvement (patch version bump)

**Types that don't trigger releases (changelog only):**
- `docs:` - Documentation changes
- `chore:` - Maintenance tasks
- `test:` - Test updates
- `ci:` - CI/CD changes
- `refactor:` - Code refactoring
- `style:` - Code style/formatting
- `build:` - Build system changes

### Examples

```bash
# Patch release (0.1.0 -> 0.1.1)
git commit -m "fix(operators): correct fractional operator bucket distribution"

# Minor release (0.1.0 -> 0.2.0)
git commit -m "feat(operators): add sem_ver operator for semantic versioning"

# Major release (0.1.0 -> 1.0.0)
git commit -m "feat(api)!: redesign evaluation API with breaking changes

BREAKING CHANGE: evaluate() now returns Result<Value> instead of Value"

# With scope and body
git commit -m "feat(wasm): add memory optimization for large rules

Implements chunked memory allocation for evaluating rules that
exceed the default memory limit."

# Documentation (no release)
git commit -m "docs: update API examples in README"
```

## Pull Request Process

### Before Submitting

1. **Create an issue first** (for significant changes; agents always do, see CLAUDE.md)
   - Describe the problem or feature
   - Discuss the approach

2. **Fork and branch**
   ```bash
   git checkout -b feat/my-feature
   ```

3. **Make your changes**
   - Follow code style guidelines
   - Add tests for new functionality
   - Update documentation if needed

4. **Verify your changes**
   ```bash
   cargo fmt --all
   cargo clippy --workspace --all-targets -- -D warnings
   cargo test
   ./scripts/build-wasm.sh
   ```

5. **Commit with meaningful messages** (see [Commit Message Guidelines](#commit-message-guidelines))
   ```
   feat: add support for custom operator X
   
   - Implemented operator parsing
   - Added unit tests
   - Updated documentation
   ```

### Submitting

1. Push to your fork:
   ```bash
   git push origin feat/my-feature
   ```

2. Create a Pull Request against `main`. Stacked PRs (a base branch other than `main`) are supported and get the full CI, including the wheel matrix.

3. **Important: Format your PR title using Conventional Commits**
   
   We use **squash and merge** for all PRs, which means your PR title becomes the commit message in the main branch. This is used by Release Please for automated changelog generation and semantic versioning.
   
   **PR Title Format:**
   ```
   <type>(<optional-scope>): <description>
   ```
   
   **Examples:**
   - `feat(operators): add string comparison operator`
   - `fix(wasm): correct memory allocation issue`
   - `docs: update API examples`
   - `chore(deps): bump dependencies`
   
   **For breaking changes:**
   - `feat(api)!: redesign evaluation API` (use `!` after type/scope)
   - Or include `BREAKING CHANGE:` in the PR description
   
   Your PR title will be automatically validated to ensure it follows this format.

4. Fill out the PR template with:
   - Description of changes
   - Related issues
   - Testing performed
   - Breaking changes (if any)

### Review Process

- All PRs require at least one approval
- CI must pass (tests, clippy, fmt)
- Address review feedback promptly
- Keep PRs focused and reasonably sized

### Merge Queue

`main` merges through GitHub's merge queue (squash). Once a PR is approved and its checks are green, click **Merge when ready** to add it to the queue. The queue builds a temporary `gh-readonly-queue/...` branch (`main` plus the queued PRs) and merges only if the required checks pass on it, so there is no need to update your branch after other merges.

| Check | On the PR | On the merge queue |
|-------|-----------|--------------------|
| `CI` (all jobs in `ci.yml`) | runs | runs again on the merge-group branch |
| `DCO` (`dco.yml`) | checks every commit | passes without checking |
| `Validate PR title`, Python wheels | run | not run (not required checks) |

**Every commit still needs a sign-off.** Commit with `git commit -s`. The `DCO` job fails when a commit in the PR has no `Signed-off-by:` line whose email is the commit's author or committer email; merge commits and bot commits (for example Dependabot) are skipped. To fix a PR, run `git rebase --signoff main` (or `git commit -s --amend` for the last commit) and force-push. You can run the same check locally with `scripts/check-signoff.sh <base> <head>`. The squash commit keeps the trailers only while the repository's squash message setting is "Default to pull request title and commit details".

## Reporting Issues

### Bug Reports

Include:
- Description of the bug
- Steps to reproduce
- Expected behavior
- Actual behavior
- Environment details (Rust version, OS, etc.)
- Minimal reproduction code if possible

### Feature Requests

Include:
- Description of the feature
- Use case / motivation
- Proposed solution (if any)
- Alternatives considered

## Questions?

Feel free to open an issue for questions or reach out to the maintainers.

Thank you for contributing!

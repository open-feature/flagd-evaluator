.PHONY: build wasm test bench bench-unified fmt lint clean

# Build the WASM binary from the Rust source
wasm:
	cd .. && cargo build --target wasm32-unknown-unknown --no-default-features --release --lib
	cp ../target/wasm32-unknown-unknown/release/flagd_evaluator.wasm .

# Run tests
test:
	go test -v -count=1 ./...

# Run benchmarks
bench:
	go test -bench=. -benchmem -count=3 ./...

# Run the unified cross-language comparison benchmark vs published flagd/core
# (separate module in ../benchmarks/go; writes ../benchmarks/results/go-current.json)
bench-unified:
	../benchmarks/run-go.sh

# Format code
fmt:
	go fmt ./...

# Lint code
lint:
	go vet ./...

# Clean build artifacts
clean:
	go clean -testcache

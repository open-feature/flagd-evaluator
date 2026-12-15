.PHONY: wasm test test-long bench bench-unified fmt lint clean

# Build both WASM modules from the Rust source (one build) and copy them here and to the root
wasm:
	../scripts/build-wasm.sh
	for m in flagd_evaluator.wasm flagd_validator.wasm; do \
		cp ../target/wasm32-unknown-unknown/release/$$m . && \
		cp ../target/wasm32-unknown-unknown/release/$$m ../$$m || exit 1; \
	done

# Run tests (-short skips the latency tests, as CI does)
test:
	go test -short -v -count=1 ./...

# Run all tests including the long latency tests (roughly nine minutes of sleeps, not measured)
test-long:
	go test -v -count=1 -timeout 30m ./...

# Run benchmarks
bench:
	go test -run '^$$' -bench=. -benchmem -count=3 ./...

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

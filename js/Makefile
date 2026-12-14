WASM_SRC = ..
WASM_TARGET = flagd_evaluator.wasm
VALIDATOR_TARGET = flagd_validator.wasm

.PHONY: wasm build test bench clean

wasm:
	$(WASM_SRC)/scripts/build-wasm.sh
	cp $(WASM_SRC)/target/wasm32-unknown-unknown/release/flagd_evaluator.wasm $(WASM_TARGET)
	cp $(WASM_SRC)/target/wasm32-unknown-unknown/release/flagd_validator.wasm $(VALIDATOR_TARGET)

build: wasm
	npx tsc --noEmit

test: wasm
	npx vitest run

bench: wasm
	node --expose-gc --import tsx benchmarks/unified.bench.ts

clean:
	rm -rf node_modules $(WASM_TARGET) $(VALIDATOR_TARGET)

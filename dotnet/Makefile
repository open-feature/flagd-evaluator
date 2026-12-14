WASM_SRC := ../target/wasm32-unknown-unknown/release/flagd_evaluator.wasm
WASM_DST := src/FlagdEvaluator/flagd_evaluator.wasm
VALIDATOR_SRC := ../target/wasm32-unknown-unknown/release/flagd_validator.wasm
VALIDATOR_DST := src/FlagdEvaluator/flagd_validator.wasm

.PHONY: wasm build test bench clean

# Force a rebuild of the WASM modules (the evaluator and the schema validator, #348).
wasm:
	../scripts/build-wasm.sh
	cp $(WASM_SRC) $(WASM_DST)
	cp $(VALIDATOR_SRC) $(VALIDATOR_DST)

# build/test/bench only need the (gitignored) modules to exist; run `make wasm` after Rust changes.
$(WASM_DST) $(VALIDATOR_DST):
	$(MAKE) wasm

build: | $(WASM_DST) $(VALIDATOR_DST)
	dotnet build dotnet.sln -c Release

test: | $(WASM_DST) $(VALIDATOR_DST)
	dotnet test dotnet.sln -c Release --logger "console;verbosity=detailed"

bench: | $(WASM_DST) $(VALIDATOR_DST)
	dotnet run --project benchmarks/FlagdEvaluator.Benchmarks/FlagdEvaluator.Benchmarks.csproj -c Release

clean:
	dotnet clean dotnet.sln
	rm -rf src/FlagdEvaluator/bin src/FlagdEvaluator/obj
	rm -rf tests/FlagdEvaluator.Tests/bin tests/FlagdEvaluator.Tests/obj
	rm -rf benchmarks/FlagdEvaluator.Benchmarks/bin benchmarks/FlagdEvaluator.Benchmarks/obj

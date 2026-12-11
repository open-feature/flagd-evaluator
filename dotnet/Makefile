WASM_SRC := ../target/wasm32-unknown-unknown/release/flagd_evaluator.wasm
WASM_DST := src/FlagdEvaluator/flagd_evaluator.wasm

.PHONY: wasm build test bench clean

# Force a rebuild of the WASM module.
wasm:
	../scripts/build-wasm.sh
	cp $(WASM_SRC) $(WASM_DST)

# build/test/bench only need the (gitignored) module to exist; run `make wasm` after Rust changes.
$(WASM_DST):
	$(MAKE) wasm

build: | $(WASM_DST)
	dotnet build dotnet.sln -c Release

test: | $(WASM_DST)
	dotnet test dotnet.sln -c Release --logger "console;verbosity=detailed"

bench: | $(WASM_DST)
	dotnet run --project benchmarks/FlagdEvaluator.Benchmarks/FlagdEvaluator.Benchmarks.csproj -c Release

clean:
	dotnet clean dotnet.sln
	rm -rf src/FlagdEvaluator/bin src/FlagdEvaluator/obj
	rm -rf tests/FlagdEvaluator.Tests/bin tests/FlagdEvaluator.Tests/obj
	rm -rf benchmarks/FlagdEvaluator.Benchmarks/bin benchmarks/FlagdEvaluator.Benchmarks/obj

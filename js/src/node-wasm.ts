import { readFileSync } from "node:fs";

/** Compile the WASM module at `wasmPath` (Node only: the edge entry never imports this). */
export async function compileWasm(wasmPath: string): Promise<WebAssembly.Module> {
  return WebAssembly.compile(readFileSync(wasmPath));
}

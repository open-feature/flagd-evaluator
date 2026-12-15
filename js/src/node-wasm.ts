import { readFileSync } from "node:fs";

/** Compile the WASM module at `wasmPath` (Node only: the edge entry never imports this). */
export async function compileWasm(wasmPath: string): Promise<WebAssembly.Module> {
  return WebAssembly.compile(readFileSync(wasmPath));
}

/** The bytes of the WASM module at `wasmPath`. */
export function readWasm(wasmPath: string): Uint8Array {
  return readFileSync(wasmPath);
}

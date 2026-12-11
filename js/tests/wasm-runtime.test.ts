import { describe, it, expect } from "vitest";
import { resolve, dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { compileWasm } from "../src/wasm-runtime.js";

const __dirname = dirname(fileURLToPath(import.meta.url));
const WASM_PATH = resolve(__dirname, "../flagd_evaluator.wasm");

describe("WASM module", () => {
  // instantiate() passes an empty import object, so the module must not import anything.
  it("imports nothing", async () => {
    const module = await compileWasm(WASM_PATH);
    expect(WebAssembly.Module.imports(module)).toEqual([]);
  });
});

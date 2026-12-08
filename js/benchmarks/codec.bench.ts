// Encode/decode alternatives on the real U2 strings (local, not for commit).
import { time, consume } from "./harness.js";

const mem = new WebAssembly.Memory({ initial: 300 });
const ctxJson = '{"role":"admin","tier":"premium","targetingKey":"user-123","$flagd":{"flagKey":"targeted-access","timestamp":1796727799}}';
const res = '{"value":true,"variant":"granted","reason":"TARGETING_MATCH"}';
const enc = new TextEncoder();
const dec = new TextDecoder();
const P = 1 << 20;
const R = 2 << 20;
const rb = enc.encode(res);
new Uint8Array(mem.buffer).set(rb, R);
const L = rb.byteLength;
let u8 = new Uint8Array(mem.buffer);
const view = () => (u8.buffer === mem.buffer ? u8 : (u8 = new Uint8Array(mem.buffer)));

const t: Record<string, number> = {};
t["enc: encode + new U8(buffer).set"] = time("", () => { const b = enc.encode(ctxJson); new Uint8Array(mem.buffer).set(b, P); consume(b); });
t["enc: encode only"] = time("", () => consume(enc.encode(ctxJson)));
t["enc: new Uint8Array(mem.buffer)"] = time("", () => consume(new Uint8Array(mem.buffer)));
t["enc: mem.buffer access"] = time("", () => consume(mem.buffer));
t["enc: encodeInto subarray view (fresh)"] = time("", () => consume(enc.encodeInto(ctxJson, new Uint8Array(mem.buffer, P, 1 << 20)).written));
t["enc: encodeInto cached view.subarray"] = time("", () => consume(enc.encodeInto(ctxJson, view().subarray(P, P + (1 << 20))).written));
const sub = new Uint8Array(mem.buffer, P, 1 << 20);
t["enc: encodeInto cached subview"] = time("", () => consume(enc.encodeInto(ctxJson, sub).written));
t["enc: Buffer.write (utf8)"] = (() => { const B = Buffer.from(mem.buffer); return time("", () => consume(B.write(ctxJson, P, "utf8"))); })();

t["dec: slice + TextDecoder"] = time("", () => consume(dec.decode(new Uint8Array(mem.buffer, R, L).slice())));
t["dec: TextDecoder on view (no slice)"] = time("", () => consume(dec.decode(new Uint8Array(mem.buffer, R, L))));
t["dec: Buffer.from(buf).toString utf8 (fresh)"] = time("", () => consume(Buffer.from(mem.buffer, R, L).toString("utf8")));
t["dec: cached Buffer utf8Slice"] = (() => { const B = Buffer.from(mem.buffer) as any; return time("", () => consume(B.utf8Slice(R, R + L))); })();
t["dec: cached Buffer latin1Slice"] = (() => { const B = Buffer.from(mem.buffer) as any; return time("", () => consume(B.latin1Slice(R, R + L))); })();
t["dec: fromCharCode.apply(subarray)"] = time("", () => consume(String.fromCharCode.apply(null, view().subarray(R, R + L) as unknown as number[])));
t["JSON.parse(result)"] = time("", () => consume(JSON.parse(res)));
console.table(Object.fromEntries(Object.entries(t).map(([k, v]) => [k, Math.round(v)])));

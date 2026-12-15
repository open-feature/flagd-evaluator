package evaluator

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
)

// The snapshot (image) is an instance's linear memory only. That is all its
// state between calls if the module's only mutable global is the stack
// pointer and that global is at its initial value whenever no call runs.
// This test checks both on the embedded module: it lists the globals, then
// exports the mutable one from a rewritten copy of the module and reads it
// after every kind of call the evaluator makes.
func TestSnapshotGlobals(t *testing.T) {
	t.Run("evaluator", func(t *testing.T) {
		snapshotGlobals(t, wasmBytes, func(call func(string, ...uint64) uint64, write func([]byte) (uint64, uint64)) {
			cfg, cfgLen := write([]byte(flagConfig("A")))
			packed := call("load_flags", cfg, cfgLen)
			call("dealloc", cfg, cfgLen)
			call("dealloc", packed>>32, packed&0xffffffff)
			c, cLen := write([]byte(`{"tier":"premium"}`))
			call("evaluate_by_index_bin", 0, c, cLen, 0)
			call("evaluate_by_index_bin", 99, c, cLen, 0) // error result
			call("binary_result_message")
			p, pLen := write([]byte(flagConfig("B")))
			packed = call("prepare_flags", p, pLen)
			call("dealloc", packed>>32, packed&0xffffffff)
			call("eval_cached_bin", 1, c, cLen, 0)
			call("clear_cache")
		})
	})
	// The validator module's image (#348) is a snapshot too.
	t.Run("validator", func(t *testing.T) {
		snapshotGlobals(t, validatorBytes, func(call func(string, ...uint64) uint64, write func([]byte) (uint64, uint64)) {
			for _, config := range []string{`{"flags":{}}`, flagConfig("A"), brokenFlagConfig} {
				cfg, cfgLen := write([]byte(config))
				packed := call("validate_flags", cfg, cfgLen)
				call("dealloc", packed>>32, packed&0xffffffff)
				packed = call("validate_flags_since", cfg, cfgLen, 0, 0)
				call("dealloc", packed>>32, packed&0xffffffff)
				call("dealloc", cfg, cfgLen)
			}
		})
	})
}

// snapshotGlobals checks module bin's globals, then runs calls on an
// instance and checks the stack pointer after each.
func snapshotGlobals(t *testing.T, bin []byte, calls func(call func(string, ...uint64) uint64, write func([]byte) (uint64, uint64))) {
	globals := parseGlobals(t, bin)
	var mutable []int
	for i, g := range globals {
		if g.mutable {
			mutable = append(mutable, i)
		}
	}
	if len(mutable) != 1 || globals[mutable[0]].valType != api.ValueTypeI32 {
		t.Fatalf("mutable globals %v (of %d): the snapshot assumes exactly one, the i32 stack pointer", mutable, len(globals))
	}
	sp := mutable[0]
	initial := uint32(globals[sp].init)

	ctx := context.Background()
	r := wazero.NewRuntime(ctx)
	defer r.Close(ctx)
	mod, err := r.Instantiate(ctx, exportGlobal(t, bin, "__test_sp", sp))
	if err != nil {
		t.Fatal(err)
	}
	g := mod.ExportedGlobal("__test_sp")
	check := func(step string) {
		t.Helper()
		if v := uint32(g.Get()); v != initial {
			t.Fatalf("after %s: stack pointer %#x, want its initial %#x", step, v, initial)
		}
	}
	check("instantiation")

	call := func(name string, params ...uint64) uint64 {
		t.Helper()
		res, err := mod.ExportedFunction(name).Call(ctx, params...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		check(name)
		if len(res) == 0 {
			return 0
		}
		return res[0]
	}
	write := func(b []byte) (uint64, uint64) {
		ptr := call("alloc", uint64(len(b)))
		mod.Memory().Write(uint32(ptr), b)
		return ptr, uint64(len(b))
	}

	calls(call, write)
}

type wasmGlobal struct {
	valType api.ValueType
	mutable bool
	init    int64
}

// wasmSections splits a module into its sections (id, payload).
func wasmSections(t *testing.T, b []byte) (ids []byte, payloads [][]byte) {
	t.Helper()
	i := 8
	for i < len(b) {
		id := b[i]
		n, k := binary.Uvarint(b[i+1:])
		if k <= 0 {
			t.Fatal("bad section size")
		}
		start := i + 1 + k
		ids = append(ids, id)
		payloads = append(payloads, b[start:start+int(n)])
		i = start + int(n)
	}
	return ids, payloads
}

// parseGlobals reads the global section (constant initializers only).
func parseGlobals(t *testing.T, b []byte) []wasmGlobal {
	t.Helper()
	ids, payloads := wasmSections(t, b)
	for s, id := range ids {
		if id != 6 {
			continue
		}
		p := payloads[s]
		n, k := binary.Uvarint(p)
		p = p[k:]
		out := make([]wasmGlobal, 0, n)
		for ; n > 0; n-- {
			g := wasmGlobal{valType: p[0], mutable: p[1] == 1}
			op := p[2]
			if op != 0x41 && op != 0x42 { // i32.const, i64.const
				t.Fatalf("global initializer opcode %#x", op)
			}
			v, k := sleb128(p[3:])
			g.init = v
			p = p[3+k:]
			if p[0] != 0x0b {
				t.Fatal("global initializer is not a single constant")
			}
			p = p[1:]
			out = append(out, g)
		}
		return out
	}
	return nil
}

func sleb128(b []byte) (int64, int) {
	var v int64
	var shift uint
	for i, c := range b {
		v |= int64(c&0x7f) << shift
		shift += 7
		if c&0x80 == 0 {
			if shift < 64 && c&0x40 != 0 {
				v |= -1 << shift
			}
			return v, i + 1
		}
	}
	return 0, 0
}

// exportGlobal returns a copy of the module that also exports global idx.
func exportGlobal(t *testing.T, b []byte, name string, idx int) []byte {
	t.Helper()
	ids, payloads := wasmSections(t, b)
	var out bytes.Buffer
	out.Write(b[:8])
	for s, id := range ids {
		p := payloads[s]
		if id == 7 {
			n, k := binary.Uvarint(p)
			np := binary.AppendUvarint(nil, n+1)
			np = append(np, p[k:]...)
			np = binary.AppendUvarint(np, uint64(len(name)))
			np = append(np, name...)
			np = append(np, 0x03) // global
			np = binary.AppendUvarint(np, uint64(idx))
			p = np
		}
		out.WriteByte(id)
		out.Write(binary.AppendUvarint(nil, uint64(len(p))))
		out.Write(p)
	}
	return out.Bytes()
}

package evaluator

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/tetratelabs/wazero/api"
)

// The two modules (#348): the evaluator module loads and evaluates; the
// validator module checks a configuration against the flagd schema
// (ValidationStrict after each load, before it serves; ValidationPermissive in the
// background) and is never compiled in ValidationOff.
//
//go:embed flagd_evaluator.wasm
var wasmBytes []byte

//go:embed flagd_validator.wasm
var validatorBytes []byte

const (
	maxContextSize = 1024 * 1024       // 1MB
	maxConfigSize  = 100 * 1024 * 1024 // 100MB
	// contextBufSize is the context buffer an instance starts with. It
	// grows on demand up to maxContextSize, and only on the instance that
	// needs it: a buffer of maxContextSize took 16 of an idle instance's
	// ~44 memory pages (#277).
	contextBufSize = 16 << 10
)

// unpackPtrLen unpacks a u64 return value into pointer (upper 32) and length (lower 32).
func unpackPtrLen(packed uint64) (ptr, length uint32) {
	ptr = uint32(packed >> 32)
	length = uint32(packed & 0xFFFFFFFF)
	return
}

// writeToWasm allocates WASM memory and writes data to it. Returns pointer and length.
// The caller must dealloc the returned pointer.
func writeToWasm(ctx context.Context, mod api.Module, allocFn api.Function, data []byte) (uint32, uint32, error) {
	dataLen := uint32(len(data))
	results, err := allocFn.Call(ctx, uint64(dataLen))
	if err != nil {
		return 0, 0, fmt.Errorf("alloc failed: %w", err)
	}
	ptr := uint32(results[0])

	if !mod.Memory().Write(ptr, data) {
		return 0, 0, fmt.Errorf("memory write failed at ptr=%d len=%d", ptr, dataLen)
	}
	return ptr, dataLen, nil
}

// readFromWasm reads bytes from WASM linear memory.
// Returns a copy since wazero's Memory.Read returns a view that may be
// invalidated by subsequent WASM calls (e.g., dealloc).
func readFromWasm(mod api.Module, ptr, length uint32) ([]byte, error) {
	view, ok := mod.Memory().Read(ptr, length)
	if !ok {
		return nil, fmt.Errorf("memory read failed at ptr=%d len=%d", ptr, length)
	}
	data := make([]byte, length)
	copy(data, view)
	return data, nil
}

// writeToPreallocBuffer writes data to a pre-allocated buffer with bounds checking.
func writeToPreallocBuffer(mod api.Module, bufPtr, bufSize uint32, data []byte) error {
	if uint32(len(data)) > bufSize {
		return fmt.Errorf("data size %d exceeds buffer size %d", len(data), bufSize)
	}
	if !mod.Memory().Write(bufPtr, data) {
		return fmt.Errorf("memory write failed at ptr=%d len=%d", bufPtr, len(data))
	}
	return nil
}

// callStackSize covers the largest param/result count of the exports called
// through wasmInstance.call (eval_compile_bin: 6 params).
const callStackSize = 8

// call invokes fn with the instance's reusable stack and returns the first
// result (0 for functions without results). A failed call (a trap) marks the
// instance trapped: its memory may be mid-operation, so the pool retires it. Unlike api.Function.Call it does
// not allocate. The instance must be exclusively held by the caller.
func (inst *wasmInstance) call(ctx context.Context, fn api.Function, params ...uint64) (uint64, error) {
	inst.calls++
	stack := inst.stack[:]
	copy(stack, params)
	if err := fn.CallWithStack(ctx, stack); err != nil {
		inst.trapped = true
		return 0, err
	}
	return stack[0], nil
}

// writeContext copies the serialized context into the instance's
// pre-allocated context buffer. It returns (0, 0) for an empty context and an
// error, without writing anything, when the context exceeds the buffer.
func (inst *wasmInstance) writeContext(ctx context.Context, contextBytes []byte) (ptr, length uint32, err error) {
	if len(contextBytes) == 0 {
		return 0, 0, nil
	}
	if len(contextBytes) > int(inst.contextBufSize) && len(contextBytes) <= maxContextSize {
		if err := inst.growContextBuffer(ctx, len(contextBytes)); err != nil {
			return 0, 0, err
		}
	}
	if err := writeToPreallocBuffer(inst.module, inst.contextBufPtr, inst.contextBufSize, contextBytes); err != nil {
		return 0, 0, fmt.Errorf("evaluation context too large: %w", err)
	}
	return inst.contextBufPtr, uint32(len(contextBytes)), nil
}

// growContextBuffer replaces the instance's context buffer with one of at
// least n bytes (doubling, at most maxContextSize). The instance keeps it:
// its memory would not shrink after a temporary buffer either.
func (inst *wasmInstance) growContextBuffer(ctx context.Context, n int) error {
	size := uint32(min(max(n, 2*int(inst.contextBufSize)), maxContextSize))
	ptr, err := inst.call(ctx, inst.allocFn, uint64(size))
	if err != nil {
		return fmt.Errorf("failed to grow the context buffer: %w", err)
	}
	if ptr == 0 {
		return fmt.Errorf("failed to grow the context buffer to %d bytes", size)
	}
	if _, err := inst.call(ctx, inst.deallocFn, uint64(inst.contextBufPtr), uint64(inst.contextBufSize)); err != nil {
		return fmt.Errorf("failed to free the context buffer: %w", err)
	}
	inst.contextBufPtr, inst.contextBufSize = uint32(ptr), size
	return nil
}

// maxRetainedScratch caps the context scratch buffer an instance keeps between
// calls, so one huge context does not pin memory for the instance's lifetime.
const maxRetainedScratch = 64 * 1024

// keepScratch retains b (which may have been grown by append) as the
// instance's context scratch buffer for the next call.
func (inst *wasmInstance) keepScratch(b []byte) {
	if cap(b) <= maxRetainedScratch {
		inst.ctxScratch = b[:0]
	} else {
		inst.ctxScratch = nil
	}
}

// write allocates instance memory and writes data to it, like writeToWasm.
// A failure marks the instance trapped.
func (inst *wasmInstance) write(ctx context.Context, data []byte) (uint32, uint32, error) {
	ptr, n, err := writeToWasm(ctx, inst.module, inst.allocFn, data)
	if err != nil {
		inst.trapped = true
	}
	return ptr, n, err
}

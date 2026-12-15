package evaluator

import (
	"context"
	"sync/atomic"

	"github.com/tetratelabs/wazero/experimental"
)

// Loader memory (#345). wazero backs a module's linear memory with one Go
// []byte and grows it with append: each memory.grow past the capacity
// reallocates and copies the whole memory, growing the capacity by a
// quarter. The module's allocator grows the memory a few pages at a time,
// so a load that ends at 100 MiB of memory allocated about 600 MiB on the
// Go heap, nearly all of it garbage the moment the load returned.
//
// A loader is instead given a loaderMemory, reserved at once for the
// memory its load is expected to reach (loadEstimate). The memory then
// grows within the reservation without a copy. Growing the memory from
// the host before the load would not help: the module's allocator only
// uses pages it grew itself, so the reservation is in the buffer's
// capacity, not in its pages.

// loaderMemory is a linear memory reserved up front: Reallocate within the
// reservation only reslices the buffer. Past it, the buffer grows by half
// (not by a quarter, as append does), so an estimate that falls short
// costs a few copies, not dozens.
type loaderMemory struct {
	buf     []byte
	reserve uint64 // bytes reserved by Allocate
	max     uint64
	regrows *atomic.Uint64 // counts growths past the capacity (nil: none)
}

// Reallocate implements experimental.LinearMemory.
func (m *loaderMemory) Reallocate(size uint64) []byte {
	if size > m.max {
		return nil
	}
	if m.buf == nil {
		m.buf = make([]byte, 0, min(max(m.reserve, size), m.max))
	}
	if c := uint64(cap(m.buf)); size > c {
		grown := make([]byte, len(m.buf), min(max(size, c+c/2), m.max))
		copy(grown, m.buf)
		m.buf = grown
		if m.regrows != nil {
			m.regrows.Add(1)
		}
	}
	// Bytes past the old length were never handed out: make zeroed them,
	// and the memory never shrinks.
	m.buf = m.buf[:size]
	return m.buf
}

// Free implements experimental.LinearMemory: wazero calls it when the
// module closes.
func (m *loaderMemory) Free() { m.buf = nil }

// withLoaderMemory returns ctx with a memory allocator that reserves
// reserve bytes for the instance instantiated with it and counts its
// growths past the reservation in regrows (ctx itself when reserve is 0:
// wazero's own growth).
func withLoaderMemory(ctx context.Context, reserve uint64, regrows *atomic.Uint64) context.Context {
	if reserve == 0 {
		return ctx
	}
	return experimental.WithMemoryAllocator(ctx, experimental.MemoryAllocatorFunc(func(_, maxBytes uint64) experimental.LinearMemory {
		return &loaderMemory{reserve: reserve, max: maxBytes, regrows: regrows}
	}))
}

// minEstimatedConfig is the smallest configuration a loader's memory is
// reserved for, an estimate is recorded from, and a load releases its
// garbage after: below it, the load's growth garbage is a few MiB, and its
// memory is mostly the fixed part of a load, which scaling by length would
// count as cost per byte.
const minEstimatedConfig = 1 << 20

// reserveLoaderMemory turns the reservation on (tests turn it off).
var reserveLoaderMemory = true

// loadEstimate is what a load needed, for reserving the next one's memory.
type loadEstimate struct {
	configLen int    // configuration bytes
	pages     uint32 // the loader's memory after the load, in pages
}

// record sets l to a load of configLen bytes that left pages of memory,
// when configLen is at least minEstimatedConfig; it keeps l otherwise.
func (l *loadEstimate) record(configLen int, pages uint32) {
	if configLen >= minEstimatedConfig {
		*l = loadEstimate{configLen: configLen, pages: pages}
	}
}

// loaderReserve is the memory, in bytes, to reserve for a loader spawned
// from base that loads configLen bytes: base, plus what last needed above
// base per configuration byte times configLen, plus a sixteenth; without
// last, defaultBytesPerConfigByte per byte. The measured ratio is clamped
// to half to twice the default, so the reservation never exceeds base and
// 2.125 times the default per byte, whatever an odd last load measured.
// 0 below minEstimatedConfig.
func loaderReserve(last loadEstimate, base *image, configLen int, defaultBytesPerConfigByte float64) uint64 {
	if configLen < minEstimatedConfig || !reserveLoaderMemory {
		return 0
	}
	var basePages uint32
	if base != nil {
		basePages = base.pages
	}
	perByte := defaultBytesPerConfigByte
	if last.configLen > 0 && last.pages > basePages {
		perByte = float64(last.pages-basePages) * wasmPageSize / float64(last.configLen)
		perByte = min(max(perByte, defaultBytesPerConfigByte/2), 2*defaultBytesPerConfigByte)
		perByte += perByte / 16
	}
	return uint64(basePages)*wasmPageSize + uint64(perByte*float64(configLen))
}

// The memory a loader needs per configuration byte, above the loader (or,
// validating, the validator) image, when no earlier load of the evaluator
// measured it (#336's 64 flags of 4096-branch chains: load 2.6, prepare
// 7.4, validate 1.3;
// 20,000 small flags: load 4.5, prepare 11). A stateful loader becomes a
// pool instance, capacity included, so its reservation errs short and
// growth covers the rest; a compile-cache loader is retired after the
// prepare, so its reservation may err a little long.
const (
	loadBytesPerConfigByte     = 3.0 // load_flags (stateful mode)
	prepareBytesPerConfigByte  = 8.0 // prepare_flags (compile-cache mode)
	validateBytesPerConfigByte = 1.2 // validate_flags (the validator module, #348)
)

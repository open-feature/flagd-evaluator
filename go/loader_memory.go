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
//
// A compile-cache prepare that sends reuse tokens is whole or incremental
// as the module decides (#360): incremental when the flag-set metadata and
// $evaluators are unchanged and a flag is, whole otherwise. Its loader's
// reservation is lazy: taken only once the memory grows past what the last
// incremental prepare needed, scaled to this configuration (lazyFrom), so
// an incremental prepare grows by half without it, and a whole one copies
// a memory of that size once more before it reserves.

// reservation is what a loaderMemory reserves: bytes, once the memory
// grows past from bytes (0: at once).
type reservation struct {
	bytes, from uint64
}

// loaderMemory is a linear memory reserved up front: Reallocate within the
// reservation only reslices the buffer. Past it, the buffer grows by half
// (not by a quarter, as append does), so an estimate that falls short
// costs a few copies, not dozens. With a lazy reservation (from > 0), the
// buffer grows by half up to from, and the first growth past from takes
// the reservation.
type loaderMemory struct {
	buf      []byte
	reserve  reservation
	reserved bool // the reservation was taken
	max      uint64
	stats    *loaderStats // nil: none
}

// loaderStats counts what loader memories did. Allocated apart from the
// evaluator: a loader's memory, which a pool instance keeps, points at it,
// and must not keep the evaluator reachable (see the cleanup in
// NewFlagEvaluator).
type loaderStats struct {
	regrows  atomic.Uint64 // growths past the reservation
	reserved atomic.Uint64 // reservations taken
}

// Reallocate implements experimental.LinearMemory.
func (m *loaderMemory) Reallocate(size uint64) []byte {
	if size > m.max {
		return nil
	}
	if m.buf == nil {
		c := size
		if size > m.reserve.from {
			c = max(m.reserve.bytes, size)
			m.take(size)
		}
		m.buf = make([]byte, 0, min(c, m.max))
	}
	if c := uint64(cap(m.buf)); size > c {
		want := max(size, c+c/2)
		switch {
		case !m.reserved && size > m.reserve.from:
			want = max(want, m.reserve.bytes)
			m.take(size)
		case m.reserved && m.stats != nil:
			m.stats.regrows.Add(1)
		}
		grown := make([]byte, len(m.buf), min(want, m.max))
		copy(grown, m.buf)
		m.buf = grown
	}
	// Bytes past the old length were never handed out: make zeroed them,
	// and the memory never shrinks.
	m.buf = m.buf[:size]
	return m.buf
}

// take marks the reservation taken by a growth to size: a size past the
// reservation counts as a growth past it too.
func (m *loaderMemory) take(size uint64) {
	m.reserved = true
	if m.stats != nil {
		m.stats.reserved.Add(1)
		if size > m.reserve.bytes {
			m.stats.regrows.Add(1)
		}
	}
}

// Free implements experimental.LinearMemory: wazero calls it when the
// module closes.
func (m *loaderMemory) Free() { m.buf = nil }

// withLoaderMemory returns ctx with a memory allocator that reserves r for
// the instance instantiated with it and counts in stats (ctx itself when
// r reserves nothing: wazero's own growth).
func withLoaderMemory(ctx context.Context, r reservation, stats *loaderStats) context.Context {
	if r.bytes == 0 {
		return ctx
	}
	return experimental.WithMemoryAllocator(ctx, experimental.MemoryAllocatorFunc(func(_, maxBytes uint64) experimental.LinearMemory {
		return &loaderMemory{reserve: r, max: maxBytes, stats: stats}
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

// lazyFrom is the memory, in bytes, up to which a compile-cache prepare
// with reuse tokens of configLen bytes, from a loader spawned from base,
// grows without its reservation (see reservation): base, plus what the
// last incremental prepare needed above base per configuration byte times
// configLen, plus a quarter (an update may change more flags than the
// last); without last, incrementalBytesPerConfigByte per byte. The
// measured ratio is clamped to 1 to twice the default, so a whole prepare
// with tokens grows by half at most to base and 12.5 bytes per byte before
// it reserves.
func lazyFrom(last loadEstimate, base *image, configLen int) uint64 {
	var basePages uint32
	if base != nil {
		basePages = base.pages
	}
	perByte := incrementalBytesPerConfigByte
	if last.configLen > 0 && last.pages > basePages {
		perByte = float64(last.pages-basePages) * wasmPageSize / float64(last.configLen)
		perByte = min(max(perByte, 1), 2*incrementalBytesPerConfigByte)
		perByte += perByte / 4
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
	// The memory up to which a compile-cache prepare with reuse tokens
	// grows without its reservation before an incremental prepare was
	// measured (#360; lazyFrom). An incremental prepare of one flag needs
	// about 1.7 on #336's configuration, 2.3 on 20,000 small flags and 4.0
	// on 100,000 tiny flags (the configuration, its split and the reduced
	// configuration).
	incrementalBytesPerConfigByte = 5.0
)

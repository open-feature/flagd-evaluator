//! Allocation statistics for the footprint harness (#309).
//!
//! With the `alloc-stats` cargo feature, a counting global allocator tracks
//! the live bytes, the peak and the number of allocations, and [`phase`]
//! records them at the boundaries of a load (`update_state`,
//! `prepare_flags`, `variant_table`). The WASM module then exports
//! `alloc_stats` and `alloc_stats_reset` (see `lib.rs`).
//!
//! Without the feature, [`phase`] is an empty inline function and nothing
//! else is compiled: the release WASM is unchanged.

/// Records the live bytes, the peak since the previous mark and the memory
/// size at the end of the phase `name`. A no-op without `alloc-stats`.
#[inline(always)]
pub fn phase(_name: &'static str) {
    #[cfg(feature = "alloc-stats")]
    imp::phase(_name);
}

#[cfg(feature = "alloc-stats")]
pub use imp::{reset, snapshot_json, Counting};

#[cfg(feature = "alloc-stats")]
mod imp {
    use std::alloc::{GlobalAlloc, Layout, System};
    use std::sync::atomic::{AtomicUsize, Ordering::Relaxed};
    use std::sync::Mutex;

    static LIVE: AtomicUsize = AtomicUsize::new(0);
    static PEAK: AtomicUsize = AtomicUsize::new(0);
    /// Calls to `alloc`, `alloc_zeroed` and `realloc` (a realloc counts as
    /// an allocation).
    static ALLOCS: AtomicUsize = AtomicUsize::new(0);
    /// Allocations not freed yet (a realloc leaves the count unchanged).
    static BLOCKS: AtomicUsize = AtomicUsize::new(0);

    /// [`System`] with counters.
    pub struct Counting;

    fn grow(n: usize) {
        let live = LIVE.fetch_add(n, Relaxed) + n;
        PEAK.fetch_max(live, Relaxed);
    }

    // SAFETY: every call is forwarded to `System` with the caller's
    // arguments; the counters only observe the sizes.
    unsafe impl GlobalAlloc for Counting {
        unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
            // SAFETY: forwarded with the caller's guarantees.
            let p = unsafe { System.alloc(layout) };
            if !p.is_null() {
                ALLOCS.fetch_add(1, Relaxed);
                BLOCKS.fetch_add(1, Relaxed);
                grow(layout.size());
            }
            p
        }

        unsafe fn alloc_zeroed(&self, layout: Layout) -> *mut u8 {
            // SAFETY: forwarded with the caller's guarantees.
            let p = unsafe { System.alloc_zeroed(layout) };
            if !p.is_null() {
                ALLOCS.fetch_add(1, Relaxed);
                BLOCKS.fetch_add(1, Relaxed);
                grow(layout.size());
            }
            p
        }

        unsafe fn dealloc(&self, ptr: *mut u8, layout: Layout) {
            // SAFETY: forwarded with the caller's guarantees.
            unsafe { System.dealloc(ptr, layout) };
            LIVE.fetch_sub(layout.size(), Relaxed);
            BLOCKS.fetch_sub(1, Relaxed);
        }

        unsafe fn realloc(&self, ptr: *mut u8, layout: Layout, new_size: usize) -> *mut u8 {
            // SAFETY: forwarded with the caller's guarantees.
            let p = unsafe { System.realloc(ptr, layout, new_size) };
            if !p.is_null() {
                ALLOCS.fetch_add(1, Relaxed);
                if new_size >= layout.size() {
                    grow(new_size - layout.size());
                } else {
                    LIVE.fetch_sub(layout.size() - new_size, Relaxed);
                }
            }
            p
        }
    }

    #[global_allocator]
    static GLOBAL: Counting = Counting;

    #[derive(Clone, Copy)]
    struct Phase {
        name: &'static str,
        live: usize,
        peak: usize,
        blocks: usize,
        pages: usize,
    }

    const MAX_PHASES: usize = 64;
    const EMPTY: Phase = Phase {
        name: "",
        live: 0,
        peak: 0,
        blocks: 0,
        pages: 0,
    };

    /// The recorded phases, in a fixed array: recording allocates nothing.
    static PHASES: Mutex<([Phase; MAX_PHASES], usize)> = Mutex::new(([EMPTY; MAX_PHASES], 0));

    fn pages() -> usize {
        #[cfg(target_arch = "wasm32")]
        {
            core::arch::wasm32::memory_size::<0>()
        }
        #[cfg(not(target_arch = "wasm32"))]
        {
            0
        }
    }

    pub(super) fn phase(name: &'static str) {
        let live = LIVE.load(Relaxed);
        let peak = PEAK.swap(live, Relaxed);
        if let Ok(mut p) = PHASES.lock() {
            let (list, n) = &mut *p;
            if *n < MAX_PHASES {
                list[*n] = Phase {
                    name,
                    live,
                    peak,
                    blocks: BLOCKS.load(Relaxed),
                    pages: pages(),
                };
                *n += 1;
            }
        }
    }

    /// Clears the phases; the peak restarts at the live bytes.
    pub fn reset() {
        PEAK.store(LIVE.load(Relaxed), Relaxed);
        if let Ok(mut p) = PHASES.lock() {
            p.1 = 0;
        }
    }

    /// The counters and the phases since the last [`reset`] as JSON:
    /// `{"live","peak","allocs","blocks","pages","phases":[{"name","live","peak","blocks","pages"}]}`.
    /// The values are read before the text is built.
    pub fn snapshot_json() -> String {
        let (live, peak, allocs, blocks, pages) = (
            LIVE.load(Relaxed),
            PEAK.load(Relaxed),
            ALLOCS.load(Relaxed),
            BLOCKS.load(Relaxed),
            pages(),
        );
        let phases: Vec<Phase> = match PHASES.lock() {
            Ok(p) => p.0[..p.1].to_vec(),
            Err(_) => Vec::new(),
        };
        let list: Vec<String> = phases
            .iter()
            .map(|p| {
                format!(
                    r#"{{"name":"{}","live":{},"peak":{},"blocks":{},"pages":{}}}"#,
                    p.name, p.live, p.peak, p.blocks, p.pages
                )
            })
            .collect();
        format!(
            r#"{{"live":{live},"peak":{peak},"allocs":{allocs},"blocks":{blocks},"pages":{pages},"phases":[{}]}}"#,
            list.join(",")
        )
    }

    /// The live bytes now (for deltas in the breakdown).
    pub fn live() -> usize {
        LIVE.load(Relaxed)
    }
}

#[cfg(feature = "alloc-stats")]
pub use imp::live;

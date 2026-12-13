//! Memory management for WASM linear memory.
//!
//! This module provides functions for allocating and deallocating memory
//! that can be called from the host (e.g., Java via Endive). It also
//! provides utilities for packing and unpacking pointer+length pairs.

use std::alloc::{alloc, dealloc as std_dealloc, Layout};

/// Allocates a block of memory in the WASM linear memory. Exported to hosts
/// as `alloc` (see `lib.rs`).
///
/// # Safety
/// This function is safe to call from the host. The returned pointer
/// is valid for writes of `len` bytes. The caller is responsible for
/// eventually calling `dealloc` with the same pointer and length.
///
/// # Arguments
/// * `len` - Number of bytes to allocate
///
/// # Returns
/// Pointer to the allocated memory, or null if allocation fails
///
/// # Example
/// ```
/// // From Java/Endive:
/// // long ptr = instance.export("alloc").apply(100)[0];
/// ```
pub fn wasm_alloc(len: u32) -> *mut u8 {
    if len == 0 {
        return std::ptr::null_mut();
    }

    // SAFETY: We ensure alignment is valid (1 byte) and len > 0
    unsafe {
        let layout = match Layout::from_size_align(len as usize, 1) {
            Ok(layout) => layout,
            Err(_) => return std::ptr::null_mut(),
        };
        alloc(layout)
    }
}

/// Deallocates a block of memory previously allocated with `alloc`.
///
/// # Safety
/// - `ptr` must have been returned by a previous call to `alloc`
/// - `len` must be the same length that was passed to `alloc`
/// - The memory must not have been deallocated already
///
/// # Arguments
/// * `ptr` - Pointer to the memory to deallocate
/// * `len` - Size of the allocation in bytes
///
/// # Note
/// Exported to hosts as `dealloc` (see `lib.rs`), a safe FFI boundary for WASM
/// runtimes. The safety requirements are documented and must be upheld by the caller.
#[allow(clippy::not_unsafe_ptr_arg_deref)]
pub fn wasm_dealloc(ptr: *mut u8, len: u32) {
    if ptr.is_null() || len == 0 {
        return;
    }

    // SAFETY: Caller guarantees ptr was allocated with the same len.
    // This is an FFI boundary where the caller is responsible for safety.
    // We check for null and zero-length above.
    let layout = match Layout::from_size_align(len as usize, 1) {
        Ok(layout) => layout,
        Err(_) => return,
    };

    // SAFETY: We have verified the pointer is non-null and the layout is valid.
    // The caller guarantees the pointer was allocated with wasm_alloc with the same len.
    unsafe {
        std_dealloc(ptr, layout);
    }
}

/// Packs a pointer and length into a single u64 value.
///
/// The upper 32 bits contain the pointer, and the lower 32 bits contain the length.
/// This allows returning both values from a single WASM function.
///
/// # Arguments
/// * `ptr` - Pointer to pack (will be truncated to 32 bits)
/// * `len` - Length to pack
///
/// # Returns
/// A u64 with the pointer in the upper 32 bits and length in the lower 32 bits
#[inline]
pub fn pack_ptr_len(ptr: *const u8, len: u32) -> u64 {
    ((ptr as u64) << 32) | (len as u64)
}

/// Unpacks a u64 value into a pointer and length.
///
/// # Arguments
/// * `packed` - The packed u64 value
///
/// # Returns
/// A tuple of (pointer, length)
#[cfg(test)]
#[inline]
pub fn unpack_ptr_len(packed: u64) -> (*const u8, u32) {
    let ptr = (packed >> 32) as *const u8;
    let len = (packed & 0xFFFFFFFF) as u32;
    (ptr, len)
}

/// Writes a string to newly allocated memory and returns a packed pointer+length.
///
/// # Arguments
/// * `s` - The string to write to memory
///
/// # Returns
/// A packed u64 containing the pointer (upper 32 bits) and length (lower 32 bits).
/// Returns 0 if allocation fails (distinguishable from empty string which returns valid ptr + len 0).
///
/// # Note
/// For empty strings, this allocates 1 byte to ensure a non-null pointer,
/// allowing callers to distinguish empty strings from allocation failures.
pub fn string_to_memory(s: &str) -> u64 {
    bytes_to_memory(s.as_bytes())
}

/// [`string_to_memory`] for bytes.
fn bytes_to_memory(bytes: &[u8]) -> u64 {
    let len = bytes.len() as u32;

    // For empty strings, allocate 1 byte to ensure non-null pointer
    // This allows callers to distinguish empty string (valid ptr, len=0)
    // from allocation failure (ptr=0, len=0)
    let alloc_size = if len == 0 { 1 } else { len };
    let ptr = wasm_alloc(alloc_size);

    if ptr.is_null() {
        return 0;
    }

    // SAFETY: We just allocated this memory and know it's valid
    if len > 0 {
        unsafe {
            std::ptr::copy_nonoverlapping(bytes.as_ptr(), ptr, len as usize);
        }
    }

    pack_ptr_len(ptr, len)
}

/// Serializes `value` as JSON into memory the host takes over, and returns
/// it packed as [`string_to_memory`] does (the host frees it with `dealloc`
/// and the length).
///
/// The text is written once, into a buffer of its exact size: a first pass
/// counts the bytes. Serializing into a growing `String` and then copying it
/// out (as [`string_to_memory`] does) holds up to three times the text at
/// once, and for a large configuration's response that was the load's
/// high-water mark (#309).
pub fn json_to_memory<T: serde::Serialize + ?Sized>(value: &T) -> Result<u64, serde_json::Error> {
    /// Counts the bytes written to it.
    struct Count(usize);
    impl std::io::Write for Count {
        fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
            self.0 += buf.len();
            Ok(buf.len())
        }
        fn flush(&mut self) -> std::io::Result<()> {
            Ok(())
        }
    }

    let mut count = Count(0);
    serde_json::to_writer(&mut count, value)?;
    let mut buf = Vec::new();
    if buf.try_reserve_exact(count.0).is_err() {
        // Out of memory: 0, as `string_to_memory` returns when `alloc` fails.
        return Ok(0);
    }
    serde_json::to_writer(&mut buf, value)?;
    Ok(vec_to_memory(buf))
}

/// Hands `buf` over to the host, packed as [`string_to_memory`] does (the
/// host frees it with `dealloc` and the length). The buffer itself when its
/// capacity is its length, otherwise a copy.
pub fn vec_to_memory(buf: Vec<u8>) -> u64 {
    if buf.is_empty() || buf.len() != buf.capacity() {
        // Not the buffer `dealloc(ptr, len)` frees: hand over a copy.
        return bytes_to_memory(&buf);
    }
    let len = buf.len() as u32;
    // The host owns the buffer from here: `dealloc(ptr, len)` frees it with
    // the layout it was allocated with (`len` bytes, alignment 1, as `alloc`).
    let mut buf = std::mem::ManuallyDrop::new(buf);
    pack_ptr_len(buf.as_mut_ptr(), len)
}

/// Borrows a UTF-8 string from WASM memory without copying it.
///
/// # Safety
/// `ptr` must point to `len` readable bytes that stay valid and unchanged for
/// the returned lifetime.
pub unsafe fn str_from_memory<'a>(ptr: *const u8, len: u32) -> Result<&'a str, &'static str> {
    if ptr.is_null() {
        return Err("Null pointer provided");
    }

    if len == 0 {
        return Ok("");
    }

    // SAFETY: the caller guarantees `len` readable bytes at `ptr`.
    let slice = unsafe { std::slice::from_raw_parts(ptr, len as usize) };
    std::str::from_utf8(slice).map_err(|_| "Invalid UTF-8 in memory")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_pack_unpack() {
        let original_ptr = 0x12345678 as *const u8;
        let original_len = 42u32;

        let packed = pack_ptr_len(original_ptr, original_len);
        let (unpacked_ptr, unpacked_len) = unpack_ptr_len(packed);

        assert_eq!(unpacked_ptr, original_ptr);
        assert_eq!(unpacked_len, original_len);
    }

    #[test]
    fn test_alloc_dealloc() {
        let ptr = wasm_alloc(100);
        assert!(!ptr.is_null());
        wasm_dealloc(ptr, 100);
    }

    #[test]
    fn test_alloc_zero() {
        let ptr = wasm_alloc(0);
        assert!(ptr.is_null());
    }

    #[test]
    fn test_dealloc_null() {
        // Should not panic
        wasm_dealloc(std::ptr::null_mut(), 100);
    }

    #[test]
    fn json_to_memory_hands_over_the_exact_text_length() {
        // Native pointers don't fit the packed u32 (see below): the length is
        // what can be checked here; the WASM wrappers' tests read the text.
        let value = serde_json::json!({"a": [1, "two"], "b": null});
        let packed = json_to_memory(&value).unwrap();
        assert_ne!(packed, 0);
        let len = (packed & 0xFFFF_FFFF) as usize;
        assert_eq!(len, serde_json::to_string(&value).unwrap().len());
    }

    #[test]
    fn test_string_to_memory() {
        let test_str = "Hello, World!";
        let packed = string_to_memory(test_str);

        assert_ne!(packed, 0);

        // In WASM (32-bit pointers), the packing works correctly.
        // In native tests (64-bit pointers), we need to extract the original pointer
        // before the truncation by re-allocating.
        // For this test, we verify the length is correct and the packed value is non-zero.
        let len = (packed & 0xFFFFFFFF) as u32;
        assert_eq!(len as usize, test_str.len());

        // For a more complete test in native mode, allocate and test separately
        let ptr = wasm_alloc(test_str.len() as u32);
        assert!(!ptr.is_null());

        unsafe {
            std::ptr::copy_nonoverlapping(test_str.as_bytes().as_ptr(), ptr, test_str.len());
            let result = str_from_memory(ptr, test_str.len() as u32).unwrap();
            assert_eq!(result, test_str);
            wasm_dealloc(ptr, test_str.len() as u32);
        }
    }

    #[test]
    fn test_string_to_memory_empty_string() {
        // Empty strings should return a non-null pointer with length 0
        // This distinguishes them from allocation failures (which return 0)
        let packed = string_to_memory("");
        assert_ne!(
            packed, 0,
            "Empty string should not return 0 (allocation failure)"
        );

        let (ptr, len) = unpack_ptr_len(packed);
        assert!(!ptr.is_null(), "Empty string should have non-null pointer");
        assert_eq!(len, 0, "Empty string should have length 0");
    }
}

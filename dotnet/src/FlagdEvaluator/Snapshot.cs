namespace FlagdEvaluator;

/// <summary>
/// A generation's snapshot: the linear-memory bytes of an idle instance, taken right after a
/// successful <c>load_flags</c> (stateful mode) or after setup (compile-cache mode), plus the
/// memory size in pages. Spawning an instance copies it (<see cref="WasmInstance.Spawn"/>).
/// </summary>
/// <param name="Generation">The generation this snapshot belongs to.</param>
/// <param name="Bytes">The memory from address 0; every byte after it is zero.</param>
/// <param name="Pages">The memory size in 64 KiB pages.</param>
/// <param name="ContextBufferPtr">The context buffer of the instance it was taken from, at the same address in every copy.</param>
/// <param name="ContextBufferSize">That buffer's size in bytes; a copy grows its own on demand.</param>
/// <param name="State">Stateful mode: the generation's <see cref="CacheSnapshot"/>, so an
/// evaluation uses the host state of the generation its instance belongs to.</param>
internal sealed record Snapshot(ulong Generation, byte[] Bytes, long Pages, int ContextBufferPtr, int ContextBufferSize, object? State);

/// <summary>Copies linear memory to and from a <see cref="Snapshot"/> (evaluator and validator instances).</summary>
internal static class MemoryImage
{
    private const int CopyChunk = 1 << 30;

    /// <summary>
    /// Grows <paramref name="memory"/> (a fresh instance's) to the snapshot's page count and copies
    /// the snapshot bytes in.
    /// </summary>
    internal static void Restore(Wasmtime.Memory memory, Snapshot snapshot)
    {
        long pages = memory.GetSize();
        if (snapshot.Pages > pages)
            memory.Grow(snapshot.Pages - pages);
        var bytes = snapshot.Bytes;
        for (int offset = 0; offset < bytes.Length; offset += CopyChunk)
        {
            int len = Math.Min(CopyChunk, bytes.Length - offset);
            bytes.AsSpan(offset, len).CopyTo(memory.GetSpan(offset, len));
        }
    }

    /// <summary>
    /// The memory's bytes without trailing zeros (a spawned instance's memory is zero there
    /// already), but always the module's initial memory (<paramref name="initialMemoryBytes"/>), so
    /// data segments the instance has zeroed are restored as well.
    /// </summary>
    internal static Snapshot Capture(Wasmtime.Memory memory, long initialMemoryBytes, ulong generation,
        int contextBufferPtr, int contextBufferSize, object? state)
    {
        long length = memory.GetLength();
        if (length > Array.MaxLength)
            throw new EvaluatorException($"WASM memory of {length} bytes is too large to snapshot");
        var span = memory.GetSpan(0, (int)length);
        int used = Math.Max(span.LastIndexOfAnyExcept((byte)0) + 1, (int)Math.Min(length, initialMemoryBytes));
        return new Snapshot(generation, span[..used].ToArray(), memory.GetSize(), contextBufferPtr, contextBufferSize, state);
    }
}

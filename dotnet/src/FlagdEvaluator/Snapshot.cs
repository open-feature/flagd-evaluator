namespace FlagdEvaluator;

/// <summary>
/// A generation's snapshot: the linear-memory bytes of an idle instance, taken right after a
/// successful <c>update_state</c> (stateful mode) or after setup (compile-cache mode), plus the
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

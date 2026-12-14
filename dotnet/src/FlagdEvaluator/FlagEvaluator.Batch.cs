using System.Text.Json;

namespace FlagdEvaluator;

// Batch evaluation, for bulk requests (OFREP bulk, flagd's ResolveAll). See "Batch evaluation" in
// ARCHITECTURE.md and go/batch.go.
//
// Flags answered on the host (static, disabled) need no instance. The others go to the module in
// one call (eval_cached_batch_bin, or evaluate_by_index_batch_bin in stateful mode) on one pool
// instance: the context is serialized, written and parsed once, in full rather than filtered per
// flag. Flags missing from the instance's compile cache are compiled afterwards, one
// eval_compile_bin call each, respecting the compile cache limit. When the full context cannot be
// sent (it cannot be serialized, is over the limit, or the module rejects it), each flag is
// evaluated on its own with its filtered context on the same instance, as EvaluateFlag does, so
// the results always equal EvaluateFlag's.
public sealed partial class FlagEvaluator
{
    /// <summary>
    /// Evaluates every flag of the current configuration against one context and returns the
    /// results by flag key. Each result is the one <see cref="EvaluateFlag"/> gives for that flag
    /// and context: disabled flags included (reason DISABLED), errors as ERROR results. All
    /// results come from the same configuration, even while <see cref="UpdateState"/> runs. The
    /// dictionary is empty before the first configuration.
    /// <para>
    /// The flags that need WASM are evaluated with one pool checkout and, in the steady state, one
    /// call into the module: much cheaper than an <see cref="EvaluateFlag"/> per flag, above all
    /// when the pool is busy. The results are the caller's: they and their metadata may be
    /// modified without affecting later evaluations.
    /// </para>
    /// </summary>
    public IReadOnlyDictionary<string, EvaluationResult> EvaluateAll(Dictionary<string, object?>? context = null)
    {
        Enter();
        try
        {
            return EvaluateAllCore(context);
        }
        finally
        {
            Exit();
        }
    }

    private Dictionary<string, EvaluationResult> EvaluateAllCore(Dictionary<string, object?>? context)
    {
        var snap = _cache;
        if (!snap.Loaded)
            return new Dictionary<string, EvaluationResult>();
        var list = snap.Batch();

        WasmInstance? inst = null;
        string? takeError = null;
        if (list.Keys.Length > 0)
        {
            try
            {
                inst = _pool.Take();
            }
            catch (Exception e) when (e is not ObjectDisposedException)
            {
                takeError = e.Message;
            }
        }

        var items = new EvaluationResult?[list.Keys.Length];
        try
        {
            if (inst != null && snap.CacheFlags == null)
            {
                // Stateful mode: the indices are the instance's own generation's, as in EvaluateFlag.
                var own = (CacheSnapshot)inst.Origin!.State!;
                if (own != snap)
                {
                    snap = own;
                    list = snap.Batch();
                    items = new EvaluationResult?[list.Keys.Length];
                }
            }
            if (takeError != null)
            {
                FillRest(items, () => Failed($"No instance available: {takeError}"));
            }
            else if (inst != null)
            {
                // The span points into a per-thread buffer: it is consumed (copied into the
                // module) before any other serialization on this thread, and the fallback only
                // serializes after that.
                ReadOnlySpan<byte> full = default;
                bool fullOk = true;
                if (context is { Count: > 0 })
                {
                    try
                    {
                        full = ContextSerializer.SerializeFull(context);
                        fullOk = full.Length <= WasmInstance.MaxContextSize;
                    }
                    catch (Exception e) when (e is not OutOfMemoryException)
                    {
                        fullOk = false; // the flags' filtered contexts may still serialize
                    }
                }
                RunBatch(inst, snap, list, context, full, fullOk, items);
            }
        }
        catch (Wasmtime.WasmtimeException e)
        {
            // A trap may leave the memory mid-operation: never pool the instance again.
            _pool.Retire(inst!);
            inst = null;
            FillRest(items, () => Trapped(e));
        }
        catch (ContextException e)
        {
            FillRest(items, () => InvalidContext(e.Message));
        }
        catch (EvaluatorException e)
        {
            FillRest(items, () => Failed(e.Message));
        }
        catch (Exception e) when (e is not ObjectDisposedException && inst != null)
        {
            _pool.Retire(inst);
            inst = null;
            FillRest(items, () => Failed(e.Message));
        }
        finally
        {
            if (inst != null)
                _pool.Return(inst);
        }

        var results = new Dictionary<string, EvaluationResult>(list.Static.Length + list.Keys.Length);
        foreach (var key in list.Static)
            results[key] = snap.PreEvaluated[key].Copy();
        for (int i = 0; i < items.Length; i++)
            results[list.Keys[i]] = items[i]!;
        return results;
    }

    private static void FillRest(EvaluationResult?[] items, Func<EvaluationResult> failure)
    {
        for (int i = 0; i < items.Length; i++)
            items[i] ??= failure();
    }

    /// <summary>Evaluates the batch's items on a checked-out instance; item i's result goes to items[i].</summary>
    private void RunBatch(WasmInstance inst, CacheSnapshot snap, BatchList list, Dictionary<string, object?>? context,
        ReadOnlySpan<byte> full, bool fullOk, EvaluationResult?[] items)
    {
        BeforeEvaluate?.Invoke(inst);
        bool cached = list.Entries != null;
        int n = list.Keys.Length;
        if (fullOk)
        {
            var batch = inst.CallBatch(cached, list.Ids, n, full, _forgets, _compileCacheLimit);
            if (batch.Status == WasmInstance.BatchOk)
            {
                // Decode everything before the first compile: it may grow the module's memory.
                List<int>? misses = null;
                for (int i = 0; i < n; i++)
                {
                    int code = batch.Codes[i];
                    if (cached && code == BinaryResult.CacheMiss)
                    {
                        (misses ??= new()).Add(i);
                        continue;
                    }
                    var table = cached ? list.Entries![i].Table : list.Tables![i];
                    if (table == null)
                    {
                        items[i] = Failed($"Flag index {list.Indices![i]} of '{list.Keys[i]}' is not in the variant table");
                        continue;
                    }
                    try
                    {
                        items[i] = Observed(BinaryResult.Decode(code, table, batch.Messages?[i]));
                    }
                    catch (EvaluatorException e)
                    {
                        items[i] = Failed(e.Message);
                    }
                }
                if (misses != null)
                {
                    foreach (int i in misses)
                    {
                        var entry = list.Entries![i];
                        int code = inst.CompileMiss(entry, batch, _forgets, _compileCacheLimit, out bool compiled);
                        if (compiled)
                            NoteCompiled(inst, snap, list.Keys[i], entry.Hash);
                        try
                        {
                            items[i] = Observed(inst.DecodeCompiled(code, entry.Table));
                        }
                        catch (EvaluatorException e)
                        {
                            items[i] = Failed(e.Message);
                        }
                    }
                }
                return;
            }
            // Context rejected: the flags' filtered contexts may be fine.
        }

        for (int i = 0; i < n; i++)
        {
            try
            {
                var bytes = SerializeContext(list.Filters[i], context);
                if (cached)
                {
                    var entry = list.Entries![i];
                    var result = inst.CallEvaluateCachedBinary(entry, bytes, _forgets, _compileCacheLimit, out bool compiled);
                    if (compiled)
                        NoteCompiled(inst, snap, list.Keys[i], entry.Hash);
                    items[i] = Observed(result);
                }
                else
                {
                    var table = list.Tables![i];
                    items[i] = table == null
                        ? Failed($"Flag index {list.Indices![i]} of '{list.Keys[i]}' is not in the variant table")
                        : Observed(inst.CallEvaluateByIndexBinary(list.Indices![i], bytes, table));
                }
            }
            catch (ContextException e)
            {
                items[i] = InvalidContext(e.Message);
            }
            catch (EvaluatorException e)
            {
                items[i] = Failed(e.Message);
            }
        }
    }
}

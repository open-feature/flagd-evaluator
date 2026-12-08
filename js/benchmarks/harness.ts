// Local measurement helpers (not for commit).
export let sink = 0;
export function consume(v: unknown): void {
  if (v === undefined || v === 12345.678) sink++;
}

/** Median ns/op over ROUNDS rounds of n calls of fn (fn runs `inner` ops per call). */
export function time(name: string, fn: () => void, opts: { n?: number; rounds?: number; inner?: number } = {}): number {
  const n = opts.n ?? 100_000;
  const rounds = opts.rounds ?? 15;
  const inner = opts.inner ?? 1;
  for (let i = 0; i < n; i++) fn(); // warmup
  const res: number[] = [];
  for (let r = 0; r < rounds; r++) {
    const t0 = process.hrtime.bigint();
    for (let i = 0; i < n; i++) fn();
    const t1 = process.hrtime.bigint();
    res.push(Number(t1 - t0) / (n * inner));
  }
  res.sort((a, b) => a - b);
  const med = res[res.length >> 1];
  return med;
}

/** For ops that need untimed setup/teardown per batch: timed(batch) returns ns for `batch` ops. */
export function timeBatched(setup: (b: number) => void, timed: (b: number) => void, teardown: (b: number) => void, opts: { batch?: number; rounds?: number } = {}): number {
  const batch = opts.batch ?? 1000;
  const rounds = opts.rounds ?? 300;
  const res: number[] = [];
  for (let r = 0; r < rounds + 50; r++) {
    setup(batch);
    const t0 = process.hrtime.bigint();
    timed(batch);
    const t1 = process.hrtime.bigint();
    teardown(batch);
    if (r >= 50) res.push(Number(t1 - t0) / batch);
  }
  res.sort((a, b) => a - b);
  return res[res.length >> 1];
}

# Benchmark re-run on Apple M3 + README refresh

Session: `b3ada870-f19a-4a78-93f3-51869f63c4ca`
Date: 2026-12-03
Follows: 2026-1202-2001-n103-n104-derived-tables-window-functions.md

## What happened

The user asked for the README's benchmarks to be re-run and the README
updated. The two README tables come from two suites:

1. **`bench/head2head.sh`**: 8 parallel writers against Badger, SQLite
   (mattn + modernc), Bolt, Redis (throwaway on :63799, started and stopped
   by the script) and DuckDB, `-count 3`, medians.
2. **The OCC self-comparison**: root `BenchmarkIdentityInsertParallel`,
   `BenchmarkIdentityInsertHeavyTxn` and `BenchmarkSerializableHeavyTxn`
   (`-cpu 8 -count 3`), plus btypedb's `BenchmarkParallelUpdates*` from
   the sibling `../btypedb` checkout (fetched first; it was at origin
   `925a1af`).

The suites ran one after the other, never at the same time.

**The machine changed.** The published numbers were from an Apple M1 Pro
(2026-08-05). This machine is an **Apple M3, 8 cores, 24 GB** (Go 1.26.1),
so every number moved, mostly faster.

**Two passes.** The first pass ran with an Android emulator using about 24%
CPU. The user then quit the emulator and simulator and asked for a re-run.
The second pass (published) ran with only a short `contactsd` spike at the
start. Its samples were tighter: most benchmarks' three samples were within
1–3% of each other. Every result was within a few percent of the first
pass, the rankings didn't change, and the 20× headline held. So the
emulator had not been skewing the results much.

## Published results (second pass, medians of 3)

Head-to-head (single-row insert / 400 point reads + insert):

| engine | insert | heavy |
|---|---|---|
| Badger | 2.5µs | 126µs |
| SQLite mattn | 4.9µs | 628µs |
| SQLite modernc | 6.2µs | 1,460µs |
| bytdb OCC | 8.2µs | **32µs** |
| bytdb single-writer | 12.1µs | 108µs |
| Bolt | 26.6µs | 82µs |
| Redis | 37.1µs | 148µs |
| DuckDB | 57.1µs | 7,868µs |

- bytdb OCC still wins the heavy shape outright: **20×** the fastest SQLite
  (was 24× on the M1 Pro).
- Ordering changes against the M1 Pro run: OCC now beats single-writer on
  plain inserts, and Bolt now beats Redis on inserts. The table was
  re-sorted by insert time.

OCC self-comparison (single-writer → OCC snapshot isolation; serializable):

- single-row identity insert: 12.0 → 8.0µs (**1.5×**). It was level on the
  M1 Pro (14.6 vs 14.8), so this is the biggest qualitative change.
- 400 reads + identity insert: 107 → 35µs (**3.0×**), serializable 44µs
  (2.4×). It was 2.5×/1.9× on the M1 Pro.
- btypedb 2000 reads + 5 random writes: 497 → 112µs (**4.4×**). The
  samples were 111–117µs, and the footnote now gives that range. (The
  first pass got 4.2×, so the ratio still varies with conflicts, as the
  footnote says.)
- btypedb 20 reads + 5 writes: 17.5 → 24.9µs (0.7×). OCC still loses on
  light transactions.

## Files changed

- `README.md`: the machine and date note (2026-12-03, Apple M3), both
  tables, "24×" → "20×", and the footnote ¹ sample range. The prose about
  light transactions losing under OCC is still true and was left alone.
- `docs/concurrency.md` ("Choosing a mode"): it quoted the same numbers.
  It now says M3 / 2026-12-03, ~2.4–3.0× (35/44/107µs), ~4× at the storage
  layer, and that single-row inserts are **~1.5× faster** under OCC rather
  than level. The light-shape loss is now 24.9 vs 17.5µs.
- `bench/head2head-results.txt`: the verbatim output of the second pass.

## Not done

- The `bench/run.sh` latency suite behind `docs/benchmarks.md` was not
  re-run. It isn't cited in the README and needs Docker Postgres. So
  `docs/benchmarks.md` (still "Apple M1 Pro") and the "~5 µs" point-read
  figure in `docs/index.md` are still from 2026-08-05. Raised as N-109
  (Validate).

## Next

Closed: None. Declined: None. Raised: N-109. Deferred: None. Promoted:
None. Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.

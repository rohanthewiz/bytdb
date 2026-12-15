# Session: neon-relia-perf NP-43, window execution overhaul

- **Session ID:** 74ba4d46-e5d0-4484-8653-3321ec6a5cbc
- **Date:** 2026-12-14
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 6: NP-43; results in Phase 8's
  "Measured")
- **Base:** `6876098` (NP-42)
- **Commits:** one, at the user's request (`/sw`): the NP-43 change, its tests,
  benchmarks and difftest corpus, the plan, the next-list and this doc together.

## Summary

NP-43 rebuilds window execution around three ideas:

- **Evaluate once.** One environment copy per window, with its row moved from row to row.
  The window ORDER BY is evaluated once per row and shared by the sort, rank, the peer
  groups and the RANGE framer. Each aggregate input (FILTER verdict and argument) is
  memoized per partition position.
- **Partition and sort without per-row overhead.** A counting sort builds the partitions,
  with in-place key lookups. The sort is pdqsort over entries that carry their key slice,
  with a row-index tiebreak that reproduces the old stable order.
- **Slide instead of recomputing.** Invertible aggregates retract the rows leaving the frame
  (O(rows), EXCLUDE included), and min/max use a monotonic deque. Every case that cannot
  stay exact rebuilds the frame, which is the old computation, so results are unchanged.

Measured against `6876098`, the sql suite is −49.3% geomean time, −56.2% allocations and
−59.0% bytes:

| Benchmark | Time | Allocs/op |
|---|---:|---:|
| SlidingSumInt20k (201-row ROWS frame) | 176.8 → 4.55 ms (−97.4%) | −97.7% |
| SlidingMax20k (deque) | 187.1 → 4.38 ms (−97.7%) | −98.1% |
| ExcludeCurrent2k (whole partition) | 166.6 → 0.81 ms (−99.5%) | −99.3% |
| SlidingSumFloat20k (still recomputed) | 176.3 → 31.1 ms (−82.4%) | −97.7% |
| RankPart100k (10k partitions) | 58.5 → 23.4 ms (−60.0%) | −75.7% |
| RunningSum100k (default frame) | 68.0 → 28.4 ms (−58.3%) | −66.7% |
| RowNumber100k (one partition, 2-key sort) | 66.4 → 38.6 ms (−41.9%) | −50.0% |

The 21 non-window benchmarks are flat (−2.7% … +1.2%, layout noise; nothing on their path
changed). The following all pass on the final code:

- The full test suites (root, sql, stdlib, tuple, replicate, pgwire), `-race` on sql, vet
  and staticcheck.
- The PG17 difftest: 53 files, with the new `9p_window_frames.sql`, mutation-checked.
- A 1,500-query random oracle against the pre-NP-43 computation.
- A 19-check bytdbd-vs-PG17 wire check over 20k rows.

## Changes

### Window core (`sql/window.go`)

- **`winExec`:** one window call's execution over all its partitions.
  - `env` is a single copy of the statement's env. Every per-row expression (PARTITION BY,
    ORDER BY, arguments, offsets, LAG/LEAD defaults, NTH_VALUE n) evaluates in it with
    `env.row` moved along.
  - Before, `evalOn`/`evalRow`/`orderVals` and `assignAggFrame`'s `add` each copied the
    env per call. The copy escapes (144 B), so a sliding frame paid one allocation per row
    of every frame.
  - The scratch buffers (sort entries, flat key values, peer groups, framer, segment
    buffer) belong to the current partition and are reused by the next.
- **`partitions`:** a counting sort. Pass 1 numbers each row's partition (key built with
  `appendHashKey` into a reused buffer, looked up in place; only a new partition's key is
  copied). The carve step gives each partition an empty subslice of one index array with
  exact capacity, and pass 2 appends into it without reallocating. That is four
  allocations however many partitions there are. Partitions keep first-seen order and rows
  stay ascending.
- **`sortPartition`:** ORDER BY values are evaluated once per row into one flat array. A
  `winEnt{ri, key}` slice is sorted with `slices.SortFunc`, with `cmp.Compare(a.ri, b.ri)`
  as the last key, and there is a one-key comparator. It returns `keys[n]` per sorted
  position, nil without ORDER BY.
- **Shared ORDER BY values:** `assign` (was `assignWindow`) uses `peers(keys, …)` for
  rank/dense_rank. `peerGroups(keys, size)` and `newFramer(keys, …)` take the same values,
  where each re-evaluated the ORDER BY before. The framer is a reused value inside
  `winExec`.
- **Methods instead of functions:** `assignNtile`, `assignLagLead` and `assignValueFrame`
  became `winExec` methods using `wx.eval`. `evalOn` stays, lean, for the once-per-window
  frame offsets. `partitionKey`, `orderVals` and `evalRow` are gone (no callers left).
- **`execSelectWindow` and `execSelectAggWindow`:**
  - `newWinVals` builds one flat backing array for the per-row window slots.
  - The projection keeps a single `rowEnv`.
  - Base rows are copied with room for the appended select and ORDER BY outputs
    (`sc.width + len(Items) + len(OrderBy)`), so the combined row doesn't reallocate.
  - Together these took 3 more allocations per row.

### Aggregate frames (`sql/window_agg.go`, new)

- **`aggWin`:** per-call setup, built once per window (it was per partition). It holds the
  template accumulator, the `memo` flag, `star` (count(*)), and `kind` (`moveNone`,
  `moveRetract` or `moveDeque`).
  - Under memo the template's FILTER is cleared and its argument is column 0 of a one-value
    row (`aggFrame.one`), so `accum.add` itself is unchanged and the GROUP BY hot path is
    untouched.
  - `moveRetract`: count, bool_and/or/every, sum/avg when the static total is exact
    (`intSum || numArg`), and bit_xor over int or untyped arguments.
  - `moveDeque`: min/max.
  - DISTINCT and volatile calls never move.
- **`aggFrame`:** one partition.
  - Memoized inputs (`state []inState` and `vals`): `need(k)` evaluates FILTER, then the
    argument, the first time a frame needs position k. That is the order recompute reaches
    it, so an erroring row errors at the same point.
  - `start()` resets a reused scratch accumulator (and a cleared DISTINCT set).
  - Strategies: `anchored` (unchanged logic), `recompute` (each distinct [lo, hi)
    afresh), `moving` (mover), `minMax` (deque), and `excluding` (segment-list memo; mover
    `hollow` for invertible aggregates, else fresh over the segments).
- **`mover`:** an accumulator over [lo, hi).
  - `slide` retracts the head, then adds the tail (Postgres's order). It rebuilds when the
    frame moves back (calendar RANGE), jumps past the old frame, or a step fails. An add
    that fails mid-slide defers to the rebuild, which errors only if a fresh accumulation
    would.
  - `pull` keeps extra bookkeeping: numeric inputs by scale (`nDec`, `maxScale`, `nMax`)
    and booleans by value. It declines on int64 overflow, numeric NaN/±Infinity, the last
    numeric at the total's scale (the scale would stay stale, as Postgres's
    do_numeric_discard), floats, intervals and bit strings.
  - `hollow(lo, hi, segs)` slides, retracts the hole ([lo, hi) minus segs, at most two
    runs), reads the value and adds the hole back. If that fails it returns ok=false, and
    the row is accumulated fresh over its segments. That also keeps errors that live only
    in the hole from surfacing.
- **`minMax`:** a monotonic deque.
  - A new value pops back entries it beats *or ties*, so the front is the last occurrence
    of the extreme. That is the one `accum.add` keeps, since a later equal value replaces
    the current one, and it decides 1.0 vs 1.00.
  - The front is popped when it leaves the head, and the dead prefix is compacted.
  - An incomparable pair sends the partition to `recompute`.
- **`volatileFuncs` / `exprVolatile`:** pg_proc `provolatile = 'v'` plus a few names
  bytdb implements without a catalog row, found through `exprCalls` (subqueries included).
- **`windowStrategies`:** a test switch. Off, it is the pre-NP-43 computation (no memo,
  no movers).
- **Header comment:** a strategy table, the exactness argument, and the one remaining
  order-dependence. An int or money total whose fresh running sum leaves int64 part-way,
  though the frame total fits, errors recomputed but not moved. Postgres's
  cash_pl/cash_mi moving mode has the same property.

## Tests, benchmarks, corpus

- **`sql/np43_window_test.go` (new):**
  - `TestNP43StrategiesMatchRecompute`: 1,500 random queries comparing `np43Run(on)` with
    `np43Run(off)` as typed text, errors included. It covers 38 aggregate forms with and
    without FILTER, ten ORDER BY shapes, ROWS/RANGE/GROUPS of every bound shape and every
    EXCLUDE. Every tenth query adds a second window.
    - 1,160 ran; the refused frame shapes error identically. A floor assertion (≥ 1,000)
      keeps the test from going vacuous.
    - Temporary counters during development: 4,516 moving partitions, 50k retractions (744
      declined), 17k hollowed EXCLUDE frames, 1,346 deque partitions.
  - `TestNP43MovingValues` pins the delicate values: a numeric scale drop, avg(int), a
    bool_and recovering, bit_xor to NULL, min/max tie spellings, and EXCLUDE CURRENT ROW.
  - Also: `TestNP43CalendarRangeMovesBack`, `TestNP43VolatileArgsNotMemoized`,
    `TestNP43AllocsPerRow` (growth from 1k to 2k rows ≤ 12 allocs/row on five shapes),
    `TestNP43SortAndPartitions` and `TestNP43TiesKeepScanOrder`.
  - Mutants caught: dropping the numeric-scale guard fails the oracle and MovingValues.
    Changing the deque tie rule fails both. Removing the row-index tiebreak fails
    TiesKeepScanOrder.
- **`sql/bench_np43_test.go` (new):** `DLWindowRowNumber100k`, `RankPart100k`,
  `RunningSum100k`, `SlidingSumInt20k`, `SlidingSumFloat20k`, `SlidingMax20k`,
  `SlidingRangeCount20k`, `ExcludeCurrent2k`, `ExcludeGroup2k`, `NthValueSliding20k`.
- **`sql/np_phase2_values_test.go`:** `TestNP19CancelInMemoryLoops`'s sliding case sums
  `x::float8`. The int sum now finishes in O(rows) inside the 100 ms deadline, so it no
  longer exercised cancellation. A float total still recomputes per frame.
- **`sql/difftest/corpus/9p_window_frames.sql` (new, 30 queries):**
  - Moving and deque aggregates over sliding, shrinking and skipping ROWS frames.
  - RANGE over int, numeric, float, timestamp (month ends) and date keys.
  - GROUPS frames and every EXCLUDE.
  - A divide-by-zero reached only by an excluded row (neither side evaluates it), and its
    22012 counterpart.
  - Mutation check: the scale-guard mutant fails one line.

## Measurements

- `git archive 6876098` into the scratchpad, a `go.work` pointing at `~/projs/go/btypedb`,
  and the new benchmarks copied in.
- The sql binaries were built once and run alternately (base, head) in two rounds of
  `-count=3`. Root and pgwire have no changed path and were not run.
- The full table is in the plan. The unchanged benchmarks moved −2.7% … +1.2%:
  `GroupBy100k` +1.16% (p=0.026), `UUIDPointSelect` +1.13%, `HashJoin` −2.7%. None runs
  NP-43 code; read as layout.
- Remaining cost per row in `RowNumber100k` is 5 allocations: two decoded values, the base
  row, the boxed result and the output row. The sort is ~25% of its CPU, all dynamic
  `keyCmp`/`compareVals`.

## Wire check

- **Setup:** bytdbd (working tree, `-sync never`) on 127.0.0.1:5439 against PG17
  (`bytdb-pg17` :55433), driven by a pgx v5.10.0 client over a 20k-row table: ints,
  bigints near 2^63, mixed-scale numerics with NaN, floats, bools, text and timestamps.
- **Queries:** 15 simple-protocol queries compared as raw text, and 4 extended-protocol
  queries with `$n` parameters (frame offsets as parameters included) compared as decoded
  values. 8.85 MB compared.
- **Result:** all 19 equal on the final run.
- **First run:** one difference, on `'1 mon' PRECEDING` (N-125, below). The line now uses
  day and hour offsets.

## Found on the way (both predate NP-43)

- **N-124:** any aggregate or window value over a `timestamp` column (`max(ts)`,
  `lag(ts)`, grouped or not) is described as OID 1184 and rendered with `+00`, where
  Postgres says 1114 and no zone. `ts::text` shows `+00` too.
  - `pgwire/values.go` `oidForType` maps every `TTimestamp` to timestamptz, and only a
    bare column read carries the refinement.
  - The corpus leaves timestamp aggregates out for now.
- **N-125:** under `RANGE '1 mon' PRECEDING` over timestamps, Postgres's
  update_frameheadpos only advances.
  - When `ts − 1 mon` clamps to February (`03-29 22:00 → 02-29 22:00`, then
    `03-30 00:00 → 02-29 00:00`), Postgres keeps the later head. bytdb binary-searches the
    exact edge.
  - Id 153 of the wire table: bytdb −6075 (equal to Postgres's own plain `where ts between`
    sum), Postgres −6821 (exactly the sum from `max(ts − 1 mon)` over the rows so far).
  - The recompute path gives −6075 too, so this predates NP-43.
  - Decision for the user: follow the reference's quirk, or document the difference.

## Decisions

- **Exactness first.** Retraction is used only where the resulting state equals a fresh
  accumulation, field for field that `value()` reads. Everything else rebuilds. That kept
  the oracle test meaningful (strategies vs the old computation must agree byte for byte)
  and matches Postgres's own moving-aggregate rule.
- **Floats keep the per-frame recompute,** like Postgres (no inverse transition for float
  sums), so float results stay identical to Postgres's summation order.
- **Memoize inputs, except volatile calls.** Lazily, in recompute order, so errors surface
  at the same row. Volatile arguments evaluate per frame row as Postgres does in
  non-moving mode.
- **pdqsort with a row-index tiebreak** instead of the stable sort: same order, lower cost.
- **No change to `accum.add`:** the memoized value reaches it as a one-column row, so the
  GROUP BY path is untouched.
- **Went slightly past the plan's scope:** flat window slots, one projection env and roomy
  base rows in `execSelectWindow` (−3 allocations per row on every window query).
- **Corpus rule:** ROWS frames over tied keys are engine-dependent, so the corpus either
  orders by a unique key or outputs only tie-blind columns.

## Gotchas learned

- **Postgres's window frame edges are monotone by construction** (update_frameheadpos
  resumes from the previous head). Calendar offsets are the one case where the true edge
  moves back.
- **A difftest data change can trip unrelated Postgres checks:** `avg(float8)` keeps a sum
  of squares and raises "value out of range: overflow" at 1e300, where bytdb computes the
  average. The corpus uses 1e30.
- **zsh does not word-split `$var`;** use `${=var}` to pass a flag string to a command.
- **A mutant that leaves an import unused does not compile;** mutate an argument
  (`cmp.Compare(0, 0)`), not the call.

## Commands

- **A/B script:** `/private/tmp/claude-501/s/672561323927/scratchpad/np43/ab.sh`, with
  `base/`, `bin/`, `out/` and `benchstat.txt` next to it. The scratchpad may be cleared.
- **benchstat:**
  `GOFLAGS=-mod=mod go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e -table '' -row .name base=… head=…`.
- **Wire check client:**
  `/private/tmp/claude-501/s/672561323927/scratchpad/np43/verify/client/main.go`. Run it
  with `GOWORK=off GOFLAGS=-mod=mod go run .`, with bytdbd on :5439 and PG17 on :55433.
- **psql against both servers:**
  `docker exec bytdb-pg17 psql ${=target} -X -A -t -c …`, where target is
  `-h host.docker.internal -p 5439 -U any -d any` or `-U postgres`.
- **difftest:**
  `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 .`

## Next

Closed: None. Declined: None. Raised: N-124, N-125. Deferred: None. Promoted: None.
Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.

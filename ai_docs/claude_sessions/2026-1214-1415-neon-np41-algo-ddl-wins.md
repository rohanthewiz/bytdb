# Session: neon-relia-perf NP-41, algorithmic and DDL wins

- **Session ID:** 8abd1b35-39ca-4c95-bcd7-1fc8c6acbe0b
- **Date:** 2026-12-14
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 5: NP-41, the last Phase 5 item;
  results in Phase 8's "Measured")
- **Base:** `0306bfd` (NP-40)
- **Commits:** one, at the user's request (`/sw`): the NP-41 change, its tests and
  benchmarks, the plan, the next-list and this doc together.

## Summary

NP-41 is the plan's bundle of algorithmic and DDL fixes, and it closes Phase 5. All nine
sub-items are in:

- `FormatJSONB` is linear: a 117 KB, 9,000-level out-of-order document went 28.5 → 2.3 ms.
- The DDL paths over existing rows (ADD COLUMN DEFAULT/identity, SET NOT NULL, CREATE
  INDEX, ADD FOREIGN KEY) allocate one value per row or nothing, and run 15–74% faster
  on 10k rows.
- `Engine.NextVal` under concurrent writes is −62%.
- `ParseTimestamp` costs 0 allocations on the common forms (−78..−95%).
- memGuard samples single-flight.
- `updateRow` skips the row copy on tables without indexes.
- `ordByName` survives the 4096 column-ID cap.

The existing root, sql and pgwire suites are flat. The following all pass on the final
code:

- The tests, and `-race` on root, sql, stdlib and tuple.
- The PG17 difftest (51 corpus files).
- 60 s fuzz runs of `FuzzFormatJSONB` (571k execs) and `FuzzTimestampRoundTrip` (3.6M).
- A 42-check bytdbd-vs-PG17 wire check.

Two of the plan's literal fixes were replaced after checking them (below).

## Changes

### `FormatJSONB` (`jsonb_out.go`)

- **The problem:** each out-of-order object is reordered in place by copying its body
  past `dst`'s end and rewriting it. A body holds every reordered level below it, so a
  chain of D out-of-order objects moved its innermost bytes D times: O(N·D). Measured at
  the start: 36 ms for 117 KB at depth 9000 (about 1.3 GB of memmove).
- **The plan's fix wasn't used:** "sort member spans before rendering" needs each
  member's value span, and finding it means skipping the value. That re-scans all its
  nested content once per level, so it is still O(N·D).
- **What was built:** a move budget and a deferred path.
  - `jsonbOut.moveBudget` starts at `jsonbMoveBudget(len)` = `4·len + 4096`. In-place
    reorders spend it.
  - Once a reorder would overdraw it, `deferred` is set for the rest of the document.
    Every object that then finishes out of order is recorded as a `jsonbReorder`: its
    body range and its sorted member spans (`jsonbSpan`, offsets only).
  - At the end, `applyReorders` sorts the records by position. It copies each outermost
    record's body past the end and re-emits it member by member in key order
    (`emitMembers`/`emitRange`), applying nested records recursively. Each byte moves
    once.
- **Mixing the two paths part-way is sound:** objects finish innermost first and the
  switch is one-way. So an in-place-reordered object never holds a recorded one, and a
  reorder never changes a body's length, so recorded offsets stay valid.
- **A bug found while building it:** an object's first member starts exactly at its own
  body offset. An "at or past" search from a member's start found the object itself and
  recursed until the stack overflowed. `reorderAfter` searches strictly past the offset.
- **What the remaining 2.3 ms is:** mostly the 9,000-deep recursion (stack growth, GC
  scanning the stack), which predates NP-41, plus the bookkeeping slices.
- **`render` (a typical record) reads +1.8%.** The untouched `copy` sub-benchmark read
  +3.5% between the same two binaries. A head tree built with the old renderer swapped in
  gave `copy` +2.6% and `render` +1.3% against head, so the real cost to ordinary
  documents is ≤ ~1%, and most of the gap is layout.

### DDL (`ddl.go`, `index.go`, `fk.go`, `tuple/tuple.go`)

- **`backfillColumn`:**
  - The signature is now `(tx, desc, colID, fill, next, rows)`. `next == nil` means a
    constant fill, whose (ID, value) pair is encoded once.
  - Each row's new value is one exact-size allocation (`copy` old bytes, then the pair).
  - A volatile default (`gen_random_uuid()`) re-encodes into the reused suffix buffer.
  - Rows are collected into one `[]backfillRow`, pre-sized from `countRowsUpTo` when the
    backfill-limit guard counted them.
- **`backfillIdentity`:** the same shape, with the two int elements written by
  `tuple.AppendInt`, so row numbers are no longer boxed.
- **`columnHasNoNulls`:** walks each value with `DecodeInt`/`Skip` and the new
  `tuple.IsNull`, 0 allocations per row.
  - The base run showed the old walk disagreeing with `decodeRow` on shapes
    `encodeRowValue` never writes. It now answers exactly as a reader would: a non-int tag
    is corruption, where it used to be skipped, and of two pairs for one column the last
    decides, where any non-NULL pair used to pass.
- **`CreateIndexSpec`:** decodes only the indexed and PK columns, which is what
  `indexEntry` reads, via `decodeRowInto` into one scratch row.
- **`validateExistingRefs`:** both scans pass `keyColsMask` (mask plus scratch) to
  `scanRows`, and the key tuple is encoded into one reused buffer with `tuple.Append`. Only
  a new set member's map key allocates.
- **New public API:** `tuple.IsNull(data)`.

### memGuard (`memguard.go`)

- **The plan's stack `[2]metrics.Sample` cannot work:** `metrics.Read` passes its slice to
  `runtime_readMetrics`, a function with no Go body, so escape analysis sends any buffer
  to the heap.
- **Instead:** a `sampling atomic.Bool` and a guard-owned `samples [2]metrics.Sample`.
  - `current()` gives the reading to the CAS winner, which uses the shared buffer.
  - A loser keeps the expiring verdict if it is at most one interval past due. Otherwise,
    or with no verdict at all, it reads into its own buffer, so staleness is bounded by two
    intervals.
  - The post-GC republish always reads into its own buffer, so it never gets skipped
    behind a reading that may predate the collection.
- **Cost:** a shared reading allocates once (the verdict).

### Sequences (`embed_api.go`)

- Under `e.occ`, `Engine.NextVal` calls `allocSeqObj` and `SetVal` calls `setValDirect`
  directly, as `NextSeq` does. Both keep the `inOwnDDL` refusal with the same message.
- Documented: as with `NextSeq`, a draw from a reserved range can succeed after `Close`.

### Others

- **`updateRow` (`dml.go`):**
  - Without secondary indexes, the SETs write into `decodeRow`'s own slice, so there is no
    clone.
  - `touched` is now a `colSet`: a `uint64` bit set up to 64 columns, a `[]bool` beyond.
    It measured nothing on the 4-column benchmark, because Go 1.25+ already
    stack-allocates a small non-escaping `make([]bool, n)`. It helps 33–64-column tables.
- **`ParseTimestamp` (`types.go`):**
  - `tsLayoutFor` picks the layout from the text's shape (separator, seconds and fraction,
    zone as none, Z/±hh:mm, ±hhmm or ±hh). It is tried first, and a failure falls back to
    the old loop, so error reporting is unchanged.
  - Each pick is the first `tsLayouts` entry that can accept the shape.
  - `specialTime` returns early on digit-led text, which avoided a `strings.ToLower` copy
    of every 'T'-separated timestamp.
- **`buildOrdByID` (`engine.go`):** the name index is built even when column IDs pass
  4096. The ID table still falls back to a linear scan (N-122).

## Tests and benchmarks

- **`jsonb_out_test.go`:**
  - `FuzzFormatJSONB` now also renders with budgets 0 and 64 (all deferred, and a mid-way
    switch).
  - `TestNP41JSONBDeferredMatchesInPlace` covers 2,000 generated documents, each at
    budgets 0, all-in-place and 40 random switch points, against the reference.
  - `TestNP41JSONBDeepIsLinear` covers five deep shapes: bytes moved ≤ budget + output,
    and the output equals the reference.
  - A mutation check (emit without recursion) failed all three.
- **`np_phase5_test.go`:**
  - `TestNP41BackfillBytes`: stored bytes match the old encoding for int, text, float and
    numeric defaults, a uuid default and identity.
  - `TestNP41BackfillAllocsPerRow`: ≤ 2.5 per row over a bare ADD COLUMN; 2.04 measured,
    against 3.05 / 4.05 on the base.
  - `TestNP41ColumnHasNoNulls`: `decodeRow` is the oracle over six hand-built value
    shapes, plus constant allocations from 40 to 400 rows and the corrupt tag.
  - `TestNP41IndexBackfillMask`: five index shapes' written entries equal `indexEntry`
    over full rows, and the duplicate DETAIL still comes out right.
  - `TestNP41ForeignKeyValidationMask`: composite key, NULL skip, the exact dangling
    DETAIL.
  - `TestNP41MemGuardSingleFlight`: covers the four single-flight cases, and a shared
    runtime reading allocates exactly once.
  - `TestNP41NextValOCC`: values and SetVal; unknown sequence; refused from a DDL
    callback.
  - `TestNP41UpdateColSet`: widths 3, 64, 65, 80, the in-place path and index moves.
  - `TestNP41OrdByNamePastIDCap`.
  - `TestNP41TimestampLayoutPick`: 5,250 inputs against the old loop (value and error);
    every layout before a successful pick fails; 0 allocations on the common forms.
- **The base tree confirms the tests:** run there, the alloc, ordByName and NOT NULL tests
  fail; the equivalence tests (bytes, index entries, FK, NextVal) pass.
- **New `bench_np41_test.go`:** `DLAddColumnDefault10k`, `DLAddIdentity10k`,
  `DLSetNotNull10k`, `DLCreateIndex10k`, `DLAddForeignKey10k` (`benchDDL` fills a fresh
  10k-row table outside the timer), `DLNextValOCC`, `DLUpdateNoIndex`,
  `DLParseTimestamp/*`, `DLCheckMemoryParallel`. Also `BenchmarkAppendJSONB/deep`.

## Measurements

`git archive 0306bfd` into the scratchpad, with a `go.work` pointing at the btypedb clone
and the new benchmarks copied in. Base and head binaries were built once and run
alternately in two rounds of `-count=3` (Apple M3, p ≤ 0.05 unless marked ~):

| Benchmark | Time | Allocs/op |
|---|---:|---:|
| AppendJSONB/deep | 28.54 → 2.31 ms (−91.9%) | 0 → 40 |
| DLSetNotNull10k | −73.7% | 70,303 → 169 |
| DLAddForeignKey10k | −55.4% | 190.1k → 20.4k |
| DLCreateIndex10k | −20.0% | 90.9k → 30.9k |
| DLAddIdentity10k / DLAddColumnDefault10k | −19.5% / −15.4% | 40.2k / 30.4k → 20.4k |
| DLNextValOCC | 324 → 122 ns (−62.3%) | 13 → 6 |
| DLParseTimestamp date / T / zoneZ / space | −95% / −90% / −88% / −78% | 39 / 26 / 17 / 9 → 0 |
| DLParseTimestamp offset (+05:30) | −10.4% | 3 (same) |
| DLUpdateNoIndex / sql DLUpdateFKParent200 | −0.9% / ~ | −1 each |
| everything else (root, sql, pgwire) | ~ (sql −0.1% geomean) | same |

## Wire check

- **Setup:** bytdbd (working tree, `-sync never`) on 127.0.0.1:5439 and PG17
  (`bytdb-pg17` :55433), driven by a pgx v5.10.0 client running the same statements on
  both. All 42 checks are equal.
- **jsonb output:** simple, extended-text and binary formats; nested, array-heavy and
  200–400-level documents; a 2,000-level document PG17 accepts. bytdb alone also
  round-trips 2,000 and 9,000 levels against the expected text, in 2.5–3.0 ms for 9,000.
- **ADD COLUMN:** int, text and uuid defaults, and BY DEFAULT identity (key-order numbers,
  next draw 5001).
- **Constraints and indexes:**
  - SET NOT NULL refused, then allowed after the fill.
  - CREATE INDEX, both plain and DESC, used by queries; UNIQUE refused over duplicates
    (code and message).
  - UPDATE moving index entries.
  - ADD FOREIGN KEY: valid, and a composite dangling key.
- **UPDATE … RETURNING:** without indexes, both protocols.
- **Timestamps:** 19 timestamptz inputs, with errors compared by SQLSTATE.
- **Three diffs on the first run, all from the check itself:**
  - bytdb doesn't support `GENERATED ALWAYS` (pre-existing), so the check uses
    `BY DEFAULT`.
  - `::timestamp` is an instant in bytdb by design.
  - bytdb's range-error message carries the value as a field instead of quoting it
    (pre-existing).

## Decisions

- **The budget path for FormatJSONB, not an always-deferred renderer.** Deferring always
  would need heap bookkeeping on every reordered document. The budget keeps ordinary
  documents on the zero-allocation in-place path, and bounds the worst case at budget +
  one move per byte.
- **The `columnHasNoNulls` semantic change was kept and documented,** since it only
  affects value shapes nothing writes, and it now matches what any read returns.
- **`sqlSeqKey` and the sparse ID table were raised, not fixed,** to keep NP-41 to the
  plan's scope (N-121, N-122).

## Gotchas learned

- **`metrics.Read`'s argument always escapes** (the runtime function behind it has no
  body), so neither a stack array nor `[2]T` avoids the allocation. Only a long-lived
  buffer does.
- **Go 1.25+ stack-allocates small non-escaping `make([]T, n)` with non-constant `n`,**
  so replacing one with a bit set may measure nothing.
- **For an A/B on a benchmark whose untouched sibling also moves,** build head with the
  old file swapped in. Layout shifted an unchanged `append` benchmark by 2.6–3.5% here.
- **zsh's `rm -f dir/*.txt(N)` with `2>/dev/null`** still failed to expand inside a
  command chain. Use `find -delete` or check first.

## Commands

- **A/B script:** `/private/tmp/claude-501/s/219655476071/scratchpad/np41/ab.sh`, with
  `bin/`, `out/`, `out2/` (focused reruns) and `headold/` (head tree with the old
  renderer) next to it. The scratchpad may be cleared.
- **benchstat:**
  `GOFLAGS=-mod=mod go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e -table '' -row .name base=… head=…`.
  Use `-row .fullname` for sub-benchmarks.
- **Wire check client:**
  `/private/tmp/claude-501/s/219655476071/scratchpad/np41/verify/client/main.go`
  (`GOWORK=off go run .`, bytdbd on :5439, PG17 on :55433).
- **difftest:**
  `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 .`

## Next

Closed: None. Declined: None. Raised: N-121, N-122. Deferred: None.
Promoted: None. Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.

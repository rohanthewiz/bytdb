# N-061, N-064: RANGE offset frames on numeric and date keys

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. This is the third batch
of the unattended `/work-next-list` run. The run's triage is in
`2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. Both items
live in `sql/window.go` and went out in one commit (`5d58c49`). The list
update for them follows in `2167e2a`: the first script's end marker
matched N-062's Closed entry, so it raised before writing, and the
commit went out without the list.

## Design: an in_range test, not a threshold

**Before.** `rangeEdge` computed `key(n) ± off` once and binary-searched
the sorted non-NULL run against it. That cannot express Postgres's
special-value rules. For example, `+Infinity - 'Infinity'` is NaN, but
Postgres treats every key as within that distance.

**Now.** `rangeEdge` binary-searches an in_range predicate, set up as
nodeWindowAgg's update_frameheadpos and update_frametailpos set it:

| bound | sub | less |
|---|---|---|
| start, PRECEDING | true | false (key >= v - off) |
| start, FOLLOWING | false | false |
| end, PRECEDING | true | true (key <= v - off) |
| end, FOLLOWING | false | true |

Under DESC both flags flip. The test is monotone over the sorted run.
A start bound is false and then true, so its edge is the first row that
passes. An end bound is true and then false, so its edge is the first
row that fails: `sort.Search(…, in(key) != end)`. The NULL run stays
outside `[nnLo, nnHi)` as before.

`rangeTest` (a value type, so building one per row allocates nothing)
dispatches on the offset's type:

- **Decimal and float64.** These follow in_range_numeric_numeric and
  in_range_float8_float8:
  - When the base is NaN, only NaN keys are at it, and other keys pass
    only a `<=` test.
  - An infinite offset from the infinity on its own side admits every
    non-NaN key.
  - Otherwise the arithmetic is exact Decimal or IEEE, and a NaN key
    passes only a `>=` test.
- **Anything else** (integer, timestamp, interval). These compare
  against `rangeThreshold`'s saturating threshold, unchanged.

`rangeOffset` converts the offset to the key's family:

- A numeric key gets a Decimal, exact from an integer.
- A float8 key gets a float64.
- Timestamp, date and interval keys get an interval.
- A quoted offset reads as the key's type (`'Infinity'`).
- NaN, negative and `-Infinity` sizes are 22013.

**N-064's date key.** `newFramer` stores each date as its midnight
timestamp (`DateToTimestamp`), which is exactly what
in_range_date_interval does: date2timestamp on both sides, then the
timestamp version. The interval threshold path then needs no rounding;
the item's worry was about thresholds against day counts. `describe.go`
types a date key's `$n` offset as interval.

## Verification

- **The N-051 PG16 reference table.** Five frames over -Infinity, -1,
  0, 2.5, Infinity, NaN and NULL match cell for cell, on numeric and
  float8 keys, in `TestRangeFrameSpecialValues` and over the wire
  (`/verify`, both protocols).
- **Exactness.** 0.1's CURRENT ROW AND 0.2 FOLLOWING excludes
  0.30000000000000000001, which float math would let in.
- **Date tests.** 7 days, 36 hours each way, a calendar month (Jan 31
  → Feb 29), DESC, NULL and infinity keys, the integer and negative
  refusals, and Describe.
- **Corpus.** It gained 7 numeric/float8 cases and 2 date cases. They
  are unrun, because no Postgres is reachable here. bytdb's answers to
  them were derived by hand and match.
- **Benchmark.** `BenchmarkWindowRangeFrame` covers 50k rows with an
  int and a float8 key:
  - The first version returned closures and cost +4 allocations a row
    and about 5% on the int key.
  - The value-type version matches HEAD's allocations on int (1.88M
    per op) and has one fewer per row on float8 (1.78M vs 1.88M),
    because the float threshold is no longer boxed. Time is within
    noise: int 48.5–49.4 ms vs 47.7–47.9, float8 48.9 vs 50.3.
- **Suites and static checks.** `go test ./...` passes on root and
  pgwire. gofmt, vet and staticcheck are clean.
- **Test change.** `window_frame_test` now expects invalid integer
  input for `range 'x' preceding`, which is what Postgres gives. A
  `true` offset keeps the "must be numeric" case.

## Files

- New: `sql/window_range_special_test.go` (tests and the benchmark).
- Changed:
  - sql: `window.go`, `describe.go`, `window_frame_test.go`.
  - Corpus: `sql/difftest/corpus/80_numeric_special.sql`,
    `81_interval.sql`.
  - Docs and list: `docs/features.md`, `docs/gotchas.md` (the date-key
    row is gone), `ai_docs/todo/next-list.md`.

## Gotchas

- **Item end markers in Python edits.** An item's end marker is "the
  next ID's header". If that ID has already moved to Closed, `index()`
  finds it there, and `s[:i] + s[j:]` would delete half the file. Bound
  the search to the Open section. Commands chained with `;` still
  commit after the script fails.
- **Returned closures escape.** A closure returned from a helper always
  escapes to the heap. A closure passed straight to `sort.Search` does
  not.

## Next

Closed: N-061, N-064. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

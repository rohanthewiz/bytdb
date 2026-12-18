# Session: N-125, RANGE offset frame edges never move back

- **Session ID:** `b3f3b4e9-f334-4ceb-85d1-314039a3a30a`
- **Date:** 2026-12-17
- **Base:** `2ea3727` (N-156's session doc hashes). Origin had nothing new,
  checked at the start and again before committing.
- **Machine:** Apple M1 Pro. PG17 ran in a throwaway container
  (`postgres:17`, 17.11, on 127.0.0.1:55434, `--rm`, stopped at the end),
  never the :55433 app-pg.
- **Commits** (pushed to origin/main with `/sess-wrap`):
  - `78ef854`: the code, tests and corpus;
  - `3c462de`: the docs (`docs/gotchas.md`, `docs/features.md`);
  - this doc, with the next-list update.

The user pasted N-125, raised in NP-43's session with "decision needed":
under a calendar-month RANGE offset, Postgres never moves the frame head
back, but bytdb's exact per-row edge does. Follow Postgres, or keep the
SQL definition and list a gotcha? After the investigation below, the user
chose the recommended answer, **follow Postgres**.

## What Postgres does (PG 17.11, probed live)

Data at month ends with times of day, `b = 2^(id-1)` so a sum names its
frame's rows. `ts - '1 mon'` clamps: `03-29 22:00` → `02-29 22:00`, then
`03-30 00:00` → `02-29 00:00` (earlier, for a later key). Nine probes:

| frame | exact edge for the later row | PG17 |
|---|---|---|
| `'1 mon' preceding and current row` (head) | id 4 | keeps id 6 |
| `unbounded preceding and '1 mon' preceding` (tail) | after id 4 | keeps after id 6 |
| `current row and '1 mon' following` (tail, + side) | after id 4 | keeps after id 6 |
| `'1 mon' following and unbounded following` (head) | id 4 | keeps id 6 |
| DESC, PRECEDING head / FOLLOWING tail | moves back | stays |
| EXCLUDE CURRENT ROW, max/min/string_agg, first/last/nth_value | moves back | stays |

So **both edges are running maxima of the exact ones**, whatever the
direction, order, aggregate strategy or function. This matches the code
as recalled: `update_frameheadpos` / `update_frametailpos` resume from
the previous position and only advance. A web-fetch of Postgres master's
`nodeWindowAgg.c` (2026 copyright) confirmed `eval_windowaggregates`
still says "The frame head should never move backwards" and "The frame's
end is not supposed to move backwards, ever". The file got cut off before
the two functions themselves, and a direct curl was reset, so their RANGE
branches were not quoted verbatim. The btree in_range docs page 404'd
(`docs/17/btree-support-funcs.html`), so the in_range monotonicity
contract stays unverified. The code comment cites only the executor
comment.

Consequence: **NP-24's "start over when hi < done" had made bytdb's tail
differ from Postgres too.** Its pinned row 3 (`unbounded preceding and
'1 mon' preceding`) is 1 in PG17, not NULL. NP-24 had only made the
anchored path agree with bytdb's own recompute path. Nobody had checked
it against Postgres.

## Design

- **`framer.rangeEdges`** (`sql/window.go`) replaces the per-row
  `rangeEdge`. `newFramer` calls it once per partition for each RANGE
  offset bound, into reused `heads` / `tails` scratch slices. `bounds`
  reads `fr.heads[n]` / `fr.tails[n]`.
- **The algorithm is Postgres's walk**: each row's edge resumes at the
  previous row's and advances while `rt.in(key) == end` (the same
  predicate `sort.Search` used, negated). Over a per-row monotone test
  that equals `max(previous edge, exact edge)`. It is also O(rows) per
  partition (about two in_range tests a row) instead of log2(rows) a row.
- **NULL rows** keep their peer group's edges, folded into the running
  max. That's a no-op in both NULL placements: NULLs last start at
  `nnHi`, which no non-NULL walk passes; NULLs first come first and
  their edges (0, `nnLo`) are where the walk starts. Non-NULL rows walk
  from `max(p, nnLo)` and stop at `nnHi`.
- **The anchored path's restart** (`window_agg.go`, `hi < done`) stays
  as a guard and never fires now; its comment explains both. The
  mover's and the deque's rebuild-on-backward branches stay for the same
  reason. CLAUDE.md says to keep existing code unless sure.
- `sort` dropped out of `window.go`'s imports. The binary search lives
  on as the test oracle.

Alternative considered: a stateful running max inside `bounds`. Rejected
because `excluding` calls `segs(n)` and `bounds(n)` for the same row, so
a stateful max would depend on call order. Precomputing doesn't.

## Tests and verification

- `sql/n125_test.go`:
  - `TestN125RangeEdgesRunningMax`: 600 random partitions (int keys
    with ties and offsets 0/3/10; month-end timestamps with `1 mon` and
    `1 mon 1 day`), both orders, NULLs first or last, every
    PRECEDING/FOLLOWING pair. `rangeEdges` must equal the running max of
    `exactRangeEdge` (the old binary search, kept here). It also asserts
    that int partitions never stepped back and timestamp ones did.
  - `TestN125MonthRangeFramesMatchPostgres`: PG17's values for seven
    `sum` frames (each also through `np43Same`) and first/last/nth_value
    over `'1 mon' preceding and '1 mon' following`.
- `sql/np_phase3_test.go` (NP-24): row 3 now 1, with the reason.
  `sql/np43_window_test.go`: `TestNP43CalendarRangeMovesBack`'s comment
  updated (the data still pins strategy-vs-recompute agreement).
- New corpus file `sql/difftest/corpus/9z_range_frame_monotone.sql`, 13
  queries. Run before the fix, every one differed from PG17. After, the
  **whole corpus** matches PG17.
- Root and pgwire suites, `go vet`, gofmt, staticcheck v0.8.2 (CI's,
  built from the module cache; see memory) pass.
- `/verify`: bytdbd on :5439 against PG17, a pgx client running 16
  queries in simple and extended protocol plus 4 with `$n`-bound offsets
  (`'1 mon'` as text, int64 pairs): 36 checks, 0 differ.
- Benchmark, `BenchmarkWindowRangeFrame` (50k rows), n=6 against
  `2ea3727` in a scratch worktree:

  | key | time | B/op | allocs/op |
  |---|---|---|---|
  | int | 22.55 ms → 12.97 ms (-42.5%) | +3.5% | equal |
  | float | 21.78 ms → 12.46 ms (-42.8%) | +3.6% | equal |

  The bytes are the two edge slices (50k × 8 B each).

## Findings on the way

- **The DST case can't arise in bytdb.** Postgres's `timestamptz -
  '1 day'` steps back across a fall-back hour (01:15 EST is later than
  01:30 EDT, yet a day earlier it is the earlier local time). bytdb
  computes timestamptz in UTC whatever `TimeZone` says (gotchas), so day
  offsets are exact 24 h and never step back. The first corpus draft had
  a DST query that matched only by coincidence. It was dropped, and the
  corpus header explains why.
- **Tied NULL keys sort in each engine's own order**, so `first_value(id)`
  over a NULL peer group differed (PG picked 12, bytdb 11) though every
  sum matched. The corpus's value functions return `ts`, which reads NULL
  for every NULL peer.
- **N-157 (raised):** `aggregate ORDER BY is not implemented for window
  functions` goes out as XX000; PG17 sends 0A000. Same message both
  sides. `pgwire/errors.go` classifies by message and has no case for it.
- Docs: a fifth "Postgres-faithful" note in `docs/gotchas.md` (with the
  correlated-subquery / self-join workaround for the exact window) and
  a sentence in `docs/features.md`'s RANGE paragraph.

## Environment notes

- The repo-root `go.work` points at `../btypedb`, so a scratch worktree
  needs its own go.work (absolute paths) via `GOWORK=` for baseline
  benchmarks. `~/go/bin/staticcheck` is built with go1.24 and refuses
  the module. Both workarounds are saved to memory
  (`local-tooling-workarounds`).
- The bytdb CLI (`pgwire/cmd/bytdb`) applies `SET time zone` but still
  prints timestamptz as `+00`, as the gotcha says.

## Next

Closed: N-125. Declined: None. Raised: N-157. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.

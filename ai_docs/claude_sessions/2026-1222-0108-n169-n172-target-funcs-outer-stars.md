# Session: N-169 to N-172, functions in UPDATE ... FROM, SQLSTATE 21000, outer stars

- **Session ID:** `1159db17-c0b2-434c-af6f-7e5a1018d862`
- **Date:** 2026-12-22
- **Run:** second part of the `/work-next-list` run that began in
  `2026-1222-0059-n165-n168-moved-aggs-column-masks`: the four items that
  part raised. It goes on after this wrap with N-173 to N-175.

## What changed

**N-170** (`a102441`, `sql/subselect.go`, `pgwire/errors.go`). A scalar
subquery with a second row, and an upsert that meets one target row twice,
are 21000 (both were XX000). The first one's message is Postgres's now:
"more than one row returned by a subquery used as an expression".

**N-169** (`9ee57c4`, `sql/srf.go`). A function in `UPDATE ... FROM` or
`DELETE ... USING` reads the items to its left.

- `typer.typeFuncOver` holds the scope and lateral decision, moved out of
  `typer.core`; SELECT and `typeTargetFuncs` share it.
- `fromFuncScan.streamAt` hides the target table (`hidden`), which only a
  LATERAL body had before.
- A bare name the target has is refused (42P10) even where an item to the
  left has it too. I had assumed left would win; the probe showed Postgres
  refuses it, so the existing check stayed first. Inside a subquery bytdb
  still reads the left item (`@bytdb` in corpus 9b).
- `lateralRef` is gone. pgwire keeps the mapping of its message, because
  pgwire built against v0.27.0 can still receive it.

**N-171 and N-172** (`3e368bf`, `sql/typecheck.go`, `sql/srf.go`).

- `outerStars`: an enclosing query's `t.*` in a subquery's select list
  becomes plain references to t's columns.
- `typer.items` gives a star one type per column it expands to. It gave
  one unknown type for all of them, which also shifted the types after it
  against the other arms' in a set operation. `lateralShape` now reads the
  list by output column.
- With these, no shape is known that leaves an outer aggregate's level in
  doubt. The 0A000 refusal (`ExAgg.pinned`) stays as a guard, and the test
  that pinned it is now `TestOuterLevelAggregateAmbiguousName`. Three
  gotchas are gone from `docs/gotchas.md`.

## Evidence

- Tests: `TestTargetFromFuncReadsLeft`, `TestOuterStarAndSetOpShapes`, two
  rows in `TestSQLStateMapping`; two FuzzExec seeds; corpus 9b, 9m and 10,
  all against Postgres 17.
- Full root, sql, pgwire and corpus suites, vet, staticcheck v0.8.2, race
  on the related tests, FuzzExec 45 s: run on N-169 and N-170 together and
  on N-171/N-172. N-170 alone was also built and its related tests and the
  whole corpus run, since it is its own commit.
- `/verify` over pgx in three modes against PG17: N-169 93, and the four
  corpora this run touched 1143, no difference.

## Notes

- The corpus harness accepts an entry that fails on both sides, so a typo
  in a probe can hide. Two new entries had one (`select k, l.*` with `k`
  ambiguous). The verify client now reports such entries, and none are
  left in the four corpora. The harness itself was not changed.

## Next

Closed: N-169, N-170, N-171, N-172. Declined: None. Raised: N-173, N-174,
N-175. Deferred: None. Promoted: None. Moved: None. Updated: None. Full
list: `ai_docs/todo/next-list.md`.

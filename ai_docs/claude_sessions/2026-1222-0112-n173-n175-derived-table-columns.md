# Session: N-173 to N-175, derived tables' column types, lists and counts

- **Session ID:** `1159db17-c0b2-434c-af6f-7e5a1018d862`
- **Date:** 2026-12-22
- **Run:** last part of the `/work-next-list` run (earlier parts:
  `2026-1222-0059-n165-n168-moved-aggs-column-masks`,
  `2026-1222-0108-n169-n172-target-funcs-outer-stars`). Open is empty now.

## What changed

All in `d86b2f3`, one commit because the three change the same functions
(`sql/subselect.go`, `sql/views.go`, `sql/typecheck.go`, `sql/expr.go`).

- **N-173.** `select k, (select sum(e.k) from (select t.k) e) from t`
  failed with `sum requires a numeric column`. A deferred derived table is
  materialized with the shape its run reports, and a column that is only
  an outer reference has no type there, so `text`. The typing pass leaves
  the types it resolved in `CTE.colTypes`, and `materializeDeferred` uses
  them for a column that came out as `text`.
- **N-174.** A column list may rename only the first columns (`(select 1
  x, 2 y) e(a)` is a, y). A longer one is 42P10 with the alias or the WITH
  query named (`CTE.alias`, `cteColNames`, `cteDesc`). `vtabDesc` lost its
  rename argument.
- **N-175.** A wrong column count is 42601 in Postgres's words, for scalar,
  ARRAY, IN and ANY/ALL subqueries and set operations. Found with it: a
  subquery written as a star was refused even over one column (`k in
  (select * from ids)`), and `(select u.* ...)` failed on a column named
  `""`. `subNeedsExecutor` sends a star to the executor, except under
  EXISTS, which reads no column.

## Evidence

- Tests: `TestDeferredDerivedColumnTypes`, `TestPartialColumnList`,
  `TestSubqueryColumnCount`, five rows in `TestSQLStateMapping`, one
  FuzzExec seed; corpus 9m, 51 new entries against Postgres 17, two of them
  `@bytdb` (a scalar subquery over a star is named `?column?`).
- Root, sql, pgwire and corpus suites, race on the related tests, vet,
  staticcheck v0.8.2, FuzzExec 45 s (843K execs); `/verify` over pgx in
  three modes against PG17, 408, no difference.
- Allocations per run, start of the run vs its end, 12 statements: within
  one of each other, except a deferred derived table with an aggregate,
  1260 → 1108.
- pgwire still builds with `GOWORK=off` (no new exported API in the run).

## Notes for the next release

- v0.27.0 returns wrong answers with no error in two shapes, both fixed on
  main: a column read only by a derived table inside a subquery, where the
  scan is a UNION arm's, a WITH entry's or a subquery's own (N-167), and an
  aggregate around a derived table that holds another one reading an
  enclosing query (N-165).
- Error texts and codes clients may see change: 21000, 42601 and 42P10
  where XX000 was sent (N-170, N-174, N-175).

## Next

Closed: N-173, N-174, N-175. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

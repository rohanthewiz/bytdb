# Session: a wrong name in an expression is refused up front

- **Session ID:** `c3bbab69-4b9b-4ae0-9cac-84a527cf209f`
- **Date:** 2026-12-23
- **Continues:** `2026-1223-1507-n183-comma-target-join-scope`
- **Asked:** next list item N-184

## What changed

- A name that does not resolve fails when the statement is typed, before any row
  is read: `update a set y = nosuch` is 42703 on an empty table. That holds in
  every clause of every statement, at Describe and in EXPLAIN.
- The check already existed for subqueries (N-113). `typer.colRef`
  (`sql/outer_agg.go`) now applies it to every column the pass types, so the `inSub`
  counter, `subNameErr` and N-183's `unresolvedInConds` are gone.
- `tscope.resolve` (`sql/typecheck.go`) returns the type or the error from one
  search. It asks `claims` first, because a failed `scope.resolve` builds an error
  with its caller's line, and a correlated name fails in every scope it climbs.
- Queries that read a system catalog are still lenient, for the same reason as
  before: client tools name catalog columns bytdb lacks, in branches that never run.

## The same hole elsewhere, also closed

Found by comparing with Postgres; none of these were in the item.

- A statement with no FROM: `select case when true then 1 else nosuch end`,
  `select nosuch + 1 where false`.
- A function or `LATERAL` item in a subquery's FROM. Its error waited for a scan
  that is built only when a row reaches the subquery.
- A derived table with a `*` body in a subquery (`starPending` dropped the error).
- `INSERT ... VALUES` was typed with the target's columns in scope, so
  `values (1, case when true then 1 else id end)` ran.
- `generate_series(1, id)` with two `id`s to its left said the function does not
  exist. `refIn` now counts a name its scope claims, so it says ambiguous (42702).

One thing that was wrongly refused now runs. A derived table in a subquery whose
column is computed from an outer one, such as `coalesce(t.x, u.y)`, was typed as
text, so `d.k + 1` failed with 42883. The failed name now sends its body to be typed
against its real scopes.

## Worth a line in the next release's notes

- A statement with a wrong or ambiguous name in an expression ran while nothing
  evaluated it, and is refused now. That includes Postgres names bytdb does not
  have, such as `ctid is null` or a whole row, which already failed on the first row.
- A stored view with such a name fails when it is read, and only then, until
  `CREATE OR REPLACE VIEW` or `DROP VIEW`.

## Evidence

- 26,000 random statements through the old code, the new code and Postgres 17.11:
  1,826 that wrongly ran are refused, 7 wrongly refused run, and none that ran
  correctly changed. When a statement has two mistakes, each side may report a
  different one first.
- 16 still wrongly run. All are ungrouped columns read from a subquery (42803), a
  divergence `docs/gotchas.md` lists.
- Point reads, a 10-key IN list and a correlated IN: within 2% of the old code, with
  the same or fewer allocations.
- A database written by the old server, with three views that name wrong columns,
  opened with the new one. The views fail when read and can be replaced or dropped;
  CHECKs, other views and the catalogs work.
- `sql/n184_test.go`; corpus 9zf; root, sql, pgwire, stdlib, replicate, corpus and
  book suites; vet and staticcheck on `sql`; pgx over the wire in both protocols,
  with bound parameters.
- The fuzzer was a throwaway and is not in the repo.

## Notes for next time

- The corpus expects Postgres's own `public` schema (oid 2200). A probe that drops
  and recreates it on the same server makes `84_bit` and `95_regtypes` fail, so give
  a probe its own database.
- The suites are mostly waiting, not computing. As prebuilt test binaries
  (`go test -c`) cut into shards by `-test.run`, `sql` takes about 30s, not 50s. The
  floor for the root suite is `TestCrashPointAtomicity`, about 70s alone.

## Next

Closed: N-184. Declined: None. Raised: N-185. Deferred: None. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.

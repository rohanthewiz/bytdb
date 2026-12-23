# Session: a USING column beside the same name

- **Session ID:** `c3bbab69-4b9b-4ae0-9cac-84a527cf209f`
- **Date:** 2026-12-23
- **Continues:** `2026-1222-1627-n177-n179-n182-error-details-check-names`
- **Asked:** next list item N-181, which that session left for the user

## What changed

- A bare `USING` column is ambiguous (42702) when a table the `USING` did not
  join has a column of that name too, as in Postgres:
  `select x from a join b using (x) join c on c.id = a.id`, where c has an x.
  It used to read a's x.
- `scope.resolve` (`sql/join.go`) has no case for merged columns now. Each join
  hides its right-hand copy (`hides`), so a merged column is one candidate and is
  counted like any other. `mergedCol` is gone, and the merge list became one map
  from the right-hand ordinal to the left-hand one.

## Was it worth refusing statements that ran?

Yes: they read one of two different columns with no sign of which.

- 6,000 random join statements ran against Postgres 17 before and after, from one
  seed. The 369 that bytdb ran and Postgres calls ambiguous are refused now. The
  390 both accept still agree, and none Postgres accepts is newly refused.
- No bytdb app on this machine has such a join.
- Views are stored as text, so a database may hold one that relied on this. It
  fails when read (as does a view built on it) with "ambiguous; qualify it". The
  catalog, its tables and other views work, and `CREATE OR REPLACE VIEW` or
  `DROP VIEW` repairs it. **Worth a line in the next release's notes.**

## Found on the way

- A comma item and an UPDATE or DELETE target count as the left side of a later
  join (N-183). Valid statements are refused, and some that Postgres refuses run.
  Six of the 6,000 statements hit the first kind, before and after this change.

## Evidence

- `sql/n181_test.go`: 17 refused forms, 6 that keep one meaning, and the stored
  view. The refused forms run on the old code. Corpus 9zc: the `@todo` became 11
  refused and 3 accepted cases.
- root, sql, pgwire, stdlib, replicate, corpus (PG 17.11) and book suites; vet and
  staticcheck on `sql`. The race detector was not run.
- Over the wire with pgx: a server built from `39f4703` made the view, and the
  new server opened the same database (extended protocol). The corpus covers the
  simple protocol.
- The fuzzer was a throwaway and is not in the repo.

## Next

Closed: N-181. Declined: None. Raised: N-183. Deferred: None. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.

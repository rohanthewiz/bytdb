# Session: error details once, strict docs build, CHECK names

- **Session ID:** `04951830-3397-49cb-9cad-a3bc4f5b398b`
- **Date:** 2026-12-22
- **Continues:** `2026-1222-1617-n176-n180-nested-joins-psql18` (same session)
- **Asked:** `/work-next-list` (second batch: N-177, N-179, and N-182, which
  the first batch raised)

## What changed

- `1529aaf` (N-177): `bytdb.ErrText` and the wire's DETAIL drop an exact repeat
  of a key and value. The error keeps every field for loggers. A value too long
  for `varchar(n)` is 22001 now; it went out as XX000.
- `f36f5be` (N-179): the link in `docs/stdlib.md` points at the README on
  GitHub, so `mkdocs build --strict` passes.
- `9087960` (N-182): an unnamed CHECK is named after the one column its
  expression reads, else `table_check`, wherever it was written.

## Decisions

- **Repeats are dropped where the text is rendered**, not where wrappers add
  fields: about 55 wrappers add the table, and most errors need it. The wire
  server has its own copy of the check, because a shared helper would be new
  root API that pgwire's released pin lacks.
- **N-182 was done, N-181 was not.** N-182 changes only names generated from now
  on. N-181 would refuse queries that run today, which is the user's call.
- Three tests had the old CHECK names written in. Each new name was checked
  against Postgres 17 before the test changed.

## Evidence

- root, sql (race, in four parallel parts), pgwire, stdlib, replicate, corpus
  (9ze is new) and book suites; vet, staticcheck; psql over the wire.
- CI on `e25155e` had failed only because GitHub assigned no macOS runner.

## Next

Closed: N-177, N-179, N-182. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

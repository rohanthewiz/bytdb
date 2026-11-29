# N-071 and the run's wrap-up

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. This is the last batch
of the unattended `/work-next-list` run of 2026-11-28/29. It holds
N-071 (`3562b45`) and a summary of the whole run. Earlier batches:
`2026-1128-2124-…` (N-070, N-057, N-058), `2026-1128-2347-…` (N-062,
N-066), `2026-1129-0003-…` (N-061, N-064), `2026-1129-0010-…` (N-063
part, N-067) and `2026-1129-0021-…` (N-068, N-069 part).

## N-071: WITH bodies take any query

`withStmt` required the SELECT keyword before a CTE body. It now parses
the body with `queryExpr`, the entry derived tables use, which takes
SELECT, VALUES, and a parenthesized query with its own ORDER BY or
LIMIT. Types resolve across VALUES rows as N-070 made them (`(1, 'a'),
(2.5, 'b')` is numeric, text).

Tests: `sql/with_values_test.go` covers rows, columns, types and
Describe for five shapes. Two difftest cases are in
`10_subqueries.sql`. A wire check was run, and `go test ./...` passes.

**Raised N-075.** Unaliased aggregate columns are named `fn(arg)`
(`sum(id)`, `count(*)`), where Postgres names them `sum` and `count`.
The code does this on purpose (`aggQuery.resultCols`), and changing it
would break callers that read `count(*)` by name. The question is
written into the item for the user.

## The run as a whole

- **Closed (12):** N-070, N-057, N-058, N-062, N-066, N-061, N-064,
  N-067, N-068, N-071, plus two partials:
  - N-063: the generated-names half is done.
  - N-069: IntervalStyle and to_char are done.
- **Left open with a question for the user:**
  - **N-063:** truncating *written* identifiers would strand existing
    objects whose names are over 63 bytes.
  - **N-069:** Postgres 17's `'infinity'::interval` vs the PG16 target.
  - **N-065:** EXTRACT → numeric changes the Go type embedded callers
    read. This is the same trade the user declined for `round(int)` in
    N-052.
  - **N-075:** aggregate column names.
- **Not started:**
  - **N-055 (atlas inspection).** It needs the atlas queries (not in
    the module cache), set-returning functions in the select list,
    row-value comparison, `jsonb_object_agg`, `regnamespace` casts,
    int2vector subscripts and several catalogs. That's several
    sessions' work, and no consumer has asked. A Roadmap candidate.
  - **N-072 (declared INT width).** It needs a column-descriptor
    format change, which deserves a session of its own.
  - **N-073 (class-23 DETAIL wording).** Small to medium, and open.
  - **N-074 (regexp_* functions).** RE2 vs ARE, and SRFs.
  - **N-033 (Validate).** A hand check on a Windows terminal.
- **Raised (7):** N-071 (closed in the same run), N-072, N-073, N-074,
  N-075.

## Gotchas for the next session

- **No Postgres on this machine.** Every new difftest case (about 50
  across 9 corpus files) is unrun against PG16. The next run with
  `BYTDB_DIFF_PG_URL` set should take them first.
- **pgwire needs the next release.** pgwire now uses unreleased bytdb
  API (N-069's `Session.IntervalStyle` and `interval.Style`), and
  N-062/N-066 changed root-package errors. A `GOWORK=off` pgwire build
  needs the next lockstep release.
- **Hand-computed expectations went wrong four times** (sql_standard's
  `+0-0`, the `fkey` overhead, `-1 | x`, frame counts). Each time the
  code had followed the C source and the test caught the arithmetic.
  Derive expected values from Postgres's source or regression output,
  not by hand.

## Files

- New: `sql/with_values_test.go`.
- Changed: `sql/parser.go`, `sql/difftest/corpus/10_subqueries.sql`,
  `ai_docs/todo/next-list.md`.

## Next

Closed: N-071. Declined: None. Raised: N-075. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

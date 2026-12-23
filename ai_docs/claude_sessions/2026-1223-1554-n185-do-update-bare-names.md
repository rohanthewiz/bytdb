# Session: bare names in DO UPDATE are a bytdb extension

- **Session ID:** `c3bbab69-4b9b-4ae0-9cac-84a527cf209f`
- **Date:** 2026-12-23
- **Continues:** `2026-1223-1545-n184-expression-names-up-front`
- **Asked:** for N-185, keep the behavior and document it as an extension

## What changed

- Nothing in how bytdb runs. In `ON CONFLICT DO UPDATE SET n = n + 1` a bare name
  still reads the existing row, and so does one in the clause's `WHERE`.
- The docs no longer say Postgres does the same. It refuses the name as ambiguous
  (42702), because `excluded` has the column too. Corrected: `README.md`,
  `docs/features.md`, and comments in `sql/parser.go`, `sql/ast.go` and `sql/sql.go`.
- `docs/gotchas.md` lists the difference, with the form that runs on both:
  `SET n = t.n + 1`.

## Found on the way

- The extension stops at a subquery. In `SET y = (SELECT y + 1)` the bare `y` is
  ambiguous in bytdb as in Postgres, since `qualifyExprCols` leaves subqueries as
  written. The docs say so, and a test pins it.
- `INSERT INTO t AS q ...` is a syntax error in bytdb and works in Postgres. Not
  raised as an item.

## Evidence

- Ten `DO UPDATE` statements compared with Postgres 17.11.
- Corpus 9zf has the two shapes marked `@bytdb`, so the run fails if bytdb and
  Postgres ever agree on them. Their queries give no row, which keeps the tables the
  same on both sides.
- `sql/n184_test.go` covers `SET`, `WHERE` and the subquery case. The sql, pgwire,
  corpus and book suites pass, and vet and staticcheck on `sql`.

## Next

Closed: N-185. Declined: None. Raised: None. Deferred: None. Promoted: None.
Moved: None. Updated: None. Full list: `ai_docs/todo/next-list.md`.

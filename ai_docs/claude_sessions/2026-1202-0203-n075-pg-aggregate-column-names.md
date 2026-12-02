# N-075: aggregate columns take Postgres's names

Session: `63696967-5e56-4036-bb37-8a91c9fd9150`. One item: the user
pasted N-075 from the Next list. An unaliased aggregate over a column
or `*` was named `fn(arg)` (`count(*)`, `sum(id)`); Postgres names it
after the function alone (`count`, `sum`). The item asked the user to
choose between switching and keeping the old names with a note in
docs/gotchas.md.

## Decision (user)

**Switch to Postgres's names.** The case for switching:

- Only one path used `fn(arg)`: `aggQuery.resultCols` (`sql/agg.go`).
  Every other aggregate path already used the bare name: an aggregate
  over an expression (`exprName`), a DISTINCT aggregate, and a window
  aggregate (`fnName`, `sql/window.go:160`). So `sum(id)` and
  `sum(id+0)` came back under different names, which was inconsistent
  even without comparing to Postgres.
- Nothing outside the tests depended on the old names: five test
  assertions, and no docs.
- The cost is a pre-1.0 behaviour change. Callers that read `count(*)`
  or `sum(x)` by name break, so the next release notes need a line on
  it.

## Change

- `sql/agg.go` `resultCols`: `name = it.Agg.name()`. The comment gives
  the Postgres rule (FigureColname), explains why the paths now agree,
  and notes that two aggregates of one function share a name
  (`min, min`) and `AS` tells them apart.
- `EXPLAIN` keeps writing `count(*)` in its plan text
  (`sql/explain.go:779`). That is expression rendering, not a column
  name, and Postgres's `Output:` lines do the same.
- **Views:** a stored view rebuilds its columns from its SQL at query
  time (`materializeView` → `vtabDesc(res.Cols)`). No column names are
  stored, so there is nothing to migrate. A view over `count(*)` now
  has a column named `count`.

## Tests

- New `sql/agg_names_test.go` (`TestAggregateColumnNames`) checks each
  case, both executed and through Describe:
  - `count(*)`, the five plain aggregates, and GROUP BY with an
    aggregate.
  - `sum(age)` beside `sum(age+0)`, `count(distinct …)` and
    `sum() over ()`.
  - `min, min` sharing a name, and AS winning.
  - `string_agg` and `array_agg`.
  - A subquery in FROM and a view read by the new name `count`.
  - `select *` over `min, min` works, and `s.min` is an ambiguous
    reference.
- Five older assertions now expect the bare names: `sql/sql_test.go`
  (3), `sql/describe_test.go`, and `sql/srf_test.go`. The
  `count(distinct v)` case had already expected `count`, a sign of the
  same mismatch.
- `go test ./...` passes in the root module, and pgwire's suite passes.
- `/verify`: bytdbd plus a pgx client sent each case over both the
  simple and extended protocols (with a bound `$1` for the Describe
  path). Every column was named as in PG17.

## Found along the way (checked live against `bytdb-pg17`)

- **ORDER BY resolves only explicit `AS` aliases.** The name a column
  gets without one doesn't resolve. `order by upper`,
  `order by "?column?"`, `order by sum` (over `sum(age+0)`) and now
  `order by count` all fail with `column "…" does not exist`, while
  PG17 sorts by the output column. Two outputs with the same name give
  PG's `42702 ORDER BY "min" is ambiguous`. This bug is older than
  N-075; raised as N-085.
- **CREATE VIEW accepts duplicate output column names**
  (`select min(age), min(name)`). PG17 refuses with 42701 `column "min"
  specified more than once`. Subqueries in FROM and CTEs already match
  PG. This bug is older than N-075 too (`sum(a+1), sum(b+1)`), but the
  rename makes it easier to hit. Raised as N-086. Only CREATE VIEW
  should check, because existing stored views must keep opening.

## Release note line (for the next tag)

An unaliased aggregate over a column or `*` is now named after its
function alone, as in Postgres: `count(*)` → `count`, `sum(id)` →
`sum`. Read such columns by the new name, or alias them with `AS`.

## Next

Closed: N-075. Declined: None. Raised: N-085, N-086.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.

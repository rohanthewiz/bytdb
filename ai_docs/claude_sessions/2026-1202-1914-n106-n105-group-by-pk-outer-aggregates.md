# N-106 GROUP BY a primary key; N-105 correlated aggregate arguments

Session: `1323e9e6-6040-489b-a761-957e15c02359`. A `/work-next-list` run
over the Open section. Triage: N-106, N-105, N-100, N-103 and N-104 are
doable. N-081 is the user's call (whether to advertise `server_version`
17), and N-033 (Validate) needs a Windows terminal. This doc covers the
first batch: N-106 (code commit `ecb4db4`) and N-105, part (`d4a02d1`).

## N-106: GROUP BY a primary key makes the table's other columns readable

`select u.id, u.name, count(o.oid) from u join o on o.uid = u.id group by
u.id` failed with `column "u.name" must appear in the GROUP BY clause`.
Postgres 17 answers it.

### Semantics, probed on `bytdb-pg17`

Postgres's `check_functional_grouping`:

- Only a **stored table's PRIMARY KEY** counts. A UNIQUE column does not,
  and neither does a view, CTE or derived table.
- Every key column must be a GROUP BY key **by itself**. `group by id+0`
  does not count, and part of a composite key does not count.
- A key equal through a join counts only for **its own table**: `group by
  o.uid` with `o.uid = u.id` leaves `u.name` ungrouped.
- The side of an outer join does not matter. A NULL-extended group reads
  NULL.
- HAVING, ORDER BY, windows over the groups and a subquery's outer
  reference (N-102's `colKeys`) all read the dependent columns.
- `select u.*, count(...) group by u.id` works in Postgres. bytdb still
  refuses any `*` in an aggregate query, so this was raised as **N-107**
  (the ActiveRecord shape).

### Design

- `resolveAgg` records `aggQuery.grouping` (the number of written keys),
  then `addDependentKeys` appends an `aggKey` for every other column of
  each stored table (`rows == nil && fn == nil`, `PKCols` non-empty)
  whose whole key is grouped. `txt` comes from `exprKey` (`c<ord>`), so
  `rewrite` matches the column however it is spelled, and `colKeys`
  maps it for subqueries.
- Dependent keys come **after** the written keys, so `exGroupRef`
  indexes and the row-mode group row layout `[keys | accs | ...]` keep
  working, with the accumulator offset `len(q.keys)` covering them.
- `aggScanGroups` hashes only `keyVals[:q.grouping]`. Equal primary keys
  are one table row, so the extra values cannot split a group. The
  dependent values are filled only when a group is created (the
  group's first row).
- EXPLAIN's Group Key lists only the written keys, as Postgres does.
- A `dep bool` on aggKey was tried and dropped, because `grouping`
  already carries the distinction.

### Checks

`sql/group_pk_test.go` (19 value shapes, 7 errors, EXPLAIN); new corpus
`9h_group_by_primary_key.sql`, matched against PG17 (the two `@todo
N-106` lines in `9g` now pass as plain queries); FuzzExec seeds; full
root, pgwire and difftest suites; `/verify` 23/23 in simple and extended
modes. `docs/features.md` has a paragraph under Aggregates.

## N-105 (part): correlated aggregate arguments

While probing N-105 a wider gap turned up. **Any** aggregate in a
correlated subquery whose argument mentioned an outer column failed
with "no such table in FROM", for example `(select sum(t2.y * t.k) from
t2)`, `filter (where t2.x = t.x)`, `string_agg(y::text, t.k::text)` and
`array_agg(y order by y * t.k)`. Postgres answers all of them. The
aggregate rewriter keyed (`exprKey`) and typed (`exprType`) the argument
against the subquery's scope alone. Evaluation already reached outer
columns through the env chain.

### Fix

- `scope.outers` holds the enclosing queries' scopes, innermost first.
  `setOuter(d.outer)` sets them, along with `correlated`, in
  `execSelectAgg` and, newly, in `execSelectAggWindow`. That path had
  never marked its scope correlated, so `(select count(*) over () + t.k
  from t2 group by x)` failed too. A stash check confirmed it failed
  before the change.
- `scope.claims` / `resolveOuter` / `resolveIn` look outward only for a
  name the inner scope does not claim. An ambiguous local name stays an
  error. (`lookupVal` at evaluation is looser: it falls through on any
  error. That behavior predates this work and was left alone.)
- `writeExprKey` renders an outer column as `o<lvl>.<ord>`, and
  `exprType` types it from that scope.

### Outer-only aggregates: refused, rest to Roadmap

Postgres gives an aggregate whose columns are **all** outer to the
outer query. It is computed per group there and can even turn a
non-aggregate outer query into an aggregate one (`select (select
sum(t.n)) from t` returns one row, 60). bytdb now refuses it with
`an aggregate whose arguments are all outer-query columns is not
supported` (0A000 in pgwire), from `aggQuery.outerOnly` (args, ORDER BY,
FILTER; the walk stops at a nested subquery) and from the reduced scalar
runner's plain aggregate item (`runScalarSub`). This matters because,
with outer refs now keyed, such a call would otherwise **fold a
constant over the subquery's rows**, a silent wrong answer.

The rest of N-105 moved to **Roadmap**. It needs a subquery-AST walker
with scopes for every nested Select (resolveAgg has no table lookup
today), substitution through a cloned AST that also covers the legacy
`SelectItem.Agg` and HAVING `Pred` forms, and a dispatch change in
`runSelectCore`. That is a large change for a form nobody has asked
for. The design notes are in the item.

### Checks

`sql/corr_agg_test.go` (15 values, 7 refusals plus the ambiguity
case); new corpus `9i_correlated_aggregate_args.sql` (array_agg line
`@notype`, since bytdb's array_agg is text[]; two `@todo N-105`
lines); pgwire `errors.go` and `errors_state_test.go`; FuzzExec seeds
and a 45 s run; full root, pgwire and difftest suites; `/verify` 17/17.
Docs: `docs/features.md` (correlated aggregate arguments) and
`docs/gotchas.md` (outer-only aggregates refused, and the workaround).

## Things worth knowing next time

- Probe harness: `sql/zz_probe_test.go` (reads `PROBE_SQL`, prints rows
  or errors) and `sql/zz_probe2_test.go` are listed in
  `.git/info/exclude`, so they never get committed. Feed the same file
  to `docker exec -i bytdb-pg17 psql -X -q -A -F ' | ' -U postgres`.
- An item that names one shape can hide a wider gap. Probe the
  neighbours: N-105's real payoff was the correlated-argument case.
- Once outer references key successfully, check for constant-folding
  wrong answers. Any aggregate that "resolves" now may be computed at
  the wrong level.

## Next

Closed: N-106. Declined: None. Raised: N-107.
Deferred: N-105 (part done; rest → Roadmap). Promoted: None. Moved: None.
Updated: N-105. Full list: `ai_docs/todo/next-list.md`.

# N-102: subqueries in an aggregate query read the grouped columns

Session: `fe80ecde-fed0-4ba1-a822-1f58662dff84`. This session did N-102,
raised by N-083 (`2026-1202-1516-n083-srf-grouped-nested`). A subquery in
an aggregate query's select list, HAVING or ORDER BY could not read the
enclosing query's columns at all: `select x, (select count(*) from t t2
where t2.x = t.x) from t group by x` failed with "column is not yet
available here". It now answers 1 2 | 2 1 | 3 1, as Postgres 17 does.
Code commit `fb0fe32`.

## Semantics, probed on `bytdb-pg17` first

Postgres's `check_ungrouped_columns_walker` (parse_agg.c), confirmed by
probing 21 + 11 shapes:

- Inside a subquery, an outer reference to the aggregate query's column
  is allowed only when that column is a **plain-column** GROUP BY key.
  Every row of the group shares its value. An expression key does not
  count (`group by x+1` and `(select t.x)` gives 42803), and neither does
  a USING merge's right copy (`join t2 using (x) group by x` and
  `(select t2.x)` gives 42803).
- Any other column is `subquery uses ungrouped column "t.n" from outer
  query` (42803). The name is the FROM item's alias, a dot and the column,
  however the query spelled it (`(select n from t2)` still says `"t.n"`).
  The top-level error uses the same form: `column "t.n" must appear in
  the GROUP BY clause or be used in an aggregate function`.
- With no GROUP BY there is one group and nothing is grouped:
  `select count(*), (select t.x) from t` gives 42803.
- Postgres raises all of these **at parse time**, so a reference that
  never evaluates fails too. bytdb raises them at evaluation (see Design).
- A grouped primary key makes the rest of its table's columns readable
  (functional dependency). bytdb lacks this at the top level as well, so
  it is raised as N-106.
- An aggregate whose arguments are all outer columns (`(select
  sum(t.n))`) belongs to the outer query. Raised as N-105.

## Design

The item proposed giving the group phase a synthetic row. A key map came
out simpler and covers both group phases:

- `aggQuery.colKeys()` (agg.go) maps each FROM-scope ordinal to the GROUP
  BY key whose `aggKey.ord` is that column, or -1.
- `aggScanGroups` ends by setting `env.gkeys = q.colKeys()` next to its
  existing `env.row = nil`. Both group phases (`execSelectAgg`,
  `execSelectAggWindow`) start from it, and neither evaluates scan-time
  expressions afterwards. During the scan, gkeys is nil, so subqueries in
  aggregate arguments and GROUP BY expressions still read the input row.
- `exEnv.lookupVal` (expr.go): when a scope in the chain resolves the
  name and has `gkeys`, the read goes to `exEnv.groupColVal(ord)`. A key
  of -1 is 42803. Otherwise the value comes from `env.grp.keyVals[k]` in
  the plain phase, or from `env.row[k]` in the window-over-groups phase
  (rowMode). There the group row is `[keys… | accumulators… | window SRF
  inputs…]`, so the key prefix is in key order.
- The aggregate query's own expressions never reach this path: `rewrite`
  already turned every column into a key or accumulator reference, or
  into an error. The only reader is a subquery's outer reference. The
  correlated-subquery template binding (`corrsub.go` `subPrep.bind`) uses
  `lookupVal` too. When a bind fails, it falls back to untemplated
  preparation, and the error surfaces from the Cond leaf. The Q2 shape
  (`where g2.x = gs.n`) tests exactly that.
- `scope.qualName(ord)` (join.go) builds `alias.column` for both
  messages.

**Why it raises at evaluation, not statically:** a static check would
have to resolve every column inside every nested subquery against that
subquery's own FROM (CTEs, derived tables, UNION arms, LATERAL). The only
existing walker, `subqueryLocalOnly` (subcache.go), is default-deny,
which is right for memoization and wrong for raising errors. The
evaluation-time check matches the rest of bytdb, where a name resolves
only when it evaluates (the expr.go header). The cost is the one
divergence: a reference that never evaluates does not fail. It is
documented in `docs/gotchas.md` and pinned `@bytdb` in the corpus.

## Silent wrong answers found and fixed

The window-over-groups path set `env.row` to the group row while
`env.sc` stayed the FROM scope. A subquery's outer reference therefore
indexed the group row by **FROM ordinal**:

- `select n, count(*), sum(x), (select t.n), row_number() over () from t
  group by n` read `n`'s ordinal 1, which is the count: 1 1 1 1 instead
  of 10 20 30 NULL.
- `select n, count(*), (select t.x), row_number() over () ... group by n`
  read ordinal 0 (the key `n`) for the ungrouped `t.x`, where Postgres
  raises 42803.
- Reads of a first-column key worked by coincidence (the N-101
  window-ORDER-BY subquery case did).

gkeys covers this path as well, since every window helper copies the env
(`re := *env`).

## Other changes

- **pgwire**: `column "…" must appear in the GROUP BY clause …` used to
  go out as **XX000**. I checked this against the HEAD build with a
  throwaway test. Both grouping messages now map to 42803 (errors.go,
  with table cases in errors_state_test.go).
- **Top-level message** is now table-qualified, matching Postgres
  (`"users.age"`). Three pinned strings in `window_group_test.go`
  changed.
- **difftest**: `-- @todo` accepted only `D-xx` (deep-look plan IDs).
  It now also takes `N-xxx`, which is where open work has been tracked
  since that plan finished (corpus.go doc, parser, and a malformed-ID
  case in corpus_test.go).

## Tests and checks

- New `sql/group_subquery_test.go`: 15 value shapes and 10 error shapes,
  with the PG17 answers, plus the top-level message.
- New corpus `sql/difftest/corpus/9g_grouped_subquery.sql`: 21 value
  queries and 11 `@error 42803` queries, matched against PG17 with column
  names. It also holds the `@bytdb` divergence and three `@todo` lines
  (N-106 ×2, N-105).
- FuzzExec: two N-102 seeds. A 60 s run was clean (2.5M execs).
- Full `go test ./...` (root), `pgwire/...` and the whole difftest corpus
  against `bytdb-pg17` (:55433) all pass.
- `/verify`: bytdbd built from the working tree, driven by pgx in simple
  and extended (`$n`) modes, 14/14 checks. Values matched, the 42803
  codes and messages matched, and the connection stayed usable after the
  errors.

## Docs

- `docs/features.md`: a paragraph under correlated subqueries (grouped
  columns readable, 42803 otherwise).
- `docs/gotchas.md`: a divergence bullet (errors at evaluation, not at
  parse).

## Things worth knowing next time

- The LSP diagnostics in this workspace are stale. They flag
  `bytdb.JSONB`, `ExIndex.Kind`, `srfLevels` and others as undefined.
  `go build ./...` is the judge.
- Quick bytdb-vs-PG probing: drop a throwaway `sql/zz_probe_test.go`
  that reads statements from a file (`PROBE_SQL`) and prints rows or
  errors, and feed the same file to `docker exec -i bytdb-pg17 psql -X
  -q -A -F ' | '`. bytdb needs a primary key on every table, so give the
  probe tables keys on both sides. Delete the probe file before
  committing.
- The window-over-groups path (aggQuery.rowMode) is where FROM-ordinal
  and group-row-ordinal reads can be confused. Anything new that reads
  `env.row` by a scope ordinal there is suspect.
- N-106 (PK functional dependency) is the natural next step here: the
  same `colKeys`/`rewrite` pair would carry the dependent columns.

## Next

Closed: N-102. Declined: None. Raised: N-105, N-106.
Deferred: None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.

# N-103 correlated derived tables, N-104 window functions; run wrap-up

Session: `1323e9e6-6040-489b-a761-957e15c02359`. This is the third and
last batch of the `/work-next-list` run that wrote
`2026-1202-1914-n106-n105-group-by-pk-outer-aggregates` and
`2026-1202-1930-n107-n108-n100-stars-jsonb-range`. It covers N-103
(`f9dc57f`) and N-104 (`490d243`). Open now holds only N-081, which is
the user's call.

## N-103: a derived table inside a subquery reads the outer query

`select x, (select count(*) from (select t2.n from t t2 where t2.x = t.x)
s) from t` failed with "no such table in FROM". The cause: derived tables
hoist to statement-level CTEs at parse (`*derived*N`), and those
materialize once in `execSelectWith`, before any outer row exists. The
error came from there, so even `... from t where false` failed.

### Design: defer on failure

A static correlation check would need scopes for every nested Select. A
default-deny check would push uncorrelated derived tables (the common,
fast case) onto a per-row path. Instead, each CTE is tried eagerly and
deferred only if that fails:

- **Parser**: `parser.subSelect()` wraps the four expression-subquery
  sites (scalar, IN, ANY/ALL, ARRAY/EXISTS-as-call) and counts
  `subDepth`. Hoisted CTEs (derived tables, set-op `wrapDerived`, and
  written WITH entries) get `CTE.InSub = subDepth > 0`.
- **execSelectWith**: if an InSub CTE's eager materialization fails, it
  is stored as `vtab{deferred: cte}` and the run continues. Any error
  defers, not only resolution errors. This matches Postgres, which runs
  a subquery's FROM only when the subquery runs. A real error (a missing
  column) surfaces when the subquery runs. lookup returns no table for a
  deferred vtab (desc nil), so a path that skips materialization reports
  "no such table".
- **runSubSelect** → `DB.withDeferred(env, sel)`: clones `vtabs` for
  this run, then materializes the deferred CTEs that sel's FROM (and its
  UNION arms) name. A deferred CTE whose body names another deferred one
  materializes that one first (`materializeDeferred`), using the same
  env. A derived table sees the queries around the FROM it sits in, not
  that FROM.
- **subNeedsExecutor(d, sel, kind)** sends any subquery that names a
  deferred CTE to the full executor. The reduced runners can't
  materialize.
- **deferredBody**: the statement's typing pass typed the hoisted body
  without the outer scope. `abs(t2.n - t.n)` failed with "function abs()
  does not exist", because the outer column had no type. So the typer
  keeps the bound, untyped body as `CTE.Untyped`, and deferredBody types
  it at materialization against `typerScopes(env)` (the env chain's
  scopes). It then decorrelates the body as a subquery body
  (`decorrelateSelect`), which lowers predicates naming outer columns to
  Cond leaves; without that the planner tried to bind `t2.x = t.x`
  statically. The result is cached per statement in `subMemo.bodies`,
  keyed by the untyped body.
- **decorrelatedBody/decorrelateSelect** now take the DB whose lookup
  the subquery runs on. Otherwise the deferred vtab's shape was invisible,
  the scope build failed, and the body was cached undecorrelated.
- **Typer**: an InSub CTE that fails to type, or whose shape describe
  can't derive, goes to `typer.pending`. `typer.core` calls
  `typePending(s.From, outer)` before building a core's scope. It types
  the body with the core's outer scope and registers a shape from
  `aggOutputNames` and the types `sel` returns. That makes Describe say
  bigint for `sum(s.y)` rather than text.
- **staticWith** (Describe, EXPLAIN): an InSub CTE whose shape can't be
  described is skipped instead of failing. Extended-protocol `/verify`
  caught this: Describe failed while Exec worked.

The remaining difference: Postgres never computes a derived-table column
nothing reads (`count(*)` over `select y / 0` returns a count). bytdb
computes every column and raises the error. That is true of uncorrelated
derived tables as well, not only this path. It was not pinned.

## N-104: window functions

- **ntile / percent_rank / cume_dist** (`WinNtile`, `WinPercentRank`,
  `WinCumeDist`). ntile's count rides in `Arg`, so `windowText` prints
  it. It is evaluated at the partition's first row, as PG does, so
  `ntile(id) over (order by id)` is all 1s. Buckets follow
  `window_ntile`: the first rows%n get one more row. percent_rank is
  `(peer group lo) / (rows-1)`, cume_dist is `group hi / rows`. Results
  are TInt and TFloat. `pg_typeof(ntile(..))` says bigint (PG: integer),
  which is bytdb's usual one-int-type-in-expressions behavior, as with
  `length`.
- **Untyped literal in the integer slots** (LAG/LEAD offset, NTH_VALUE n,
  ntile count) coerces to int in the typer, as frame offsets already did.
  This fixed a real bug: pgx's simple protocol sends `lag(v, $1)` as
  `'2'`, and HEAD answered XX000 "window function offset must be an
  integer". Confirmed by building HEAD into a second scratch bytdbd.
- **Every aggregate as a window, FILTER included.** `ExWindow.Sep` and
  `.Filter` are carried through the parser, walkExpr (which colneed's
  masks rely on), bindExpr, the typer (aggArgCheck, plus FILTER must be
  boolean), rewriteWindow, windowSRF and windowText. `assignAggFrame`
  gives its accumulators `accumSpec{filter, sepEx, elemType}`. An ORDER
  BY inside a window aggregate stays refused, and that is Postgres's own
  error text. `resultType` uses `fixedType` first, so string_agg is
  text, array_agg text[] and bool_* bool.
- `builtins_gen.go` was regenerated
  (`BYTDB_GEN_BUILTINS=bytdb-pg17 go test ./sql -run TestGenerateBuiltins`).
  It gained exactly the three pg_proc rows.
- pgwire maps the ntile error to 22014.

## Checks

N-103: `sql/corr_derived_test.go`, new corpus
`9m_correlated_derived_tables.sql` (types included), FuzzExec seeds and a
60 s run, `/verify` 11/11 with column OIDs. N-104:
`sql/window_dist_test.go` (with EXPLAIN text), new corpus
`9n_window_distribution.sql`, FuzzExec seeds and a 60 s run, `/verify`
13/13. Both: the full root, pgwire and difftest suites, vet and
staticcheck.

## Run summary (all three batches)

- Done: N-106 `ecb4db4`, N-105 part `d4a02d1` (rest to Roadmap), N-107
  `498e5ef`, N-108 `5fa0aef`, N-100 `c25690b`, N-103 `f9dc57f`, N-104
  `490d243`.
- Raised and done in the same run: N-107, N-108.
- Left for the user: N-081 (advertise `server_version` 17?) and N-033
  (Windows terminal checks).
- Every code change is on main and **untagged**. With N-098/N-099
  (`bytdb.JSONB`, a BREAKING change) and these, the next release has a
  lot to say.

## Things worth knowing next time

- `/verify` in extended mode catches Describe-only paths (`staticWith`)
  that Exec never touches. Always check both modes for CTE and typing
  work.
- To prove a bug was pre-existing: `git stash`, build bytdbd into a
  second binary, `git stash pop`, then run the same client against it.

## Next

Closed: N-103, N-104. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.

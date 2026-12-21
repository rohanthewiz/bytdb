# Session: N-105, an aggregate over outer columns belongs to the outer query

- **Session ID:** `ac3400a3-b1d3-4896-a506-18e8d5f3bae1`
- **Date:** 2026-12-20 / 21
- **Run:** the user handed over N-105 from `ai_docs/todo/next-list.md`
  (Roadmap; raised in `2026-1202-1857-n102-grouped-subquery`, part done in
  `2026-1202-1914-n106-n105-group-by-pk-outer-aggregates`), then
  `/sess-wrap`.

## What changed

An aggregate call belongs to the query level of the columns it reads
(Postgres's `check_agg_arguments`: the innermost level among its columns
and the calls it holds; its own level when it reads none). One written in
a subquery over the enclosing query's columns alone is the enclosing
query's: computed per group there, read as a constant by the subquery.

- `sql/outer_agg.go` (new, header comment with the design and a diagram):
  - `aggLevel` computes `ExAgg.LevelsUp` from the typer's `tscope` chain
    (`tscope.level` follows `exEnv.lookupIn`'s claim rule); a held call
    counts by its own level (`sum(max(t.n))` in a subquery is at max's
    level, then refused as nested).
  - `aggNesting`: Postgres's "aggregate function calls cannot be nested",
    only for a held call of the holder's own level; `sum(t2.y + max(t.n))`
    in a subquery runs.
  - `hoistOuterAggs` (called at the end of every typed core, only while
    `typer.upAggs` > 0): walks the core's subqueries copy-on-write
    (`aggHoist.own/nested/sel/boolx`, a generic `mapExprChildren`), moves
    each call whose `LevelsUp` equals its subquery depth into
    `Select.OuterAggs` and leaves an `exUpAgg{call, slot, typ}`. Allowed
    from the select list, HAVING and ORDER BY (not a set operation's);
    under WHERE, GROUP BY, JOIN conditions, FROM functions, LATERAL, or
    inside the owner's own aggregate it is Postgres's 42803 with its words.
    `refuseOuterAggs[Bool]` does the same for UPDATE / DELETE / INSERT
    clauses (`typer.refuseDMLAggs`: SET as "UPDATE", WHERE, RETURNING,
    ON CONFLICT SET / WHERE).
  - `upAggVal`: an `exUpAgg` climbs the env chain to the env whose
    `gq` (new `exEnv` field, set with `gkeys` at the end of both scan
    functions) holds its call at its slot, and reads `grp.accs[i]`, or the
    group row past the keys in the window-over-groups phase. Identity by
    the call pointer, which copies of the owner's Select share, so no
    level counting at run time.
- `sql/ast.go`: exported `ExAgg.LevelsUp`, `Select.OuterAggs`; unexported
  `ExAgg.upTyp` (the stand-in's type).
- `sql/agg.go`: `isAggregate` counts `OuterAggs`; `resolveAgg` registers
  them (`aggQuery.upCalls/upAccs`) after the keys, sharing an accumulator
  with an equal call of the owner's; `accumFor` refuses `LevelsUp > 0`
  besides `outerOnly`.
- `sql/typecheck.go`: the ExAgg case sets `LevelsUp`/`upTyp`, counts
  `upAggs`, refuses a call of the current clause's level
  (`typer.noAgg/noAggAt`, set by `boolxNoAgg` for WHERE and ON and inline
  for FILTER; on the typer, not the tscope, so typing a WHERE allocates
  nothing), runs `aggNesting`. Legacy shapes over an outer column take the
  expression form so they carry the level: a `SelectItem{Agg, Col}`
  (`upAggItem`), an ORDER BY item, a HAVING / WHERE `Pred` (`upAggPred` →
  Cond via `havingToExpr`). `core` ends with `t.hoist`; `sel` copies
  `OuterAggs` from the core.
- `sql/parser.go`: an aggregate in WHERE / ON is no longer refused at
  parse; `lowerBool(e, aggItems)` keeps it in a Cond leaf (a Pred would
  read its item as a column if an untyped tree ever reached evaluation;
  a Cond fails on it). FILTER's refusal stays only for window aggregates;
  the nested-call refusal moved to the typer.
- Walkers taught about the new shapes: `colneed` (walks `OuterAggs` at the
  owner's level; `exUpAgg` reads nothing), `subcache` (`exUpAgg` and
  `OuterAggs` are never uncorrelated), `subNeedsExecutor` (`OuterAggs`
  needs the executor), `selectCalls` (nextval in a moved call),
  `exprType`, `staticJSONB`, `figureName` (named as the call),
  `exprText` (EXPLAIN shows the call).
- `pgwire/errors.go`: every `aggregate functions are not allowed in …`
  and `aggregate function calls cannot be nested` is 42803 (was XX000,
  except the FROM-functions one); no new sql API used, so GOWORK=off
  pgwire still builds on the pinned release.
- Docs: features.md (Subqueries: the rule, examples, refusals), gotchas.md
  (the old refusal entry rewritten to the two shapes still refused).

## Evidence

- Postgres 17 (`bytdb-pg17`) probed for ~60 shapes, answers and SQLSTATEs.
- `sql/outer_agg_test.go`: 40 value shapes (per group, ungrouped → one
  row, the call's FILTER / ORDER BY / DISTINCT, owner's HAVING / ORDER BY,
  the subquery's WHERE / FILTER / ORDER BY / GROUP BY / HAVING / window /
  own aggregate, EXISTS / IN / ARRAY, two levels, a correlated owner,
  shared accumulator, windows over groups, UNION ALL, count(*) control),
  names and types, 17 refusals with Postgres's words (and nothing written
  by the refused DML), the two still-refused shapes, ambiguity.
- `sql/parser_test.go`: `TestAggregatePlacementErrors` for the refusals
  that moved from the parser (WHERE, ON, FILTER, nesting, UPDATE / DELETE
  WHERE, a subquery's own call in its WHERE).
- `sql/corr_agg_test.go`: the old `TestOuterOnlyAggregateRefused` retired.
- Corpus: new `sql/difftest/corpus/9zb_outer_level_aggregates.sql` (47
  entries, 16 `@error 42803`, 2 `@todo N-164`); the three `@todo N-105`
  lines in 9g / 9i matched Postgres and were deleted. Full corpus passes
  against PG17.
- Full root, `./sql` and pgwire `./...` suites; race on the subquery,
  window and aggregate tests; vet; staticcheck v0.8.2 (built offline);
  gofmt: clean.
- FuzzExec 90 s with three new N-105 seeds: 3.9M execs, no failure.
- Allocations per run (`testing.AllocsPerRun`, `git archive HEAD` base vs
  head): prepared point read 33 / 33, point 28 / 28, GROUP BY 85 / 85,
  join 207 / 207, correlated subquery 1541 / 1541.
- Other paths checked by hand: a view over an outer-call query, a CTE
  body, INSERT ... SELECT, SELECT DISTINCT, `$n` in and beside the moved
  call, re-executed prepared statement, `Stmt.Describe` (types and
  param), cursors (materialize, since the untyped statement looks
  streamable), CREATE VIEW with a WHERE aggregate (refused at create).
- `/verify` over pgx (bytdbd :5439, scratch db): 20 shapes x simple,
  extended (exec) and describe-cached modes, values, `$n` params, 42803 /
  0A000 codes: 60 / 60.

## Found along the way

- `walkExpr` does not visit an `ExAgg`'s legacy `Col`, so a first
  `aggLevel` missed `max(gs.n)`'s column inside `sum(...)` and folded
  `(select sum(max(gs.n)))` to 30 where Postgres refuses it; counting a
  held call by its own level (Postgres's min_agglevel) fixed it.
- Postgres also moves a call out of a derived table inside the subquery,
  and counts the columns of a subquery inside the call's argument toward
  its level; both stay refused here (N-164).
- `WITH` inside a scalar subquery is a syntax error in bytdb
  (`(with c as (...) select ...)`); Postgres takes it. Not raised: nobody
  asked, and it is not an N-105 matter.
- bytdb's EXPLAIN shows no SubPlan nodes; unchanged.

## Next

Closed: N-105. Declined: None. Raised: N-164. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

# Session: N-165 to N-168, moved aggregates that hold outer calls, and a column-mask wrong answer

- **Session ID:** `1159db17-c0b2-434c-af6f-7e5a1018d862`
- **Date:** 2026-12-22
- **Run:** `/work-next-list` over the Open section (N-165, N-166), which
  raised and closed N-167 and N-168 on the way. The run goes on after this
  wrap with N-169 and N-170.

## What changed

**N-167, a wrong answer released in v0.27.0** (`cb13bd0`,
`sql/colneed.go`). Found while probing N-165. A derived table inside an
expression subquery is lifted to a WITH entry of the statement (N-103),
and the column-mask walk reached what it reads only through the
statement's own `WITH`. Any other query that scans (a UNION arm, a WITH
entry, a derived table, a subquery or LATERAL body with its own FROM)
never decoded the column, and the derived table read NULL:

    select 1, 2 union all select k, (select s from (select t.n s) e) from t
    -- NULL for every n; now 10 | 20 | 30 | NULL

`colUse.deferredBodies` walks the deferred entries a FROM names, through
the DB the query runs on. A derived table does not see the FROM it sits
in, so its level opens on the enclosing one.

**N-165** (`89bb163`, `sql/outer_agg.go`, `sql/typecheck.go`). A call
moved to a query in between keeps the further-out call it holds, and that
query takes it from there.

- The item proposed re-levelling the held calls. Recording the distance
  instead (`ExAgg.moved`) and walking a moved call's parts that much
  deeper (`aggHoist.upCalls`) needs no level rewritten, whatever sits in
  between.
- A moved call that gives one up is rewritten in place: its `exUpAgg`
  finds the accumulator by pointer.
- `typePending`, under the With pass: a body naming a pending entry is
  pending too. Before, `sum((select m from (select t.n m) e))` in a
  derived table stayed that table's own call: 10 | 20 | 30 | NULL where
  Postgres gives 60 (also in v0.27.0).
- `CTE.settled`: a deferred body holding an aggregate runs as the
  statement's pass typed it. Typed again per run, the derived tables under
  it are only names, so a call's level could not be worked out.
  `typer.gaps` tells whether the pass typed all of it.
- `typer.inWith` is raised for InSub entries only: a WITH entry the query
  wrote has all its scopes, so derived tables in its subqueries are typed
  from it.

**N-166** (`db9dd54`). A subquery in a FROM function's argument reads the
items to the function's left. The function is typed with them in scope
under a `levelFrame` (N-164), and is lateral only if something in there
resolved at that level, so one that reads its own tables alone still runs
once.

**N-168** (`b865870`). A derived table selecting `u.*` beside an outer
column has a shape: `starPending` falls back to `lateralShape` over the
typed body. Set operations are left out (N-172).

## Evidence

- About 190 shapes probed against Postgres 17 (`bytdb-pg17`), by running
  the difftest binary over scratch corpora; most are now in corpus 9zb,
  9m and 9b. The previous code was probed with the same files, which is
  how the two released wrong answers showed.
- Tests: `TestColumnMasksSeeDeferredDerivedTables`,
  `TestMovedCallHoldsOuterCall`, `TestOuterAggsUnderNestedDerived`,
  `TestFromFuncSubqueryArgReadsLeft`, `TestFromFuncSubqueryArgLateral`,
  `TestStarBesideOuterColumnShape`; four FuzzExec seeds.
- For each item: root, sql (774+ tests), pgwire and corpus suites, vet
  and staticcheck v0.8.2 clean; `/verify` over pgx in three protocol
  modes against PG17 (N-167 114, N-165 561, N-166 168, N-168 75, no
  difference). N-165, N-166 and N-168 also had race on the related tests
  and FuzzExec for 45 s.
- Allocations per run (N-167's commit vs N-165's): unchanged on point
  read, GROUP BY, join and correlated subquery; a deferred derived table
  with an aggregate 1260 → 1107. Not measured again for N-166 and N-168.

## Notes

- v0.27.0 carries both wrong answers. The next release's notes should say
  so.
- Column masks: `TestColumnMasksDoNotChangeAnswers` compares masks on and
  off. A new way for a query to read another's row belongs in its list.
- Checks ran on snapshots of the staged tree, so work could go on
  meanwhile; each commit is the tree its checks saw, plus list and comment
  text.

## Next

Closed: N-165, N-166, N-167, N-168. Declined: None. Raised: N-167, N-168,
N-169, N-170, N-171, N-172. Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.

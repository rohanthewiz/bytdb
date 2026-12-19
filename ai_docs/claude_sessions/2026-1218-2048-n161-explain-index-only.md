# Session: N-161, EXPLAIN says "Index Only Scan"

- **Session ID:** `4cd3943c-8d35-474c-b80e-df5816a43745`
- **Date:** 2026-12-18
- **Run:** the user handed over N-161 from `ai_docs/todo/next-list.md`
  (pasted the item), then `/sess-wrap`.

## What changed

EXPLAIN labels a first scan answered from index entries alone `Index Only
Scan [Backward] using idx on t`, as Postgres does; every other index plan
keeps `Index Scan`.

- `sql/join.go`: `fromPlan.anyOrderFirst()` factored out of
  `runJoinAnyOrder` (same decisions, same order; the run calls it once).
  New `fromPlan.firstCovered(anyOrder bool)`: for an order-free aggregate,
  `anyOrderFirst` + `planCovers` (the engine's `ScanAnyOrder` check, no
  `uniqueLookup` exception); otherwise `coveredFirst` (N-160's rule:
  column analysis, no FOR UPDATE / `lockRows`, `coverSelects`,
  `uniqueLookup`).
- `sql/exec.go`: `planCovers(p)` is the `CoversScan` call `coveredPlan`
  made, now shared.
- `sql/explain.go`: `coreNodeInner` calls `readColumnsOf` as the
  executors do (from the star-expanded statement for an aggregate), keeps
  an order-eliminating plan in `fp.steps[0].plan` as `execSelectMode`
  does, and for an aggregate resolves the query and its windows'
  accumulators before building the FROM node (so `q.anyOrder()` is final,
  and a grouping error now precedes a scan error, as in execution).
  `fromNode(fp, coverFirst)` → `stepScan(..., indexOnly)` →
  `scanNode(..., indexOnly)`; only step 0 can be labelled; writes pass
  false.
- Docs: architecture.md (EXPLAIN node list, N-160 paragraph),
  features.md (planner bullet), gotchas.md.

## Evidence

- `sql/n161_test.go`: exact plans (range, Backward on a NOT NULL index,
  IN-list, desc index, composite + Filter, uncovered shapes, pk, unique
  equality, FOR UPDATE, aggregates order-free vs string_agg, GROUP BY,
  window, DISTINCT, UNION ALL arms, INSERT ... SELECT, join first step
  vs inner step, DELETE, UPDATE ... FROM, `coverSelects` off); and
  EXPLAIN's label vs. the scan the run starts (`scanModes`) on 32
  statements ("any" rows state the engine's coverage).
- 11 older tests in 5 files (order_test, inlist_test, rowoverhead_test,
  semantic_gaps_test, update_expr_test) now expect `Index Only Scan`:
  each `select id ...` reads only indexed columns and was already covered
  at run time.
- Full `./sql` suite, pgwire `./...`, race on the affected tests, vet,
  staticcheck v0.8.2 (built offline into the scratchpad), gofmt: clean.
- `-gcflags=-m` before/after: `runJoinAnyOrder` unchanged (same leaks,
  same one heap `joinRun`); additions only in `anyOrderFirst`,
  `firstCovered`, `planCovers` and EXPLAIN code.
- `/verify` over pgx (bytdbd on :5439, scratch db): 13 EXPLAIN shapes in
  simple and extended protocol (`$1` params) and covered rows vs. `k + 0`
  twins, all pass. Two early FAILs were the client's own line matcher, not
  the server.
- Not benchmarked: the aggregate path gains one call per statement.

## Found along the way

- An index serves ORDER BY only over NOT NULL ordering columns
  (`orderSatisfied`), so `select id, k from c where k < 50 order by k desc
  limit 3` over nullable `k` sorts a forward scan, in execution too; a
  WHERE that excludes NULLs (`k < 50`) is not used to lift that. Pre-existing,
  not raised.
- An uncorrelated `IN`/`ANY` subquery (`collectSubColumn` →
  `runSubColumn` → `runJoinLent`, no column analysis) reads its whole
  value set and fetches every row; N-161's note had it as "usually one
  row". Raised as N-163.
- EXPLAIN of a derived table renders `Seq Scan on *derived*1 s` (the
  materialized rows), not its inner plan. Pre-existing, not raised.

## Next

Closed: N-161. Declined: None. Raised: N-163. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

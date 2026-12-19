# Session: N-163, IN / ANY / ARRAY subquery sets read index entries alone

- **Session ID:** `4cd3943c-8d35-474c-b80e-df5816a43745`
- **Date:** 2026-12-18
- **Run:** the user handed over N-163 from `ai_docs/todo/next-list.md`
  (raised in `2026-1218-2048-n161-explain-index-only`), then `/sess-wrap`.

## What changed

- `sql/colneed.go`: new `fromPlan.readSubColumnsOf(sel, env)`, the
  `if fp.use.sel == nil { fp.readColumnsOf(...) }` guard N-160 wrote inline
  in `runScalarSub`, with the safety argument in one place: a reduced
  runner reads row values only through names `sel` holds (its one item,
  WHERE, ON; correlated conjuncts' template Preds name the inner column),
  and an outer name matching a column here counts as this level's, so the
  mask can only hold too much. Header comment updated (the reduced
  runners no longer all read whole rows).
- `sql/expr.go`: `runSubColumn` (IN / ANY / ALL, via `collectSubColumn`)
  and `runArraySub` (ARRAY(SELECT ...)) call it before their
  `runJoinLent`; `runScalarSub` calls it in place of its inline guard
  (same behaviour). `coveredFirst` then takes a covered first scan.
- Correlated sets are covered too: `buildSubFrom` binds outer references
  into the step's `static` Preds (`corrTmpl`), not `joinStep.tmpls`, which
  `coveredFirst` would refuse.
- Left as is: EXISTS and the non-aggregate scalar runner (one row, two at
  most); a subquery inside a FOR UPDATE statement still fetches because
  `coveredFirst` sees `DB.lockRows` on the env's DB. Conservative (PG locks
  no subquery row there), never a wrong answer.
- Docs: architecture.md (N-160 paragraph: the runners sentence, plus a
  paragraph with N-163's numbers), gotchas.md.

## Evidence

- `sql/n163_test.go`: scan modes (uncorrelated IN / = ANY / < ALL / NOT IN
  with NULLs / ARRAY / ARRAY DISTINCT, the outer query's column in the
  item, correlated IN and ARRAY per outer row, a DELETE's WHERE; not
  covered: column outside the index, unique equality, FOR UPDATE inner or
  outer, EXISTS, scalar, `coverSelects` off); answers vs. no-mask and
  covered-off twins; a DELETE's effect; SERIALIZABLE: a covered IN or
  ARRAY set does not conflict with an update of a non-indexed column, the
  row-fetching one does.
- Benchmarks, `sql/bench_n163_test.go` on N-153's 100k-row table, base
  (`git archive HEAD` + the bench file) vs head, 6 rounds alternating which
  ran first, benchstat built offline:
  - `DLSubInRange` (a 1000-value IN set) 427.8 -> 168.5 us (-61%), 5099 ->
    3116 allocs.
  - `DLSubArrayRange` 477.2 -> 218.7 us (-54%).
  - `DLSubInCorrelatedOne` (one value per outer row, 1000 rows) 2.681 ->
    2.573 ms (-4%), 48.8k -> 58.8k allocs, +34% bytes.
  - `DLSubArrayCorrelatedOne` 2.863 -> 2.782 ms (-2.8%), +19% allocs.
  - Controls `DLIndexOnlyScalarSubCount` +0.4%, `DLIndexOnlyCorrelatedCount`
    -1.5%.
- `-gcflags=-m` before/after: additions only (the helper, its inlining).
- Full `./sql` suite, pgwire `./...`, race on the subquery tests, vet,
  staticcheck v0.8.2, gofmt: clean.
- `/verify` over pgx (bytdbd :5439, scratch db): IN, ARRAY, IN inside an
  outer WHERE, correlated ARRAY and ANY, NOT IN with NULLs, simple and
  extended (`$n` bounds), each against a `+ 0` twin: all pass.

## Found along the way

- The one-value correlated set, the case N-160 measured as a 4-6% loss
  for a plain SELECT, came out a small win here: the fetch it saves is
  part of a larger per-outer-row run.

## Next

Closed: N-163. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

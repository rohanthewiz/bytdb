# Session: N-153, aggregates read long index ranges in primary-key batches

- **Session ID:** `f9436693-c7c6-4e97-aa0c-558e28fe5086`
- **Date:** 2026-12-18
- **Base:** `6d0f93a` (N-125's session doc). Origin had nothing new,
  checked at the start and again before committing.
- **Machine:** Apple M1 Pro. No Postgres was needed or started.
- **Commits** (pushed to origin/main with `/sw`):
  - `d649099`: the code, tests and benchmarks;
  - `0c4bc59`: the docs (`docs/architecture.md`, `docs/gotchas.md`);
  - this doc, with the next-list update.

The user pasted N-153: N-128's third lever, fetching a long index range's
rows in primary-key batches where the consumer doesn't need the index's
order. The item asked to measure against a full scan first, and expected a
btypedb batch-get API (another release). It was done for aggregates on best
judgement (auto mode), in bytdb alone: btypedb's `Tx.Ascend` from the first
pk is the merge, so no release was needed.

## Measured first

`BenchmarkN153AnyOrder` (root package): 100k rows, a scan reading one
column. `eq_dNN` is an equality whose group holds NN% of the rows (its pks
come in order: an index orders ties by pk); `rng_dNN` a range over a column
uncorrelated with the pk (its pks scatter). Final numbers, n=6:

| shape | ordered index | any order | full scan |
|---|---|---|---|
| eq 99% | 26.6 ms | 10.9 ms | 7.9 ms |
| eq 50% | 14.3 ms | 7.2 ms | 8.3 ms |
| eq 10% | 3.8 ms | 2.9 ms | 7.9 ms |
| eq 1% | 329 µs | 343 µs | 7.6 ms |
| rng 99% | 53.0 ms | 27.1 ms | 7.8 ms |
| rng 50% | 28.9 ms | 13.7 ms | 8.4 ms |
| rng 10% | 5.1 ms | 3.8 ms | 8.2 ms |
| rng 1% | 356 µs | 369 µs | 8.0 ms |

(The 1% rows and rng 10% are n=10 in one process with the two modes
interleaved, at low load; see "Measuring" below.) So batching halves a
dense range, a full scan still wins past about 30% of a table, and a sparse
range pays about 4%. A probe walking only the index range for eq 99% took
**1.6 ms**: an index-only scan is the bigger lever for a covered count,
raised as N-158.

## The engine: `Txn.ScanAnyOrder` (`index_anyorder.go`)

```
index range   (a=0,pk 7) (a=0,pk 2) (a=0,pk 9) (a=0,pk 4) ...   Ascend over the index
batch (sorted)      2  4  7  9 ...                              up to 65,536 pks
primary tree   1 [2] 3 [4] 5 6 [7] 8 [9] ...                     one Ascend from pk 2
```

- The first `anyOrderLead` (64) entries are fetched one by one in index
  order, so a short range (an IN-list probe, a nested loop's inner side)
  costs what it did.
- Then pks are batched: a pk-suffixed entry's pk is held as a substring of
  its key (no copy); a unique-form pk (in the entry's value) is copied into
  an arena. Caps: `anyOrderBatchRows` (1<<16) and `anyOrderBatchBytes`
  (4 MiB). Batches of 1k-4k scattered pks gained nothing; 64k gained 55%.
- `flush`: an unsorted batch is sorted only if `walkPays` (a sorted sample
  of about 32 pks, walked across 2 gaps with the batch walk's budget scaled
  by the step) says so. Sorting a sparse unsorted batch was 10% of a 1%
  range's cost, for nothing.
- `walk`: one `Ascend` from the first pk; gives up once it has skipped
  more than `16*matched + 64` rows, and lookups fetch the rest.
- Serializable: the index range mark (as `scanIndexRows`) plus `markRead`
  of each fetched row key. `TestN153AnyOrderSerializable` covers a
  conflict through the walk and through the lookups; removing the walk's
  `markRead` fails it.
- The batch grows by doubling (`growDoubling`): `append`'s ~1.25x growth
  past 256 elements copied a 64k batch about five times over, 6.3 MB per
  90k-row scan; doubling made it 2.9 MB.
- `index.go`: `indexEntryPK` and `indexScanRange` extracted verbatim from
  `rowFromIndexEntry` / `scanIndexRows` and shared.

## SQL

- `aggQuery.anyOrder`: every call `AggFunc.orderFree`, an allowlist (all
  but `string_agg` and `array_agg`, which stay out even with their own
  ORDER BY, since ties keep arrival order). `TestN153OrderFreeAggregates`
  makes an aggregate added to `aggNames` take a side. GROUP BY qualifies:
  `gr.sorted()` emits groups by key.
- `runJoinAnyOrder` (join.go): when the first step is a forward
  secondary-index scan that isn't a point get (`anyOrderPlan`), it plans
  that step (`rowPlan(nil)`, cached as rec does) and runs it itself
  (`firstAnyOrder` → `scanPlanAnyOrder` → `scanAnyOrderOne` over
  `tx.ScanAnyOrder`); later steps run through `stepNext`/`rec` in order.
  Anything else (function, virtual table, LEFT, flip shape, pk or reverse
  scan) falls back to `runJoinLent`.
- `runScalarSub`'s lone-aggregate path uses it too.
- No stop checks in the any-order loop: a plan with stops gets the key
  bound `To` (NP-27), so the engine yields only the region.
- `testScanHook(table, index, anyOrder)` (strings only) lets
  `sql/n153_test.go` assert which scans take any order.

## The escape-analysis detours

The first version put `AnyOrder` in `ScanOptions` and an `anyOrder` flag
through `scanPlan`/`runJoinWith`/`rec`. `BenchmarkDLIndexNLJoin` went
+12-15% and +4 allocations per outer row, then 295k → 595k allocs:

1. `Txn.ScanWith.func1` went over the inlining budget (893 > 800). Passing
   the flag into `scanIndexRows` got it to 794, but
2. any any-order call inside the inlined chain still made
   `scanPlanOne`'s range-loop body escape: escape analysis is
   flow-insensitive, and the batch fetch (too large to inline) leaks
   `yield`.
3. With a separate engine method and SQL loop, the `rec` closure passed to
   `scanPlanWith` still escaped (it could reach the any-order path), which
   moved `joinRun` and rec's `matched` to the heap for every join step
   (`&joinRun{...} escapes to heap`).

Final shape: `ScanWith`, `scanIndexRows`, `scanPlan`, `scanPlanOne` (bar
the nil hook check), `runJoinWith` and `rec` are as on main; the any-order
path is all new functions, and only `runJoinAnyOrder`'s `joinRun` is on
the heap (one allocation per run). `-gcflags=-m` checks: `ScanWith.func1`
cost 792, inlinable; `scanPlanOne` no heap moves; `&joinRun{...}` in
`runJoinWith` does not escape; the aggregate and scalar-subquery closures
escape exactly as on main.

4. Extracting `runJoinWith`'s setup into `joinRun.prepare` (shared with
   `runJoinAnyOrder`) cost `DLPointSelect` 1.2% (n=10, against a build with
   the lines inline, which ran even with main). So `runJoinWith` keeps its
   copy inline and `prepare` is only `runJoinAnyOrder`'s, with comments
   tying the two.

## Results (SQL, benchstat n=8, alternating against `6d0f93a`)

`DLAnyOrderSumDense` -48.8%, `CountDense` -51.7%, `SumScattered` -43.4%,
`GroupScatter` -44.2%, `DLTightBounds` (`count(*) … k > 99000`, a sorted
dense 1000-row batch) -60.5%; `SumSelective` +2.5% (p=0.04, ±12%),
`SumFull` even. Even, with equal allocations: `DLIndexNLJoin`,
`DLHashJoin`, `DLCountSum100k`, `DLGroupBy100k`, `DLStringAgg100k`,
`DLInSubquery`, `DLInList10PK`, `DLCorrSubHashJoin`, `DLIsNullIndex`,
`DLPointSelect`.

## Checks

`go test ./...` (root and pgwire modules), `go test -race . ./sql/`, `go
vet`, staticcheck v0.8.2 (built from the module cache), `gofmt`: all
clean. Tests added: `index_anyorder_test.go` (same rows as the ordered
scan under default and tiny batch caps and no lead; walk, give-up,
`walkPays`, missing and corrupt entries, serializable, stop,
allocations), `sql/n153_test.go` (scan modes per query shape, answers
against `a + 0` full scans, the aggregate classification). The PG17
difftest corpus was not run: answers only change where no order is
promised (a float sum's last digits, which of two equal values min/max
returns).

## Measuring

- Go's `-bench` sub-pattern match is unanchored per level: `eq_d1`
  matched `eq_d10` and misled a profile. Use `^eq_d1$`.
- A fresh benchmark process per sample (to alternate builds) adds ±185%
  noise here: each process builds the 100k-row table first. For one
  build's modes, interleave in one process with `-count`.
- The machine's load average reached 183 mid-session (system_profiler,
  a monitoring agent): that run was discarded, and the 1% recheck waited
  for load < 6 before starting.
- `go test -memprofile` drops the test binary (`bytdb.test`) in the
  working directory; it was removed.
- The baseline worktree (scratchpad, with a scratch go.work per the
  `local-tooling-workarounds` memory) was removed at the end.

## Not done

- The item's other consumers: an unordered SELECT and a hash join's build
  side. Both would change an order users see; left for a consumer that
  asks (recorded in N-153's closed entry, not raised).
- A sparse range's 4%: telling a sparse span apart before batching needs
  the primary tree's rank of a key (btype's `IndexOf`), which btypedb
  doesn't expose. Not worth a release for 4% on a short query.
- Release notes must list `Txn.ScanAnyOrder`.

## Next

Closed: N-153. Declined: None. Raised: N-158. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.

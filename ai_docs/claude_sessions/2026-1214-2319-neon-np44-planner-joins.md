# Session: neon-relia-perf NP-44, planner and join-strategy upgrades

- **Session ID:** 74ba4d46-e5d0-4484-8653-3321ec6a5cbc
- **Date:** 2026-12-14
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 6: NP-44; results in Phase 8's
  "Measured")
- **Base:** `24dd014` (NP-43)
- **Commits:** one, at the user's request (`/sw`): the NP-44 change, its tests,
  benchmarks and difftest corpus, the docs, the plan, the next-list and this doc together.

## Summary

NP-44 makes the planner find rows by key in more places, and makes hash joins cheaper.
None of it may change an answer, so every part was checked against the old path.

- **Key pushdown:**
  - Typed literals of every pushable type fold to key bounds (`id = 5::int4`,
    `name = 'a'::text`, `$1::uuid`).
  - bytea keys push.
  - The tightest of several bounds on a column pushes.
  - IS NULL is an equality beside a value equality or a range on the same index.
- **Hash joins:**
  - Numeric joins with int and float.
  - An index blocks the hash join only if the outer values can probe it.
  - An incompatible equality is checked per bucket row instead of forcing the nested
    loop.
  - A two-table inner hash join builds the smaller table (new `Txn.CountUpTo`).
  - A correlated subquery keeps an uncorrelated hash step's table across outer rows.

Measured against `24dd014`:

| Benchmark | Time | Allocs/op |
|---|---:|---:|
| CastPointSelect (`id = 5::int4`) | 11.86 ms → 1.92 µs | 199.8k → 62 |
| HashJoinBuildLeft (10k JOIN 100k, unindexed) | 19.52 → 15.92 ms (−18.4%) | −36.4% (bytes −45.1%) |
| CorrSubHashJoin (200 outer rows, 10k build) | 335.2 → 2.10 ms (−99.4%) | 11.98M → 68.4k |
| IsNullIndex (`c IS NULL AND k >= 50000`, index (c, k)) | 12.85 ms → 168 µs (−98.7%) | 147.1k → 1.1k |
| TightBounds (`k > 10 AND k > 99000`) | 25.97 ms → 391 µs (−98.5%) | 199.9k → 2.1k |
| ByteaPointSelect | 845 → 2.02 µs (−99.8%) | 29.8k → 60 |
| HashJoinNumericKey (numeric = indexed int, 1k × 1k) | 156.1 ms → 551 µs (−99.6%) | 749.1k → 5.9k |
| HashJoinSkippedKey (int key + uuid = bytea, 1k × 1k) | 202.3 ms → 644 µs (−99.7%) | 3.98M → 10.6k |

The 32 existing sql benchmarks and the four pgwire ones are flat, with the same
allocation counts. Every statement costs 16 bytes more (see Decisions). The following all
pass on the final code:

- The full test suites (root, sql, stdlib, tuple, replicate, pgwire), `-race` on sql, vet
  and staticcheck.
- The PG17 difftest: 54 files, with the new `9q_planner_pushdown.sql`, mutation-checked.
- A 51-check bytdbd-vs-PG17 wire check over 20k-row tables.
- 13 mutants of the new code, all caught.

## Changes

### Pushdown (`sql/plan.go`, `sql/exec.go`, `sql/typecheck.go`)

- **`foldCastPred`:** the D-37 type switch (timestamp, date, uuid) is gone. Any cast whose
  type is the column's own folds when its value `litFits`.
  - The comment argues why the fold cannot change an answer. The Cond's ExCmp and the
    Pred both decide through checkPred, with the value the cast evaluates to.
  - Typing runs per execution, so session-dependent casts are evaluated in the
    execution they serve, and `$1::int4` folds after binding.
  - `foldAllCasts` is a test switch that restores the D-37 set.
- **`litFits`:** admits `[]byte` for `TBytes`. Keys sort as bytes.Compare, matching
  compareVals and byteacmp.
- **`planScanOrdered`, IS NULL:** `col IS NULL` on a nullable non-key column is an `eq`
  entry with a nil Val. `nullableKeyCol` excludes primary-key columns, which the engine
  refuses to bound by NULL.
- **`planScanOrdered`, bounds:** `lo`/`hi` keep the tightest bound (`tighterBound`:
  larger lower / smaller upper, strict wins a tie, incomparable keeps the incumbent).
  LIKE prefix bounds compete the same way.
- **`pathScore`:** a value equality scores 4, an IS NULL 3, and a path whose pushed
  conditions are all IS NULL scores 0. The comment has a table of the four shapes.
- **`stopped` (exec.go):** a `stopNE` with a nil value is a pushed IS NULL. It stops at
  the first non-NULL, since compareVals cannot decide NULL against NULL.
  `rebind`, `revEnd` and `orderSatisfied` needed nothing: nil passes through
  as the bound and the pin.

### Hash joins (`sql/join.go`, `sql/explain.go`)

- **`hashCompatible`:** adds `TNumeric` to the numeric set. The comment explains why equal
  values share a bucket:
  - Decimal.Float64 is correctly rounded (exact quotient or strconv), as is Go's int64
    conversion.
  - `tuple.AppendFloat` canonicalizes −0 and NaN.
  - compareVals compares numeric with float as float.
- **`chooseHashJoin`:**
  - An index blocks the hash join only when `srcCanPush(innerT, srcT)` holds. That is
    litFits asked of a representative value of the source type. It answers true when
    unsure: untyped sources, and bytea against uuid.
  - An incompatible equality is skipped (`continue`), where it used to return nil.
- **`isHashKey`:** EXPLAIN's Hash Cond lists only the real keys. A skipped equality renders
  as Join Filter/Filter.
- **`hashJoins`:** a test switch that turns hash joins off (the nested-loop reference).
- **Build side:**
  - `fromPlan.flip`: set by execSelect, execSelectAgg, both window paths and EXPLAIN's
    select core. Not by UPDATE ... FROM, DELETE ... USING or subqueries.
  - `flipShape`: two stored tables, the second an inner/cross hash step with nothing
    pushed into its scan, and no order-aware plan.
  - `buildLeft`: galloping capped counts (first cap 1024, ×8). It builds the left table
    when the right holds ≥ 2× its rows and ≥ 1,024. It costs 130 µs for 100k against 10k.
  - `runFlipped`: builds the left table with the keys swapped (`flipKeys`) and streams the
    right through `stepNext(1, lrow, rrow, …)`, so ON, WHERE and the yield are the same
    code as a bucket row. An empty build skips the right scan.
  - EXPLAIN calls `buildLeft` too and draws the scanned table first, with the hashed
    table's column first in Hash Cond.
  - `flipJoins` is a test switch.

### Kept build tables (`sql/corrsub.go`, `sql/subcache.go`, `sql/upsert.go`)

- **`keepHashes`:** called from `buildSubFrom` when a memo exists and the statement doesn't
  write between runs. It sets `joinStep.keepHash` (in the hashInts padding) on hash steps
  with no correlated template and no FROM function.
  - The comment argues the build's inputs are fixed for the statement. Snapshot (D-29),
    deferred derived tables, Pred statics, constant IN probes.
  - `keepHashTables` is a test switch.
- **`hashStep`:** with `keepHash`, it reads and stores the table in
  `subMemo.hashes[step]`. Only a fully built table is stored.
- **`subMemo.writesBetween`:** set by the upsert env (DO UPDATE per conflict) and by
  `prepareReturning` (RETURNING per row). Under it nothing is kept, because each run there
  reads the earlier writes (N-127) and a frozen table would change the answer.

### Engine (`embed_api.go`)

- **`Txn.CountUpTo(table, limit) (int, error)`:** counts up to limit primary keys in the
  transaction's view and records no read. It is a planning aid, documented as such.

### Docs

- `docs/architecture.md`: pushable key types (numeric, citext, money, interval, bit,
  bytea), typed literals of every type, IS NULL beside another condition, tightest
  bounds, and the build-side choice and kept tables.
- `docs/gotchas.md`: hash-compatible types, and a skipped equality instead of a nested
  loop.
- `docs/features.md`: the join diagram ("any equality's types hash-compatible", "build one
  side"), indexes the outer values can't probe, and the smaller build side and row order.

## Tests, benchmarks, corpus

- **`sql/np44_planner_test.go` (new):**
  - `TestNP44FoldCastsMatchCond`: 300+ queries over 15 column types × 5 operators, both
    ways round, folded vs `foldAllCasts=false`. It also checks the EXPLAIN key use, the
    `$1::type` folds and a failing cast.
  - `TestNP44IndexPathsMatchFullScan`: 600 random conjunctions (IS NULL, stacked bounds,
    BETWEEN, LIKE + bound, bytea eq/range) over ascending, descending and unique indexes
    vs an unindexed copy, with ORDER BY and LIMIT. Also the EXPLAIN shapes, IS NULL alone
    as a seq scan, and the primary key never bounded by NULL.
  - `TestNP44IsNullRanksBelowValue`: the user_id index wins over a deleted_at index created
    first, IS NULL alone is a seq scan, and a composite index wins.
  - `TestNP44ByteaKeys`: a bytea primary key's gets, ranges, reversed LIMIT and join probes
    vs an unkeyed copy.
  - `TestNP44NumericAndSkippedHashKeys`: 216 joins (n/i/f pairs × 6 extra-key shapes × 4
    forms) vs `hashJoins=false`, over ints near 2^53, NaN, ±Infinity, −0, 1.0/1.00 and NULL.
  - `TestNP44FlipMatchesWrittenOrder`: 16 query shapes vs `flipJoins=false`, the EXPLAIN
    orientation, an execution-order check (rows come out in the scanned table's key order)
    and LIMIT.
  - `TestNP44NoFlip`: LEFT JOIN, filtered right, three tables, similar sizes, under
    flipMinRows, and UPDATE ... FROM first match.
  - `TestNP44BuildLeft`: 13 size pairs at the edges.
  - `TestNP44KeptHashTables`: 9 subquery shapes vs `keepHashTables=false`. Allocations per
    outer row ≤ 500 (measured 103 kept, 19,438 rebuilt).
  - `TestNP44NoKeptTablesAcrossWrites`: ON CONFLICT DO UPDATE and RETURNING give equal
    answers kept and rebuilt.
  - The flip test tables put the join columns at different ordinals in the two tables. The
    first version had them equal, and an unswapped-keys mutant survived.
- **`count_upto_test.go` (new, root):** caps, limit ≤ 0, table boundaries, unknown table, and
  own writes. Then a serializable txn that counts and writes elsewhere while a concurrent
  insert commits: `Count` conflicts (proving the setup) and `CountUpTo` doesn't.
- **`sql/bench_np44_test.go` (new):** `DLCastPointSelect`, `DLHashJoinBuildLeft` and
  `DLCorrSubHashJoin` on the deep-look dataset. `DLIsNullIndex`, `DLTightBounds`,
  `DLByteaPointSelect`, `DLHashJoinNumericKey` and `DLHashJoinSkippedKey` on a dataset of
  their own (`np44BenchDB`; `TestMain` removes its dir).
- **`sql/difftest/corpus/9q_planner_pushdown.sql` (new, 106 queries):**
  - Casts on every pushable type.
  - IS NULL beside equalities, ordered and limited.
  - Stacked bounds and LIKE beside a bound.
  - bytea keys, indexes and a join on them.
  - Numeric hash joins, including against an indexed int.
  - Small-first joins over 600/3000 rows.
  - Kept-table subqueries.
  - Mutation check: dropping the IS NULL stop case fails two lines.
  - The bytea values are built as `('\x' || …)::bytea`, since `to_hex`/`decode` don't exist
    (N-126).
  - An `array(select int …)` line was replaced by IN subqueries: bytdb arrays are text[]
    (OID 1009 vs 1007), and its ORDER BY took the full executor anyway.

## Measurements

- `git archive 24dd014` into the scratchpad, a `go.work` pointing at `~/projs/go/btypedb`,
  and the new benchmarks copied in.
- The sql and pgwire binaries were built once and run alternately (base, head) in two
  rounds of `-count=3`.
- After the IS NULL and kept-table changes, the eight NP-44 benchmarks were re-run the same
  way with fresh binaries (the dataset changed: index (c, k)). So were the point-select and
  catalog benchmarks. The table above is from the final run.
- **The first run's surprises:**
  - **+48 B per point select:** the kept-table fields on `fromPlan` crossed a size class.
    Moving them to `joinStep` padding and `subMemo` left +16 B: subMemo's six maps filled
    48 bytes exactly, and any field moves it to 64.
  - **`DLCatalogAttributes200` +1.4% / +1.7%** with B/op −0.8% to −1.0%. It is a
    virtual-table join that flipShape rejects at once. Read as layout, as were the window
    benchmarks' ±1%.
- **The 99%-NULL check (100k rows, `count(*) where c is null`):**
  - Index scan 22 ms / 99k allocs vs full scan 4.7 ms / 1.1k. That led to the IS NULL
    rule.
  - After it: 4.6 ms on both tables.

## Wire check

- **Setup:** bytdbd (working tree, `-sync never`) on 127.0.0.1:5439 against PG17
  (`bytdb-pg17` :55433), driven by a pgx v5.10.0 client.
  - `wc`: 20k rows, 13 types, all indexed.
  - `wn`/`wd`: 20k rows with NULL patterns, ascending and descending (a, c) indexes.
  - `js`/`jb`: 2k/20k rows, join columns at different ordinals.
  - `jx`/`jy`: numeric/int/float with an indexed int.
- **Queries:**
  - 36 simple-protocol queries compared as raw text.
  - 9 extended-protocol queries with `$n::int4`, `::uuid`, `::bytea` and `::numeric`
    parameters, compared as decoded values.
  - 6 EXPLAIN checks that bytdbd runs the pushed, hashed and flipped plans.
- **Result:** 51 checks, 0 differ, 871 KB compared, no empty answers.

## Found on the way (all predate NP-44)

- **N-126:** `to_hex`, `encode` and `decode` don't exist (42883). generate_series yields
  bigint, so even an int `to_hex` wouldn't serve.
- **N-127:** subqueries in ON CONFLICT DO UPDATE and RETURNING see the statement's own
  earlier writes. With rows 1 and 2 present, `values (1, …), (3, …), (2, …) on conflict do
  update set v = (select count(*) … join t t2 …)` gives row 2 the value 3 where PG17 gives
  2. The uncorrelated memo already freezes at its first run.
- **N-128:** a secondary-index scan costs about 4.6× a full scan per row. Each entry makes
  a row-key string (`rowFromIndexEntry`, `index.go:571`) and a B-tree get.
- **`'abcdef'::varchar(2)` doesn't truncate:** already documented in `docs/gotchas.md`
  (cast typmods aren't applied), so not raised.

## Decisions

- **Every part must leave answers unchanged.** Each has an oracle against the old path
  (switch or unindexed copy), and two parts were narrowed where that, or performance,
  required it.
- **IS NULL only beside another condition.** Without statistics a NULL group's size is
  unknown, and the soft-delete case (most rows NULL) reads 4.6× slower through the index.
  Beside a value equality or a range it only narrows the path's own region. Scoring it 3
  also stops index creation order from deciding `user_id = 5 AND deleted_at IS NULL`.
- **No kept tables where a statement writes between runs** (ON CONFLICT, RETURNING). Today
  each run there sees the earlier writes. Keeping would freeze the table at its first run
  and change the answer, even though that is closer to Postgres. The divergence itself is
  N-127.
- **The build-side choice counts rows.** btype has no rank-by-key, and a cheap range count
  would mean a btypedb change. The capped galloping count costs ≤ about 10× the smaller
  side's key count, and each counted key is a row the join then decodes at well over 10×
  the cost. It records no read. Swaps need ≥ 2× and ≥ 1,024 rows, so small joins and tests
  keep their written order.
- **Flips only where row order is free:** SELECT, aggregates and windows. Not UPDATE ...
  FROM (its first match decides), and not subqueries (their right table's build is kept
  across runs instead).
- **Accepted +16 B per statement** (subMemo's size class). Allocation counts and time are
  flat, and NP-47's lazy subMemo maps will save more.
- **The plan's NP-22 premise held:** `appendJoinKey` already folded Decimal to the float
  line, so numeric only needed `hashCompatible` and the probe test.

## Gotchas learned

- **Equal column ordinals hide flip-key bugs:** test tables for a flipped join need their
  join columns at different ordinals.
- **A struct that exactly fills its size class grows 16 bytes for one bool.** Check
  `unsafe.Sizeof` before adding a field to a per-statement struct.
- **Postgres rejects `uuid = bytea` and `jsonb = text`;** bytdb accepts them. Skipped-key
  joins can't go in the corpus, so the unit test covers them.
- **`é` written through the tools lands as a literal `é`.** As the memory note says,
  build the backslash with `chr(92)`.
- **EXPLAIN wraps a multi-part Index Cond in double parentheses:**
  `((a IS NULL) AND (c = 3))`.

## Commands

- **A/B script:** `/private/tmp/claude-501/s/318947256456/scratchpad/np44/ab.sh`, with
  `base/`, `bin/`, `out*/` and `benchstat.*.txt` next to it. The scratchpad may be cleared.
- **Mutation helper:** `/private/tmp/claude-501/s/318947256456/scratchpad/mutate.py
  <file> <old> <new> <test regex>` (applies, runs, restores).
- **benchstat:**
  `GOFLAGS=-mod=mod go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e -table '' -row .name base=… head=…`.
- **Wire check client:**
  `/private/tmp/claude-501/s/318947256456/scratchpad/np44/verify/client/main.go`. Run it with
  `GOWORK=off GOFLAGS=-mod=mod go run .`, with bytdbd on :5439
  (`bytdbd -addr 127.0.0.1:5439 -db <dir>/wire.db -sync never`) and PG17 on :55433.
- **difftest:**
  `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 .`

## Next

Closed: None. Declined: None. Raised: N-126, N-127, N-128. Deferred: None. Promoted: None.
Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.

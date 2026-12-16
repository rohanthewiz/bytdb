# Session: neon-relia-perf NP-47, executor streaming, FK fast paths, point-select allocations

- **Session ID:** `e392262a-ec86-4f4e-850e-100d96903fb7`
- **Date:** 2026-12-15
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 6: NP-47; results in Phase 8's
  "Measured")
- **Base:** `fe8c437` (NP-46)
- **Machine:** Apple M3 (8 cores: 4 performance, 4 efficiency), with docker
  `bytdb-pg17` (PostgreSQL 17.11) on :55433.
- **Commits:** one, by `/sess-wrap`: the NP-47 change, its tests, benchmarks and corpus,
  the docs, the plan, the next-list and this doc together.

## Summary

The user asked to "do NP-47 of the plan", then "please try again" after the first
mutation run (fix the mutants that didn't build and kill the real survivors), then
`/sess-wrap` when done. NP-47 changes how much work statements do, never what they
return, except where Postgres also does less: arms past a UNION ALL's LIMIT and rows
under LIMIT 0 are no longer evaluated.

- **FK probes** are planned once per statement and rebound per row (`sql/fklookup.go`);
  an exact primary-key parent is checked with `Txn.Exists` (no row decoded); DELETE
  skips the "old key still there" re-check, which can only answer "gone".
- **Streaming:** plain SELECT DISTINCT dedups as rows arrive and stops at OFFSET+LIMIT
  without ORDER BY; UNION ALL arms run only for the rows a LIMIT still needs; LIMIT 0
  skips the join; grouped ORDER BY ... LIMIT uses a bounded heap over one flat slice.
- **Top-N** charges its row budget only when the heap grows; **UPDATE** copies lent scan
  rows into a chunked arena and reuses its key slice.
- **Point select:** 64 → 39 allocations (lazy subquery-memo maps, a one-table descriptor
  slot on `Txn`, one-allocation scope and plan for one table, inline `binds`, conjunct
  lists in stack buffers, `execSelect` state in one struct).

Measured against `fe8c437` on the M3, alternating base and head on every run (× 6):

| Benchmark | Before → after |
|---|---|
| prepared point select | 2.00 → 1.57 µs (−21.5%), 64 → 39 allocs |
| point select, 8 goroutines | 917.8 → 774.5 ns (−15.6%), N-144 closed |
| 1k-row FK insert (PK parent / unique parent) | −29.6% / −34.0% |
| 1k-row FK child update / parent key move / cascade delete | −36.5% / −44.9% / −17.1% |
| DISTINCT over 100k rows | −25% (28 → 3.8 MiB) |
| DISTINCT ... LIMIT 3, UNION ALL ... LIMIT 10, ORDER BY ... LIMIT 0 | −99.99% each |
| grouped top-N / grouped full sort | −26.5% / −17.1% |
| sql suite geomean | −25.6% time, −29.2% allocations |
| pgwire point read | −25.5% allocations |
| **catalog columns (+2.2%), `DLEngineGetParallel` (+1.8%)** | small costs, cause unpinned |

**Gates:** all module suites, `-race` on sql and stdlib, vet, staticcheck v0.8.2,
`FuzzExec` 60 s. The PG17 difftest passes (57 files, new `9t_executor_streaming.sql`).
The three-way wire check (head, base, PG17; 120 steps, 209 runs) has head = base on
every run but LIMIT 0 (base errors on `10 / (a - a) ... limit 0`; head and PG17 return
nothing). 16-connection stress: 0 mismatches. Mutants: 36, 30 caught, 6 equivalent.

## Changes

### FK enforcement (`sql/fklookup.go` new, `sql/fk.go`)
- `fkLookup`: preds allocated once, plan built on first probe and rebound
  (`plan.rebind`, re-plan on a value-kind change), env and lent slot reused; `exists`
  when the equalities are exactly the PK (a unique key containing the PK still scans).
  `has` and `deleteMatching`.
- `refCheck` / `newRefChecks` / `tuple`: an inbound constraint's referenced ordinals,
  child columns, and parent and child lookups, prepared once.
- `childFKQueue.verify` builds lookups per FK and the key tuple in one buffer, polls
  cancellation; `fkChildViolation` holds the old error text.
- `verifyReferenced(…, afterDelete)` replaces `fkVerifyReferenced`; `fkAfterDelete`
  keeps one cascade step per constraint (`map[*FKDesc]`) and checks per table
  (`map[*TableDesc]`); `parentKeyRecheck` resolves `refOrds` once (`fkRefOrds`).
- Removed: `fkVerifyRow`, `fkVerifyReferenced`, `fkRefTuple`, `fkDeleteMatching`.
  `fkRowExists` stays as the tests' oracle.

### Executor (`sql/exec.go`, `sql/agg.go`, `sql/topn.go`)
- `execSelect` → `execSelectMode(s, selectMode)` with `selectRun` (state struct) and
  `project`/`firstSeen` methods; LIMIT 0 returns before the join.
- `execSelectDistinct` streams the plain shape (`streamDistinct`); `execUnion` limits
  UNION ALL arms (`unionArmLimits`, `allUnionAll`).
- `sortGroups` (flat sort values; top-N under LIMIT).
- `topN.add`/`offer`/`put` return growth.
- `execUpdate`: `rowArena` for lent scan rows, one `pk` slice, `sets` only with SET
  expressions, scratch check row.

### Planner (`sql/join.go`, `sql/plan.go`, `sql/subcache.go`, `sql/corrsub.go`, `sql/upsert.go`)
- `binds` is a struct (4 inline entries, map past that) with `set`/`get`; `evalPreds`
  takes `*binds`.
- `newScope`/`scopeOfOne`, `newFromPlan`/`fromPlanOfOne`; `prepareFrom` reads
  `whereConj` in place when a step has no ON.
- `appendConjuncts`; `planScanOrdered` builds the list once; `plan.get1`/`pushed1`.
- `rowPlan` reads template-free static conjuncts in place.
- `newSubMemo` makes no maps; `setVal`, `setPlan`, lazy `corr`.

### Engine (`txn.go`)
- `Txn.table`: first resolution in `oneName`/`oneDesc`/`oneSet`, the map for a second
  table.

### Docs
- **`docs/architecture.md`:** FK probes planned once per statement, `Exists`, DELETE's
  skipped re-check; the executor's early exits (DISTINCT, UNION ALL, grouped top-N).
- **The plan:** NP-47's Measured entry (table, measured allocation breakdown, small
  costs, PG17 differences, mechanisms as built, tests, mutants, corpus).
- **`next-list.md`:** NP-47 done entry under N-112; N-144 closed; N-145..N-148 raised;
  next ID N-149.

## Tests, benchmarks, corpus

- **`sql/np47_test.go` (new):** twin-database oracles via switches (`fkPlanOnce`,
  `streamDistinct`, `unionArmLimits`, existing `lendRows`), `fkRowExists` as a per-probe
  oracle, and expected-value tests for what twins share (rotation, two FKs on one child,
  any referenced column, ties and NULLS over 60 groups, three-arm `nextval`). Listed in
  the plan's entry.
- **`np47_txn_test.go` (new, root):** the descriptor slot and map, misses included.
- **`sql/bench_np47_test.go` (new):** 14 benchmarks (FK DML in a rolled-back block over
  `np47BenchDB`, streaming over the shared `orders`); `TestMain` removes `np47Dir`.
- **Corpus `sql/difftest/corpus/9t_executor_streaming.sql` (new):** passes against PG17.
- **Mutants:** 36, 30 caught. First run: 4 didn't build, and 7 non-equivalent survivors
  were all in code both twins share; the expected-value tests killed them on the re-run.

## Measurements

- **Base:** `git archive fe8c437` into the scratchpad, `go.work` with
  `~/projs/go/btypedb` and `./pgwire`, `bench_np47_test.go` and the updated
  `bench_deeplook_test.go` copied in. Binaries prebuilt (`bin/{sql,pgwire,root}.{base,head}`).
- **Run:** `ab.sh`, base and head alternating, order swapped each round, sql, pgwire and
  root suites, × 6 (45 minutes). benchstat built from the module cache's x/perf.
- **Probes:** a CPU profile diff of `DLCatalogColumns200` (bytdb's share even, rest
  runtime noise); `DLEngineGetParallel` B/op and allocs unchanged (303 B, 6); a memprofile
  of the prepared point select (37 allocations under `Stmt.Exec`, broken down in the plan).

## Wire check (head vs base vs PG17)

- **Setup:** head bytdbd on :5439 and base (`fe8c437`) on :5440, `-sync never`, fresh
  dbs; PG17 schema `np47` (dropped at the end); both servers stopped afterwards.
- **Steps (120):** the 9t corpus in order, then FK DML with parameters (inserts,
  rotations, refused moves, cascades), parameterized LIMIT/OFFSET on DISTINCT, UNION ALL
  and grouped top-N, LIMIT 0, point selects and a ranged UPDATE ... RETURNING.
- **Result:** 209 runs; head = base except LIMIT 0 (3 runs, now matching PG17); 183
  match PG17; 23 differ the same way on base: N-147 (`LIMIT $1` inside a derived table
  or CTE takes a text parameter) and N-148 (two FKs to one parent, NO ACTION created
  before CASCADE), plus rows that drift after N-148's delete. Stress: 16 × 300 per
  server, 0 mismatches.

## Found on the way

- **N-145:** some UNION chains holding an INTERSECT fail with `relation "*derived*1"
  does not exist` (on base too).
- **N-146:** a point get decodes every column (5 of the point select's 39 allocations);
  needs a masked `Txn.Get` (new API).
- **N-147:** `LIMIT $n` inside a derived table, CTE or UNION chain gets a text parameter
  in the extended protocol.
- **N-148:** two FKs from one child to one parent with different ON DELETE actions:
  Postgres's answer depends on creation order.

## Decisions

- **`Txn.Exists` only for an exact primary-key equality**, so a unique key that contains
  the PK still checks its other columns. Equivalent to Get plus filter because FK
  columns have the referenced types.
- **Skip DELETE's parent re-check, keep UPDATE's:** a DELETE writes no row that could
  carry a removed unique key; UPDATE rotations need it.
- **UNION ALL arms past the limit run under LIMIT 0** (not statically described), so
  their types are exactly what execution gives. Accepted difference: a literal in a
  skipped arm that would fail conversion no longer errors (bytdb converts per row).
- **Stream only the plain DISTINCT shape**; aggregate and window DISTINCT keep
  collect-then-dedup.
- **Inline `binds` of four with a map fallback**, so long OR chains keep map lookups.
- **Masked point gets deferred to N-146** rather than adding engine API in NP-47.
- **N-144 closed** on the re-measure (below NP-46's base); Linux not re-run.
- **One commit, by `/sess-wrap`.**

## Gotchas learned

- **Twin oracles can't see mutants in code both twins run.** Every survivor of the first
  mutation run was such a mutant; expected-value tests are needed beside them.
- **A primary-key swap fails mid-statement in Postgres too**; test end-of-statement FK
  checks with a rotation (1 → 9, then 3 → 1).
- **pdqsort is stable for under 12 elements** (insertion sort), so a stable-vs-unstable
  test needs more groups than that.
- **A `go test -memprofile` run leaves `<pkg>.test` in the package directory**; remove it.
- **psql's `-c` doesn't run `\bind`**; pipe the statements on stdin instead.
- **`serr` errors keep DETAIL in `UserFields()`**, not in `Error()`.
- **The installed staticcheck was built with go1.23** and refuses this module; build
  v0.8.2 from the module cache.

## Commands

- **A/B:** `/private/tmp/claude-501/s/101324734671/scratchpad/np47/ab.sh`; results
  `base.*.txt`, `head.*.txt`, `benchstat.{sql,pgwire,root}.txt` beside it.
- **Mutants:** `.../np47/mutants.py [index ...]`.
- **Wire check client:** `.../np47/wire/` (`GOWORK=off GOFLAGS=-mod=mod go run .
  <repo>/sql/difftest/corpus/9t_executor_streaming.sql` with `bin/bytdbd.head` on :5439
  and `bin/bytdbd.base` on :5440); output `.../np47/wire.out`.
- **difftest:** `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 -run TestCorpus .`

## Next

Closed: N-144. Declined: None. Raised: N-145, N-146, N-147, N-148. Deferred: None.
Promoted: None. Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.

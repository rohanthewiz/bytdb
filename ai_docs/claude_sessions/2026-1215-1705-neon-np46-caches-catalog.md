# Session: neon-relia-perf NP-46, caches, catalog builds and multicore scaling

- **Date:** 2026-12-15
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 6: NP-46; results in Phase 8's
  "Measured")
- **Base:** `e21f4cb` (N-130's docs; NP-45 itself is `88fe390`)
- **Machine:** Apple M3 (8 cores: 4 performance, 4 efficiency), with docker
  `bytdb-pg17` (PostgreSQL 17.11) on :55433.
- **Commits:** one, at the user's request: the NP-46 change, its tests, benchmarks and
  corpus, the docs, the plan, the next-list and this doc together.

## Summary

The user asked to "do NP-46 of the plan". NP-46 changes how fast catalog queries,
checks, defaults and views run and how the parse cache scales across cores, never what they
return, so each part has an oracle against the old path or an independent statement.

- **The block's DB** keeps the catalog memo and the parse cache (BEGIN used to drop both).
  Memo rows are built from the latest catalog whatever statement triggers the build.
- **Catalog builds:** `pg_indexes` is O(T·I) (was O(T²·I)); `pg_settings` computes its
  live values once; twelve constant catalogs are built once per process.
- **Per-descriptor cache** of typed CHECKs and literal defaults (`desccache.go`).
- **View bodies** parse through the parse cache, which is now **lock-free** (NP-45's
  `boundedCache`, not the plan's RWMutex).

Measured against `e21f4cb` on the M3, alternating base and head on every run (× 6):

| Benchmark | Before → after |
|---|---|
| catalog queries inside a block | −85% / −76% (allocations −99% / −98%) |
| `pg_indexes` build, 200 tables | 5.42 → 0.225 ms (−96%) |
| `pg_proc` by name / `pg_description` / `pg_type` | −84% / −84% / −45% |
| `pg_settings` | −18% |
| prepared insert, 3 checks + 6 defaults | −15% (115 → 58 allocations) |
| prepared update with checks | −9% |
| view point select | −34% |
| parse-cache hit, 8 goroutines | 83 → 2.5 ns |
| the 85 existing sql benchmarks, pgwire | flat |
| **unprepared point select, 8 goroutines** | **+14.7% (N-144)** |

**The one regression (N-144)** is the unprepared point select from 8 goroutines: +4..15%
on the M3, flat to 1% faster at GOMAXPROCS 1-4. Profiles put the waiting in the runtime's
own locks (allocator, sweep, scheduler), not in bytdb; the old mutex parked goroutines and
so thinned the queue on those locks. A docker Linux run was too noisy to decide. The user
chose to keep the lock-free cache.

**Gates:** the PG17 difftest passes with the new `9s_catalog_caches.sql` (two older
differences pinned, N-141 and N-142). A three-way wire check (head, base, PG17) over 567
runs has head equal to base everywhere, and a 16-connection stress had no mismatch.

## Changes

### The block's DB (`sql/session.go`)
- BEGIN copies the session's whole `DB` and sets `tx`. It used to name five fields and
  left out `cat` (the catalog memo) and `parses` (the parse cache).

### Catalog memo (`sql/catmemo.go`)
- `sysRows` serves static tables from `staticRows`, and builds byVersion rows on a copy
  of the DB with `tx` and `vtabs` cleared, so the rows come from the latest catalog.

### Static catalogs (`sql/syscat.go`, `syscat_more.go`, `syscat_psql.go`)
- `sysTableDef` gains `static`, `once` and `built`; `staticRows` builds with a nil DB.
- Twelve tables are marked static.

### pg_indexes and pg_settings (`sql/expr.go`, `syscat_more.go`, `sessinfo.go`)
- `formatIndexDef(desc, name, cols, descs, unique)` is `indexdef`'s formatting; pg_indexes
  calls it directly.
- `settingGetter` computes the live parameters once; `settingValue` calls it.

### Checks and defaults (`sql/desccache.go` new, `sql/exec.go`)
- `derivedFor(desc)` → `*descDerived` in a `boundedCache[*bytdb.TableDesc](256)`.
- `cachedChecks` / `cachedDefaults` (each under its own `sync.Once`); `columnDefault`
  split out of `columnDefaults`; `shareableDefault`.
- INSERT, UPDATE and `resolveSetDefaults` use the cached forms. ALTER COLUMN TYPE,
  `checkColumnUnmentioned` and `VerifyChecks` keep `tableChecks`.

### View bodies (`sql/views.go`)
- `parseView` parses through `d.parse`; used by `materializeView`, `staticView` and
  `viewsWriteSequences`.

### Parse cache (`sql/parsecache.go`)
- `parseCache{c *boundedCache[string]}`; `parse` loads, else parses and stores, returning
  the stored winner; `get` for tests. `parseEntry.query` and the `container/list` LRU
  are gone.

### Test hooks
- `parseHook` (parser.go), called with every text `parseNoticed` parses.
- `descDerivedOn` (desccache.go) turns the descriptor cache off.

### Docs
- **`docs/architecture.md`:** the parse cache's lock-free generations, the per-descriptor
  cache, and the catalog memo in blocks and static catalogs.
- **The plan:** NP-46's Measured entry (table, the regression, differences from PG17,
  mechanisms as built, tests, corpus).
- **`next-list.md`:** NP-46 done entry under N-112; N-140..N-144 raised; next ID N-145.

## Tests, benchmarks, corpus

- **`sql/np46_test.go` (new):** 14 tests, listed in the plan's entry. The ones that took a
  second attempt:
  - `TestNP46BlockCatalogFollowsLatest` was meant to catch memo builds that read the
    block's snapshot. It can't: view columns come from `describeSelect` (latest
    catalog), and the typing pass tolerates a missing table, so no snapshot difference
    shows. Probed with ADD COLUMN, a view over a table the snapshot lacks, and ALTER
    COLUMN TYPE under a view. The guard stays; its mutants are recorded as equivalent.
  - `TestNP46ViewBodiesParsedOnce` uses a new `parseHook` to count parses of view texts:
    the first test (text is in the cache) let any single `parseView` site revert.
  - `TestNP46MutableDefaultsNotShared` builds its descriptor by hand, because no CREATE
    TABLE stores a bytea or uuid literal default (N-140).
- **`sql/parsecache_test.go`:** `TestParseCacheLRU` now tests generations (a working set
  survives 5 generations of one-off texts; the size stays near two generations).
- **Mutants:** 27, of which 23 were caught; the 4 survivors are equivalent (see the plan).
- **`sql/bench_np46_test.go` (new):** 12 benchmarks over `np46BenchDB` (200 tables with 3
  indexes each, `ck` with checks and defaults, `vt` behind view `vv`). `TestMain` removes
  `np46Dir`.
- **Corpus `sql/difftest/corpus/9s_catalog_caches.sql` (new):** passes against PG17. The
  harness gives each file its own schema on Postgres, so the queries name no schema and
  strip it from `indexdef` with `regexp_replace`.

## Measurements

- **Base:** `git archive e21f4cb` into the scratchpad, `go.work` pointing at
  `~/projs/go/btypedb`, the new benchmarks copied in. Binaries prebuilt.
- **Run:** `ab.sh`, base and head alternating on every run, order swapped each round,
  sql and pgwire suites, × 6 (30 minutes).
- **The parallel regression:** `-test.cpu 1,2,4,6,8` (flat to −1% up to 4, +4..6% at 6-8);
  GOGC=400 (both faster, head still ~10% behind); mutex/block/CPU profiles (runtime locks
  only; 2.8 of 8 cores busy). Linux (`golang:1.26.1` docker, 8 vCPUs, cross-compiled test
  binaries): spreads of 100%+, undecided; the machine slept during that run.
- **Probes:** `tableChecks` 1.5 µs / 39 allocations for three checks, `columnDefaults`
  0.5 µs / 21 for six defaults, a four-column view's parse 2.5 µs / 49.

## Wire check (head vs base vs PG17)

- **Setup:** head bytdbd on :5439 and base (`e21f4cb`) on :5440, `-sync never`, fresh
  dbs; PG17 schema `np46` (dropped at the end). Two connections per server.
- **Steps (333):** the 9s corpus in order; ORM/psql introspection (columns, `pg_indexes`,
  constraints, attributes, `pg_get_constraintdef`) of 30 tables in a block, a read-only
  block and autocommit; a read-only block across another connection's ADD COLUMN, CREATE
  TABLE and CREATE VIEW; `pg_settings` with SETs and in a block; prepared INSERT/UPDATE
  through pgx's statement cache across SET DEFAULT, ADD/DROP CONSTRAINT; a view dropped
  and recreated under a prepared SELECT.
- **Result:** 567 runs; head = base on all; 380 match PG17; 187 differ the same way on
  base (listed in the plan). Stress: 16 connections × 300 statements per server, 0
  mismatches.

## Found on the way

- **N-140:** uuid, bytea and citext literal defaults are stored as `null` (inserts get
  NULL); timestamp and date defaults are stored as the engine's integer and shown raw in
  `column_default`. Root: `renderLit` renders the coerced value.
- **N-141:** `pg_get_indexdef(oid, n, true)` doesn't quote the column name.
- **N-142:** catalog functions have no result type (`regexp_replace(pg_get_indexdef(..))`
  is 42883).
- **N-143:** `pg_settings` names are all lower case.
- **N-144:** the parallel point-select regression above.

## Decisions

- **Lock-free generations instead of an RWMutex with a clock bit** for the parse cache:
  RLock writes a shared word, the cost NP-40 removed from the descriptor cache. At most
  about 1,024 trees are held, against 512 before.
- **Descriptor pointer as the cache key** instead of a version: DDL publishes a new
  `*TableDesc` and never mutates a served one. DDL paths that edit a clone keep the
  uncached `tableChecks`.
- **Typed check trees shared across goroutines**, the first typed trees to be. Safe
  because checks have no parameters (N-045's objection) and evaluation writes nothing into
  nodes; `-race` test with 8 writers.
- **Mutable default values stay per statement** (`shareableDefault`), though no literal
  default produces one today (N-140).
- **Kept the `tx`/`vtabs` clearing on memo builds** although no visible case needs it: it
  makes catmemo's "at least as new as v" true by construction.
- **Kept the lock-free parse cache despite N-144:** recommended, and the user agreed.
- **One commit, at the user's request**, after the decision on N-144.

## Gotchas learned

- **The difftest runs each corpus file in its own Postgres schema:** never filter on
  `'public'` or compare text that embeds a schema.
- **Removing a lock can slow a parallel benchmark** whose real bottleneck is the runtime
  allocator: the lock was thinning the queue on the runtime's own locks.
- **The macOS CPU profiler piles samples onto syscalls** (the WAL write was 83% of an
  insert profile); time small functions with a direct micro-benchmark instead.
- **Python `%` formatting** breaks on text with percent signs; substitute placeholders.

## Commands

- **A/B:** `/private/tmp/claude-501/s/820762236576/scratchpad/np46/ab.sh`; results
  `base.sql.txt`, `head.sql.txt`, `benchstat.sql.txt`, `benchstat.pgwire.txt` beside it.
- **Wire check client:** `.../np46/wire/` (run `GOWORK=off GOFLAGS=-mod=mod go run .
  <repo>/sql/difftest/corpus/9s_catalog_caches.sql` with `bytdbd.head` on :5439 and
  `bytdbd.base` on :5440); output `.../np46/wire.out`.
- **Mutation helper:** `.../np46/mutate.py <file> <old> <new> <test regex>`.
- **difftest:** `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 -run TestCorpus .`

## Next

Closed: None. Declined: None. Raised: N-140, N-141, N-142, N-143, N-144. Deferred: None.
Promoted: None. Moved: None. Updated: N-112. Full list: `ai_docs/todo/next-list.md`.

# Session: neon-relia-perf NP-40, lock-free descriptor cache

- **Session ID:** ce7b300b-fbf9-4cd3-a03b-93fdd0249295
- **Date:** 2026-12-14
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 5: NP-40; results in Phase 8's "Measured")
- **Base:** `28251e3` (NP-39)
- **Commits:** one, at the user's request (`/sw`): the NP-40 change, its tests, the plan,
  the next-list and this doc together. `/verify` was rerun on the final tree just before it
  (all pass; 484 `0A000` retries in 7,080 reads, see N-120).

## Summary

NP-40 takes the lock and most allocations off table resolution. Every one-shot `Get`,
`Insert` and `Delete`, every transaction's first use of a table, and every statement whose
`TableShared` memo misses goes through the descriptor parse cache. The cache used to be an
RWMutex-guarded map, and every lookup rebuilt the descriptor key (about 4.5 allocations).
Now a cached table resolves with no lock and no allocation.

The biggest win came from the catalog walks. Every SQL DELETE, and every UPDATE that changes
a row, walks the whole catalog for the target's inbound FKs. Each table in that walk cost a
name decode, a key rebuild and a second `Get`, and the result was then deep-copied. An
UPDATE of a referenced parent in a 203-table schema went 1,719 → 79 allocations, −71% time.
`EngineGet` went 11 → 6 allocations (−15%, −18% in parallel). Every point select, insert and
wire point read lost 5 allocations. The tests, `-race`, the 51 PG17 difftest files and a
`/verify` wire check pass.

## Engine (root)

- **The cache now has two levels** (`Engine.descCache`, with a diagram in its comment):
  - `atomic.Pointer[map[string]*descSlot]`, a copy-on-write map. It is replaced whole only
    when a name is added (its first resolution after CREATE or RENAME) or evicted (DROP,
    RENAME), under `cacheMu`, now a plain `sync.Mutex` that only those writers take.
  - Each `descSlot` holds `key` (the name's `descKey`, built once) and
    `ent atomic.Pointer[descCacheEntry]`. A DDL's re-parse swaps `ent` in place: O(1), no
    lock, no map copy.
  - `Open`/`loadCatalog` builds the whole map and publishes it once. Storing table by table
    would have been O(N²).
- **`descCacheEntry.blob` is now btypedb's own `[]byte`,** not a string copy. btypedb
  returns the slice it stores. `Set` keeps the caller's slice, replay clones each value, and
  nothing writes into a stored descriptor value. So `sameBlob` compares
  `&a[0] == &b[0]` first and falls back to `bytes.Equal`. A miss no longer copies the JSON.
- **`tableFromView`** takes the key from the slot when the name is cached, otherwise calls
  `descKey`. It ends in the new **`descFromBlob(name, blob)`**: cache hit, or parse and
  `cacheStore`.
- **`cacheStore(slot, name, blob, desc)`:** a known slot swaps its entry. A new name repeats
  the lookup under the lock before copying, so two writers can't make two slots for one
  name. **`cacheEvict`** clones the map without the name.
- **`descKey`** builds into a `[descKeyBufCap]byte` stack buffer (`appendDescKey` =
  `appendIndexPrefix` + the new `tuple.AppendString`), so the result string is its only
  allocation. `descKeyBufCap` = prefix + tag + `MaxIdentLen` + terminator.
- **`descNameFromKey(k)`:** for a name with no 0x00, the name is a substring of the key
  between `descKeyHead` (prefix + string tag) and `descKeyTail` ("\x00\x01"). No decode and
  no allocation. Names holding 0x00 go through `tuple.Decode`. Keys outside the head are
  `ok == false`. `descKeyName` (error reports, `Tables`, `TableNames`) uses it.
- **Catalog walks:** `referencingFKs` (`fk.go`) and `DropTables`' dependent walk (`drop.go`)
  range `Ascend`'s `(k, blob)` and call `descFromBlob`, with no second `Get`. A key that is
  not a descriptor key is skipped, which is what the old lookup by an undecodable name
  amounted to.
- **New public API:**
  - `Txn.ReferencingFKsShared(table)`: the transaction's memo itself, holding the shared
    descriptors. It is read-only, like `Row.Desc` and `TableShared`. `ReferencingFKs` keeps
    returning copies. Both sit on the new `referencingFKsMemo`.
  - `tuple.AppendString(buf, s)`: one ascending string element, with no boxing.
  - **The next release notes must list both,** alongside NP-38/NP-39's API.

## SQL layer

- All four `ReferencingFKs` callers now call `ReferencingFKsShared`: DELETE (`exec.go`),
  TRUNCATE's check, the cascade worklist and `parentKeyRecheck.note` (`fk.go`). Checked
  first: they only read `r.Child`/`r.FK` (names, ordinals, `planScan`, `tableEnv`), which
  is what they already do with `TableShared` descriptors.

## Tests

- **Root, in `np_phase5_test.go`:**
  - `TestNP40DescKeyEncoding`: `descKey` matches the old `mustEncode` bytes for 10 names
    (empty, Unicode, 0x01/0xFF, names holding 0x00, 63 bytes, 103 bytes).
    `descNameFromKey` reads each back. It rejects 8 non-descriptor keys (seq, view, prefix
    alone, head alone, cut terminator, trailing garbage, a fourth element).
  - `TestNP40DescKeyAllocs`: `descKey` costs exactly 1 allocation up to 63 bytes, and
    `descNameFromKey` costs 0.
  - `TestNP40SameBlob`: covers the pointer shortcut and its fallbacks.
  - `TestNP40CachedResolutionAllocs`: a cached `tableFromView` allocates 0 and returns the
    same pointer. `referencingFKs` allocates the same over 12 tables as over 52.
  - `TestNP40CacheFollowsSnapshots`: an old and a new snapshot alternate on one slot, and
    each gets its own schema. The slot is not replaced and the map does not grow.
  - `TestNP40CacheEvictsDroppedNames`: 20 create/drop cycles leave the map at its size.
    RENAME evicts. A re-created name gets its new schema.
  - `TestNP40OpenFillsCache`: `Open` publishes every slot with the stored key and btypedb's
    own slice (pins the pointer-identity premise). The first resolution after `Open`
    allocates 0.
  - `TestNP40CacheConcurrentDDL`: 8 readers on raw snapshots against 30 ALTERs plus
    create/rename/drop churn. Each resolution matches the parse of its snapshot's bytes;
    this is the memory-safety check under `-race`.
  - `TestNP40ReferencingFKsShared`: shared `Child` == `tx.TableShared`, copies are distinct
    but equal, two FKs of one child share one copy, mutating a copy reaches nothing, the
    second call returns the memo, and a closed transaction gives `ErrTxClosed`.
- **tuple:** `TestNP40AppendString`: identical to `Append` for 7 strings, round-trips, and
  allocates 0 into a buffer with room.
- **sql:** new `BenchmarkDLUpdateFKParent200` in `bench_deeplook_test.go`.
- **Verified:**
  - `go test ./...` (root module and pgwire).
  - `-race` on root, sql, stdlib and tuple.
  - The difftest's 51 corpus files against PG17.
  - `/verify` over pgx: FK RESTRICT/CASCADE (to a grandchild) on DELETE and UPDATE, on
    both protocols. Also enforcement after ALTER and RENAME of the child, TRUNCATE refused
    then allowed, re-create under dropped and renamed-away names, and 7,048 reads on 4
    connections during 30 ALTERs plus 90 create/rename/drop DDLs, all in a 120-table
    schema. Rerun on the final tree before the commit: all pass.

## Measurements

`git archive 28251e3` into the scratchpad with a `go.work` pointing at the btypedb clone,
the new benchmark copied into the base tree, each side's binaries built once, then base and
head run alternately in two rounds of `-count=3` (Apple M3, p ≤ 0.05 unless marked ~):

| Benchmark | Time | Allocs/op |
|---|---:|---:|
| root EngineGet | −15.0% | 11 → 6 |
| root EngineGetParallel | −17.6% | 11 → 6 |
| root WriteTxnOneInsert / UpdateUnindexedCol / InsertIndexed | ~ | −5 each |
| sql UpdateFKParent200 (new) | 69.6 → 20.1 µs (−71.2%) | 1,719 → 79 |
| sql PointSelectPrepared | −4.2% | 69 → 64 |
| sql other point / IN-list selects | ~ to −4.3% | −5 each |
| sql 100k scans and joins | ~, except below | same |
| pgwire WirePointRead / Unix | ~ | 103 → 98 |

Two results came out slower although nothing they run per row changed. The first run gave
CountSum100k +3.4% and GroupBy100k +1.3%. A focused rerun (4 alternating rounds of
`-count=4`, n=16) gave +0.86% and +0.68%. That is ~75 µs per statement against a change of
under a microsecond per statement, so the cause is most likely code layout. It is recorded
in the plan, not investigated further.

## Decisions

- **Per-name slots instead of a flat copy-on-write map.** A flat map would copy all
  entries on every DDL's re-parse, and on every old-snapshot/new-snapshot ping-pong. The
  slots make those O(1), and only new and evicted names copy the map.
- **The slot caches the key too,** which goes past the plan's "1-alloc `descKey`": a hit
  needs no key at all.
- **`TableShared`'s `latestMu` was left alone.** The plan names only `cacheMu`, no parallel
  SQL benchmark exists to show the problem, and the memo's shape (rebuilt per catalog
  version, memoizes absent names) does not suit a flat copy-on-write map. Raised as N-119.
- **The wire check's `0A000`s are not NP-40's.** pgx's statement cache gets 0A000 after
  ALTER, which matches Postgres. Even one-round-trip extended reads got 5–7% `0A000` while
  ALTERs ran. The baseline build gives the same rate (365 in 7,039 vs 376 in 7,048).
  Postgres would make the ALTER wait on the readers' locks instead. Raised as N-120.
- **A primary-key swap (`UPDATE ... SET id = CASE ...`) gives 23505,** and PG17 does too
  (the key is not deferrable). The wire check expects that.

## Gotchas learned

- **Storing a string result in an `any` sink costs an allocation** that `AllocsPerRun`
  charges to the call. Use a typed sink.
- **pgx caches every statement by default, even one with no arguments,** so after DDL a
  "simple" `Query` still runs a cached prepared statement. Pass
  `pgx.QueryExecModeSimpleProtocol` explicitly.
- **pgx's `QueryExecModeDescribeExec` takes two round trips,** so an ALTER can land between
  Describe and Bind. `QueryExecModeExec` takes one.
- **The LSP's diagnostics lag behind edits made through the shell** and report stale
  signatures. `go build` is the authority.

## Commands

- **A/B script:** `/private/tmp/claude-501/s/291087987909/scratchpad/np40/ab.sh`, with the
  base tree, binaries, `out/` and the focused rerun's `out2/` next to it. The scratchpad may
  be cleared.
- **benchstat, from the repo:**
  `GOFLAGS=-mod=mod go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e -table '' -row .name base=… head=…`
- **difftest:**
  `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@localhost:55433/postgres?sslmode=disable' go test -count=1 .`
- **Wire check client:**
  `/private/tmp/claude-501/s/291087987909/scratchpad/np40/verify/client/main.go`
  (pgx v5.10.0; bytdbd on 127.0.0.1:5439).

## Next

Closed: None. Declined: None. Raised: N-119, N-120. Deferred: None.
Promoted: None. Moved: None. Updated: N-112.
Full list: `ai_docs/todo/next-list.md`.

# Plan: bytdb reliability and performance audit (`neon-relia-perf`)

- **Created:** 2026-12-10
- **Baseline:** `bytdb` `b245bcb` (branch `roh/neon-perf-relia`, main at `b245bcb`); ~76.6k non-test Go LoC across root engine, `tuple/`, `decimal/`, `interval/`, `jsonb/`, `citext/`, `sql/`, `pgwire/`, `stdlib/`, `replicate/` (`s3/`), `pgwire/cmd/bytdbd/`, `pgwire/cmd/bytdb/`.
- **Methodology:** Four parallel full-source audits (core engine + data types, SQL frontend + built-ins + syscat, SQL planner + executor + session, wire + stdlib + replication + CLI/daemon) combined with live `go test -benchmem` and `pprof` CPU/allocation profiling across 10 core benchmarks, followed by direct line-by-line verification of every finding against current source.
- **ID scheme:** Items are numbered `NP-01` … `NP-50` so they do not collide with `N-xxx` in `ai_docs/todo/next-list.md` or `D-xx` in `ai_docs/todo/2026-1109-deep-look-remediation-plan.md`.
- **Effort scale:** **S** = under half a day, **M** = 1–2 days, **L** = 3–5 days.

---

## Executive Summary

| Phase | Theme | Items | Effort | Highest-impact outcomes |
|---|---|---:|---|---|
| **1** | Critical crashes, deadlocks, data loss & security | `NP-01`–`NP-09` (9) | M–L | Fixes permanent row corruption on `1e-16383` numeric, `replicate.assemble` deadlock on cancel, `bytdbd` broken graceful shutdown, `pgwire` `WaitGroup` race, extended-protocol batch atomicity, `stdlib` wrong-key bypass, and OCC counter resurrection |
| **2** | Remote process kills, panics & DoS/OOM bombs | `NP-10`–`NP-19` (10) | M–L | Closes fatal stack overflows (`EXPLAIN`, `DEFAULT`), 400-byte `4^N`/`2^N` AST/parser hangs, 30-byte `numeric`/`bit`/`jsonb`/`repeat`/`lpad` OOM & panic bombs, 12-byte 2.6 MiB wire `Bind` DoS, 8 unchecked type-assertion panics, and uninterruptible O(N²) loops |
| **3** | Silent wrong results, txn & isolation correctness | `NP-20`–`NP-29` (10) | L | Fixes `ALTER TABLE IF EXISTS` / `nextval` read-only bypasses, ambiguous inner columns resolving outward, cross-type numeric hash-join/DISTINCT misses, `ADD CHECK` untyped backfill, `HAVING` stripping `FILTER`/`ORDER BY`, `SELECT DISTINCT` dropping `NULLS FIRST/LAST`, calendar-month window corruption, `ON CONFLICT` coercion misses, forward-scan SERIALIZABLE over-claiming, and bare-DB `txid`/advisory-lock races |
| **4** | Wire, driver, replication & CLI hardening | `NP-30`–`NP-36` (7) | M–L | Hardens `pgwire` shutdown deadlines / `r.bad` / portal lifecycle / binary date-timestamp overflow, `stdlib` `ResetSession` & `±infinity` scanning, S3 retries & resumable `Restore`, `ListenUnix`, `bytdb` dollar-quotes & `.describe` |
| **5** | Core engine & tuple hot-path performance | `NP-37`–`NP-41` (5) | M–L | Zero-decode/re-encode `rowFromIndexEntry`, eliminates `coerce`/`normalizeFloat` boxing, SIMD `scanEscaped`, skip unneeded PK decode + borrowed scan rows, lock-free descriptor cache, fixes O(N²) `FormatJSONB` |
| **6** | SQL planner & executor performance | `NP-42`–`NP-47` (6) | L | Eliminates 44–94% of hash-join/`GROUP BY` allocs, O(N) sliding window frames & 1× `orderVals`, `foldCastPred` + `bytea`/`IS NULL` pushdown, pre-bound `*ExCol`, cached `zoneLocation`/`LIKE`/`tableChecks`, fixes `s.sdb` dropping `cat`/`parses`, `O(T²·I)` `pg_indexes`, and prepared point-select overhead |
| **7** | Wire, driver, replication & CLI performance | `NP-48`–`NP-50` (3) | M | Eliminates `readBody` 3-alloc/728 B tax per frame, streaming wire `SELECT` (37.8 MB → ~64 KB on 100k-row scans), S3 `MaxIdleConnsPerHost: 16` + 4× less `Get` RAM churn, batched `.import` |
| **8** | Verification, fuzzing & benchmark gates | Gate | M | Regression tests + `-race` + fuzz corpus + `sql/difftest` vs Postgres 17 + `benchstat` before/after |

### Baseline: What Held Up Well (Excluded from Scope)

- **Core storage/WAL & parse-cache immutability:** Copy-on-write AST discipline in `parseCache` (`maxCachedQueryLen = 8 KiB`), OCC retry reset in `DB.run`, `scanProbes` reverse key order, `inListSet` NULL handling, and `tuple` canonical encodings for `Interval`/`CIText`/`JSONB`/`Decimal` (single-type) all verified clean.
- **Documented non-goals deliberately excluded:** Items settled in `docs/gotchas.md` and `ai_docs/todo/next-list.md` (e.g., `N-005` embedded `ErrTxConflict` raw return, `N-006`/`N-007` correlated subquery decorrelation/memo scope, `N-008` unindexed FK child scans, `N-010`/`N-011` multi-action `ALTER`, `N-045` typed-tree caching on prepared statements, `N-052` `round(int)` type, non-transactional DDL, `SET LOCAL` folding to session scope).
- **Profiling caveat (`../btypedb` via `go.work`):** Local `go test` runs resolve `github.com/rohanthewiz/btypedb` to `../btypedb` via `go.work`. In our M1 Pro benchmark run, `btypedb` exhibited `dbState.copy` and `RWMutex` contention on `BenchmarkDLEngineGetParallel` (1,256 ns vs ~200 ns documented for `btypedb v0.11.0` in N-046). All performance findings below strictly target `bytdb`'s own profiled CPU/allocation hotspots, not `btypedb` internals.

### Live Benchmark & `pprof` Baseline (Apple M1 Pro, `go1.26.1`)

| Benchmark | Measured | B/op | allocs/op | Top `bytdb`-owned `pprof` hotspots |
|---|---:|---:|---:|---|
| `BenchmarkDLCountSum100k` | 16.1 ms | 9.61 MB | 299,874 | `decodeRowCols` (38.3% allocs, 35.2% CPU) + `tuple.decodeOne` (35.7% allocs — decodes unused PK `id`!) |
| `BenchmarkDLGroupBy100k` | 29.1 ms | 20.87 MB | 747,407 | `aggScanGroups.func1` (44.5% cum allocs: `keyVals` + `hashKey` + `AppendUint64` per row) + `decodeRowCols` (34.8%) |
| `BenchmarkDLStringAgg100k` | 46.1 ms | 41.99 MB | 1,037,361 | `aggScanGroups.func1` (45.6%) + `decodeRowCols` (33.4%) + `accum.collect` (14.7% buffering `[]aggItem`) |
| `BenchmarkDLHashJoin` | 38.7 ms | 32.75 MB | 987,139 | `hashJoinKey` (44.7% cum allocs: `ks`, `int64→float64` `normalizeFloat`, `AppendUint64`, `string(kb)`) + `decodeRowCols` (25.0%) |
| `BenchmarkDLIndexNLJoin` | 72.3 ms | 35.95 MB | 1,092,210 | `decodeRowCols`/`decodeOne` (46.3%) + `rowKey` (9.3%) + `coercePK` (8.6%) + `coerce` (5.2%) + forward-scan overrun decode |
| `BenchmarkDLPointSelectPrepared` | 2.94 µs | 4,552 B | 74 | `prepareFrom` (20.1%) + `buildScope` (13.1%) + `planScanOrdered` (9.0%) + `Txn.table`/`descKey` (7.7%) + `conjuncts` (5.4%) + `newSubMemo` (4.8%) |
| `BenchmarkDLCatalogAttributes200` | 172.8 µs | 86.9 KB | 6,260 | **`hashJoinKey` = 94.24% of ALL allocations** (47.9M / 50.8M objects) & 25.7% CPU |
| `BenchmarkDLEngineGetParallel` | 1,256 ns | 671 B | 17 | `descKey` (28.6% allocs) + `decodeRowCols` (12.6%) + `coercePK`/`coerce` (12.5%) + `cacheMu.RLock` contention |
| `BenchmarkDLWireScan100kText` | 51.4 ms | 37.78 MB | 799,867 | Full 100k-row `[][]any` materialization before first byte sent (`decodeOne` 54.3% + `sortOffsetProject` 13.5% + `decodeRowCols` 13.0%) + 34.8% CPU in TCP flush wait |

---

## Decisions Needed Before Starting

| # | Question | Recommendation |
|---|---|---|
| **Q1** | `pgwire` `Execute` with `maxRows > 0` (`NP-30`): implement portal suspension or return `0A000`? | **Implement portal suspension** (store `res *sql.Result` + `cursor` on `portal`, emit `PortalSuspended` `'s'`). `bytdb` already materializes `res.Rows`, so this is ~60 lines and unblocks JDBC `setFetchSize` / asyncpg / psycopg3 cursors without double-execution. (Rejecting with `0A000` is the smaller S-sized alternative if preferred.) |
| **Q2** | `stdlib` `ResetSession` (`NP-33`): reset all session state (`SET`, advisory locks, `lastval`/`currval`) when a pooled connection is reused? | **Yes.** Add a fast `Session.Reset()` (no-op fast path when nothing was set, otherwise matching `DISCARD ALL`). Leaving `default_transaction_read_only`, `statement_timeout`, or advisory locks across pool borrows violates `database/sql` expectations. |
| **Q3** | `stdlib` `convert()` for `±infinity` `date`/`timestamp` (`NP-33`): return `"infinity"`/`"-infinity"` string or return a scan error? | **Return `"infinity"` / `"-infinity"` string.** Matches `lib/pq` / `pgx` text fallback: scanning into `string` or custom `sql.Scanner` succeeds cleanly, while scanning into `time.Time` fails loudly instead of silently producing year `5881580`. |
| **Q4** | `IS [NOT] DISTINCT FROM` & `[NOT] BETWEEN [SYMMETRIC]` (`NP-11`): dedicated AST nodes vs capping total parser AST nodes only? | **Dedicated AST nodes** (`ExDistinct`, `ExBetween`) plus a total parser AST node budget as defense-in-depth. Dedicated nodes fix both the `4^N` DAG DoS and volatile `nextval()` 2×–4× double-evaluation cleanly. |
| **Q5** | Wire streaming `SELECT` (`NP-49`): add an internal streaming callback (`ExecSelectStream`) for non-sorting/non-window/non-aggregate `SELECT`s? | **Yes, in Phase 7.** Keeps `Exec` returning `*Result` unchanged for embedded callers while cutting 100k-row wire scan peak memory from 37.8 MB to ~64 KB and overlapping DB scan with TCP I/O. |

---

## Phase 1 — Critical Crashes, Deadlocks, Data Loss & Security

Fix first. Every item here is an active data-corruption, permanent-hang, silent-data-loss, or security bug.

### NP-01 · `tuple.scanDecimal` rejects valid `MaxScale` (16383) decimals with odd digit counts — permanent row corruption · **S**
- **Where:** `tuple/tuple.go:311-318, 441-445`
- **Mechanism:** `decimal.Parse("1e-16383")` is valid (`scale == 16383`). `appendDecimal` encodes its 1-digit mantissa `"1"` as one padded base-100 pair (`10`) with `exp = -16382`; `Insert` succeeds and commits. On read or skip, `scanDecimal` checks `own := 2*len(sc.pairs) - sc.exp > decimal.MaxScale` (`2*1 - (-16382) = 16384 > 16383`) and permanently fails `Get`, `Scan`, `ScanWith` (even with `Cols` skipping the column!), `Update`, indexed `Delete`, and `CreateIndex` with `"tuple: decimal element out of range"`.
- **Repro:** `e.Insert("t", 1, decimal.MustParse("1e-16383"))` → succeeds; next `e.Get("t", 1)` or `e.Scan("t")` fails forever.
- **Fix:** Compute exact significant digit count in `scanDecimal`:
  ```go
  nd := 2 * len(sc.pairs)
  if len(sc.pairs) > 0 && ((sc.pairs[len(sc.pairs)-1]^sc.inv)-1)%10 == 0 {
      nd--
  }
  if own := nd - sc.exp; sc.exp > decimal.MaxIntDigits || own > decimal.MaxScale { ... }
  ```

### NP-02 · Unreachable `errSeqReset` branch in `counterAlloc.reserveLocked` resurrects reset/dropped identity counters in OCC mode · **S**
- **Where:** `seqalloc.go:245-282`; `identity.go:294-306`
- **Mechanism:** Line 249 checks `if raw, ok := tx.Get(key); !ok && owner != nil`, making `else if a.existed { return errSeqReset }` (line 265) **completely dead** for every identity column (which passes non-nil `identityOwner`). When `TRUNCATE t RESTART IDENTITY` commits and deletes the counter key, any concurrent draw before `flushSeqInvalidations()` hits `!ok && owner != nil`, sees table `t` still exists, skips `errSeqReset`, and writes the old watermark + 32 back to KV — erasing `RESTART IDENTITY`. Likewise, `identityOwner` only checks table existence, not column existence, resurrecting an orphaned counter key after `DROP COLUMN`.
- **Fix:** Check `if !ok` first: if `a.existed { return errSeqReset }`, then run `if owner != nil`. Pass `colID` into `identityOwner(e, desc, c.ID)` to also verify `ord := d.colOrdinalByID(colID); ord >= 0 && d.Columns[ord].Identity`.

### NP-03 · Permanent deadlock & goroutine leak in `replicate.assemble()` on context cancellation · **S**
- **Where:** `replicate/restore.go:309-348`
- **Mechanism:** When `ctx` cancels while the dispatcher is waiting at `select { case slots <- struct{}{}: case <-ctx.Done(): }`, the dispatcher sends `results[i] <- fetched{err: ctx.Err()}` and **returns without pushing to `slots`**. The writer receives `f := <-results[i]` (line 342) and unconditionally executes `<-slots` (line 343). If `ctx` was already canceled at `i == 0` (or earlier chunks already drained `slots`), `<-slots` **blocks forever**! Additionally, early returns never wait for in-flight fetch goroutines (up to 6 × 8 MiB buffers).
- **Fix:** Track whether a slot was acquired on `fetched` (or release `<-slots` only inside a worker `defer` / pair slot release with `if f.acquired { <-slots }`), and wait on a `sync.WaitGroup` in `defer` after `cancel()` so no background `store.Get` goroutines outlive `assemble()`.

### NP-04 · Silent data loss on `btypedb.ErrEpochChanged` during `Replicator.ShipNow()` and `Close()` final flush · **S**
- **Where:** `replicate/replicator.go:250-255, 303-316, 340-346`
- **Mechanism:** When compaction flips the log epoch between `LogState()` and `ReadLogRange()`, `shipLocked` returns `nil` ("next ship rolls the generation"). `ShipNow` clears `LastError` and stamps `LastShipTime = now` even though zero bytes shipped. During `Close()`'s final flush (`Run` line 251), there *is* no next tick — `Close()` returns `nil` and silently drops all uncommitted-to-S3 writes.
- **Fix:** On `errors.Is(err, btypedb.ErrEpochChanged)`, loop back to re-read `LogState()` and roll the generation inside the same `shipLocked` call (bounded to e.g. 3 consecutive epoch flips before returning an error).

### NP-05 · `pruneListed` deletes `.wlog` chunks before `manifest.json` and trusts presence of broken manifests · **S**
- **Where:** `replicate/replicator.go:532-568`
- **Mechanism:** Lexicographic S3 listing puts `0000...wlog` before `manifest.json`. `pruneListed` deletes all chunks first and `manifest.json` last; a mid-prune failure leaves a zombie manifested generation with missing chunks. Worse, `newestManifested` only checks whether `manifest.json` is present in `byGen[g]`, not whether `g` has a contiguous chunk chain — so a broken newer generation causes pruning to delete the only intact older generation, leaving the replica permanently unrestorable (`ErrIncompleteReplica`).
- **Fix:** Delete `manifest.json` **first** before deleting any `.wlog` chunk of a pruned generation. Protect the newest generation that has *both* a manifest *and* a valid `contiguousChain(byGen[g])` (and verify against its manifest size if it is the sole candidate).

### NP-06 · `bytdbd` graceful shutdown exits and closes replicator & engine while `srv.Shutdown` is still draining active queries · **S**
- **Where:** `pgwire/cmd/bytdbd/main.go:226, 237, 315-365`
- **Mechanism:** On `SIGTERM`/`SIGINT`, the signal goroutine calls `srv.Shutdown(ctx)`, which immediately closes the listener (`ln.Close()`). That unblocks `srv.ListenAndServe(*addr)` in `main()`, which returns `nil` and **immediately runs `defer repl.Close()` and `defer e.Close()` without waiting for `srv.Shutdown(ctx)` to finish draining active connections**. Also leaks `unixLn` if TCP fails to bind, and `metricsSrv.Close()` does not wait for in-flight `/metrics`/`/healthz` handlers touching `e`.
- **Fix:** Coordinate shutdown completion via a `shutdownDone` channel (or run `ListenAndServe` in a goroutine and drive shutdown in `main()`), enforcing strict order: (1) `srv.Shutdown(ctx)` (all PG queries drained), (2) `metricsSrv.Shutdown(ctx)`, (3) `repl.Close()` (final flush sees every committed write), (4) `e.Close()`. Ensure startup failure closes `unixLn`.

### NP-07 · `pgwire.Server.Serve` vs `Shutdown` `sync.WaitGroup` race & post-close connection execution · **S**
- **Where:** `pgwire/pgwire.go:465-500, 534-570`
- **Mechanism:** `Serve` neither checks `s.closed` inside `s.mu.Lock()` after `Accept()` nor calls `s.wg.Add(1)` while holding `s.mu`. A connection accepted right before `ln.Close()` can race `s.wg.Wait()` in `Shutdown` (causing a `sync.WaitGroup` panic or running `c.run()` against an already-closed `Engine` after `Shutdown` returns `nil`).
- **Fix:** Inside `s.mu.Lock()` in `Serve`: check `if s.closed { s.mu.Unlock(); nc.Close(); return nil }` and call `s.wg.Add(1)` before `s.mu.Unlock()`.

### NP-08 · `stdlib` allows opening an already-open encrypted database with the WRONG encryption key · **S**
- **Where:** `stdlib/stdlib.go:296, 306, 480-490`
- **Mechanism:** `ParseDSN` sets `"encryption_key=set"` in `cfg.signature` for every encrypted DSN. A second `sql.Open` on the same path with a different/wrong key matches `sh.signature == cfg.signature`, increments `sh.refs`, and receives full decrypted access to the open engine.
- **Fix:** Store `keyHash [32]byte` (SHA-256 of the 32-byte key) + `hasKey bool` on `Config` and `shared` (never printed in logs/errors) and verify equality with `subtle.ConstantTimeCompare` in `acquire()`.

### NP-09 · `pgwire` `moreBeforeSync()` breaks extended-protocol batch atomicity on TCP/`4 KiB` buffer boundaries and breaks OCC retries on `Execute`+`Close`+`Sync` · **M**
- **Where:** `pgwire/conn.go:765-774, 1018-1020`
- **Mechanism:** `moreBeforeSync()` checks `c.r.Buffered() == 0` (on a 4 KiB `bufio.Reader`) and `b[0] != msgSync && b[0] != msgFlush`.
  1. A multi-statement `pgx.Batch` with a `> 4 KiB` parameter or a TCP packet boundary after `Execute 1` sees `Buffered() == 0` → statement 1 commits in autocommit even if statement 2 fails before `Sync`.
  2. `Flush` (`'H'`) does not end an implicit transaction in Postgres protocol 3.0, yet `b[0] != msgFlush` breaks atomicity mid-pipeline.
  3. Drivers pipelining `[Parse][Bind][Execute][Close][Sync]` for a *single* statement see `b[0] == msgClose` → spuriously opens an implicit transaction, disabling OCC autocommit conflict retries!
- **Fix:** Invert the sense of peeking so it is a *safe optimization*, never a correctness gate: default extended `Execute` to an implicit transaction (committed/rolled back at `Sync`) **unless** `c.r.Buffered() > 0` proves the remaining pipeline before `Sync` contains only non-executing messages (`msgSync`, or `msgClose` followed by `msgSync`) and no prior `Execute` already armed an implicit transaction.

---

## Phase 2 — Remote Process Kills, Panics & DoS/OOM Bombs

Defenses against tiny malicious or accidental inputs that terminate the server or bypass admission controls.

### NP-10 · Unbounded parser recursion → fatal Go stack overflow (`EXPLAIN`, `DEFAULT`) · **S**
- **Where:** `sql/parser.go:666-723` (`explainStmt`), `sql/parser.go:1304-1315` (`defaultLiteral`)
- **Mechanism:** `explainStmt()` recurses into `p.statement()` without `p.enter()`/`p.leave()`; `defaultLiteral()` recurses on `(` without `p.enter()`/`p.leave()`. Repeating `EXPLAIN` or `DEFAULT ((((...` crashes the process with an unrecoverable Go stack overflow.
- **Fix:** Guard `explainStmt` (or reject nested `EXPLAIN`, matching Postgres) and `defaultLiteral` (iterative paren counter or `p.enter()`/`p.leave()`).

### NP-11 · Exponential AST DAG blowup (`4^N` / `2^N`) in ~400 bytes of SQL + volatile double-evaluation · **M**
- **Where:** `sql/parser.go:4539-4581` (`betweenTail`), `5973-5992` (`isDistinct`), `5914-5943` (`rowInTail`); `sql/typecheck.go:2412-2414` (`citextRewrite` `translate`)
- **Mechanism:** Chaining `1 BETWEEN SYMMETRIC 1 AND 2` 15 times (~400 B, depth ~45 ≪ 1000) embeds `e` 4× per step → `4^15 = 1.07 billion` logical AST paths; chaining `IS DISTINCT FROM` 35 times yields `2^35` paths; `rowInTail` duplicates `row` K× per nesting level; `citextRewrite` duplicates `translate` args 2× per level. Downstream recursive passes (`bindExpr`, `typer`, `evalEx`, `walkExpr`) traverse every path independently, hanging CPU/OOM — and `nextval('s') BETWEEN 1 AND 10` draws from the sequence 2×–4× per row.
- **Fix:** Introduce dedicated `ExBetween` and `ExDistinct` AST nodes (evaluated once per operand; see Q4), implement `translate~ci` directly in `funcs.go`, and enforce a per-statement AST node budget in the parser/typer (rejecting with `54001 statement too complex`).

### NP-12 · Exponential `O(2^N)` parser backtracking & leaked synthetic CTEs in `sqlFuncForm` · **S**
- **Where:** `sql/parser.go:6118-6199`
- **Mechanism:** `position(...)`, `substring(...)`, and `overlay(...)` parse arg 1 and then rewind `p.i = save` on comma-form calls without rewinding `p.ctes`/`p.nDerived`, causing `funcCall` to re-parse arg 1 a second time. Nesting `substring(substring(...))` 30 deep (~400 B) takes `2^30` parses; a derived table inside arg 1 leaks duplicate `*derived*` CTEs into `Select.With`.
- **Fix:** Parse the first argument once inside `funcCall` (or return the parsed first `Expr` from `sqlFuncForm` on fallback) and dispatch on the next token (`,`/`)` vs `from`/`for`/`in`/`placing`).

### NP-13 · `Decimal` `int32` wraparound panics, `::numeric(1e9, 1e9)` OOM, and `uint16` scale corruption · **S**
- **Where:** `decimal/decimal.go:223-228, 296-301, 1150-1232, 1281-1293, 1470-1587`; `sql/parser.go:1712-1746`; `numeric.go:84-88`
- **Mechanism:**
  1. `Decimal.Round(math.MinInt32)` / `Trunc` computes `int32(d.scale - scale)` → negative index into `pow10u64`/`pow10Table` → panic.
  2. `numericMods()` skips upper bounds on `(p, s)`, so `SELECT 1::numeric(1000000000, 1000000000)` calls `pow10(1e9)` → instant OOM; `FromInt64(1).Round(70000)` silently truncates `uint16(70000)` in `tuple.go:322`.
  3. `FromMantissa`/`FromMantissaU64` call `pow10(-own)` *before* checking `exp > MaxIntDigits` or `scale <= MaxScale`.
  4. `decimal.New(nil, 0)` panics; `coerceNumeric` accepts unbounded `*big.Int`s that commit undecodable rows.
- **Fix:** Enforce `1 <= prec <= decimal.MaxPrecision` (1000) and `-1000 <= scale <= 1000` in `numericMods()` and `castToNumeric`. In `rescale`/`FitTypmod`: use `int64` subtraction, clamp positive `scale` to `MaxScale`, short-circuit to `0` when `-int64(scale) > int64(d.IntDigits())`, guard `pow10(n < 0)`. Validate bounds *before* `pow10` in `FromMantissa*`, handle `nil` in `New`, and check `IntDigits() <= MaxIntDigits` in `coerceNumeric`.

### NP-14 · `BitsShift` panic on `math.MinInt64`, `IntToBits` panic on `n < 0`, and `::bit(1e10)` OOM bomb · **S**
- **Where:** `bits.go:104-140, 201-213`; `sql/parser.go:1857-1871`; `ddl.go:129`
- **Mechanism:** `BitsShift(a, math.MinInt64, true)` negates `MinInt64` back to `MinInt64` → negative slice index panic (`SELECT B'1010' << (-9223372036854775808)`). `IntToBits(v, -1)` panics in `b.Grow(-1)`. `bitLength()` / `FitBits` / `IntToBits` have no upper bound (`SELECT '1'::bit(10000000000)` allocates 10 GB).
- **Fix:** In `BitsShift`, check `if n <= -l || n >= l` *before* negating `n`. Return `""` in `IntToBits` for `n <= 0`. Enforce a maximum bit length (e.g. `maxBitLen = 1 << 20` or configurable cap) in `bitLength`, `validMaxLen`, `FitBits`, and `IntToBits`.

### NP-15 · JSONB `big.Rat` OOM, ISO 8601 interval `O(N^2)` DoS, & `FailingRowDetail` bytea amplification · **S**
- **Where:** `sql/jsonb_ops.go:37-50, 466-476`; `interval/parse.go:1172-1208`; `detail.go:115-138`
- **Mechanism:**
  1. `SELECT '1e9999999999' @> '1'` passes raw strings into `jsonbEqual`, which calls `new(big.Rat).SetString(...)` → materializes `10^(10^10)` → instant OOM.
  2. `interval.Parse("P" + strings.Repeat("1D", 100_000))` runs `strings.ToLower(s[i:])` on the entire remaining tail per field in `strtodPrefix` → ~10 GB allocations.
  3. `FailingRowDetail` runs full `hex.EncodeToString` / `FormatJSONB` on a 100 MB `bytea` before truncating to 64 bytes.
- **Fix:** Replace `big.Rat.SetString` in `jsonbEqual` with `jsonb.Doc.Key()` / `decimal.Parse` (or normalized scientific-string compare, zero `big.Int` allocs). Inspect only `s[i:min(len(s), i+8)]` in `strtodPrefix`. Pre-slice `[]byte` to `min(len(x), detailFieldMax/2+1)` in `FailingRowDetail`.

### NP-16 · String memory bombs & `repeat()` `int64` overflow panic · **S**
- **Where:** `sql/funcs.go:591-617, 938, 1024-1027`; `sql/format.go:44, 183-271`; `sql/regexp_funcs.go:596-610`
- **Mechanism:**
  1. `repeat('ab', 4611686018427387904)`: `int64(len(s))*n` overflows to `MinInt64 <= 1<<28`, bypassing the cap and panicking in `strings.Repeat`.
  2. `lpad('a', 10000000000)` allocates 40 GB `[]rune`; `format(repeat('%1$s', 1e5), repeat('a', 1e5))`, `replace`, and `regexp_replace` have no cumulative output cap.
- **Fix:** Check `len(s) > 0 && n > maxStringBytes/int64(len(s))` in `repeat`; enforce a shared `maxStringBytes` cumulative output cap in `lpad`/`rpad`, `format`, `replace` (pre-checking count), and `regexp_replace`.

### NP-17 · Runtime panics via unsound `unifyTypes` + unchecked type assertions, & `NormalizeValue` typed-nil panic · **M**
- **Where:** `sql/typecheck.go:2138-2152`; `sql/funcs.go:1265, 1276, 1296, 1310, 1315, 1318, 1321, 1345`; `embed_api.go:45-66`
- **Mechanism:**
  1. `unifyTypes` picks the first concrete branch of `CASE`/`COALESCE`/`GREATEST`/`LEAST` without validating compatibility or inserting casts. `SELECT justify_days(COALESCE(NULL::interval, 'x'::text))` passes typecheck as `TInterval`, evaluates to `"x"`, and panics on `a[0].(bytdb.Interval)` (same for `cash_words`, `get_bit`, `set_bit`, `bit_count`, `justify_hours`, `justify_interval`, `make_interval`). Also `CASE WHEN cond THEN DATE ... ELSE TIMESTAMP ... END` leaks raw microseconds into a `TDate` column.
  2. `NormalizeValue` checks `case driver.Valuer:` before `reflect.Pointer` nil check: passing `(*sql.NullString)(nil)` panics on `x.Value()`. Also unbounded recursion on cyclic pointers causes stack overflow.
- **Fix:** Make `unifyTypes` validate branch compatibility (rejecting incompatible types as Postgres does) and insert casts for compatible widening (`date→timestamp`, `int→numeric→float`, `citext→text`). Convert all 8 unchecked assertions in `funcs.go` to comma-ok error checks. In `NormalizeValue`, check nil pointer before `driver.Valuer` and cap indirection depth.

### NP-18 · `pgwire` 2.6 MiB alloc per 12-byte `Bind`, `decodeNumericBinary` `O(N^2)` DoS, & `appendNumericBinary` `int16` overflow · **S**
- **Where:** `pgwire/conn.go:782-786, 856-869`; `pgwire/numeric.go:78-156, 169-242`
- **Mechanism:**
  1. `bind()` and `parse()` allocate slices from wire `u16` counts *before* checking `len(r.b)` → 12-byte frame triggers ~2.6 MiB of heap allocs.
  2. `decodeNumericBinary` runs an `O(ndigits²)` `big.Int` loop (up to 32,767 iterations) *before* checking `places` range bounds.
  3. `appendNumericBinary` casts `uint16(int16(ngroups))` on valid `Decimal`s with `32769` groups (`10^131071 + 0.0001`), writing `-32767` onto the wire.
- **Fix:** Validate counts against remaining `len(r.b)` before `make()` in `parse`/`bind`. Check `places`/weight bounds *before* building `coef` in `decodeNumericBinary`, add an `int64` fast path for `ndigits <= 4`, and use sub-quadratic `SetString` for large `ndigits`. Range-check `ngroups` and `weight` in `appendNumericBinary`.

### NP-19 · Missing `ctx.Err()` cancellation & `rowBudget`/`backfillLimit` enforcement · **M**
- **Where:** `sql/join.go:727-731, 961-963, 1003-1007`; `sql/window.go:617-637, 1704-1751`; `sql/exec.go:1327-1449, 1589-1670, 1747-1787, 2149-2204, 2299-2320`; `sql/agg.go:173, 389`; `sql/fk.go:108-112, 205-256`; `sql/expr.go:2212-2236`; `index.go:74-150`; `fk.go:24-36, 148-212`
- **Mechanism:**
  - **Cancellation blind spots:** Virtual-table joins (`WITH a, b ... CROSS JOIN`), skewed hash-join buckets, sliding/`EXCLUDE` window frames, bulk `INSERT`/`UPDATE`/`DELETE`/FK cascades, `VACUUM (VERIFY)`, and `dedupRows` never poll `ctx.Err()`, allowing runaway queries to bypass `statement_timeout` and `CancelRequest` (and hold the global writer lock in single-writer mode).
  - **Memory-guard blind spots:** `agg.go` checks `budget.check` per group independently (50k groups × 500 items = 25M items with zero checks); `CreateIndexSpec` ignores `backfillLimit` and holds full `row.Vals` for every row; `AddForeignKey` ignores `CheckMemory`/`backfillLimit`; plain `DELETE`, `fkAfterDelete`, `execUpdate` (`sets`), and `runScalarSub` (`DISTINCT OFFSET`) omit budget checks.
- **Fix:** Poll `ctx.Err()` every 1024 iterations across those loops; track a statement-wide `totalHeld` (and byte budget for `string_agg`/`array_agg`) across groups in `aggQuery`; enforce `backfillLimit` + periodic `CheckMemory` in `CreateIndexSpec`/`AddForeignKey` (and drop `row.Vals` from `CreateIndexSpec.entries`); only retain tables with non-`CASCADE` FKs in `fkAfterDelete` (key columns only); charge `runScalarSub` `seen` and `DELETE` `pks`/`outs` against `budget`.

---

## Phase 3 — Silent Wrong Results, Transaction & Isolation Correctness

### NP-20 · `*AlterIfExists` & sequence-writing `SELECT` bypass read-only/DDL guards; `BEGIN` inside implicit txn ignores `s.aborted`/modes · **S**
- **Where:** `sql/session.go:340-411, 943-967`; `sql/sql.go:1227-1250`
- **Mechanism:**
  1. `isDDL` omits `*AlterIfExists` → `ALTER TABLE IF EXISTS` runs and commits DDL inside `BEGIN ... ROLLBACK` (under OCC) and inside `READ ONLY` transactions!
  2. `isWrite` returns `false` for `*Select` even when `selectWritesSequences(s)` is true → `SELECT nextval('s')` mutates sequences under `default_transaction_read_only = on` and `BEGIN; SET TRANSACTION READ ONLY;`.
  3. Inside an implicit transaction, `BEGIN` clears `s.implicit = false` and returns `nil` even if `s.aborted == true` (wedging the connection instead of `25P02`) or if `BEGIN READ ONLY` / `SERIALIZABLE` was requested.
- **Fix:** Unwrap `*AlterIfExists` in `isDDL`/`isWrite`; return `selectWritesSequences(s)` for `*Select` in `isWrite`; check `if s.aborted` before clearing `s.implicit` and honor/validate `tc.ReadOnly`/`tc.Isolation`.

### NP-21 · `lookupVal`, `decorrelate`, `decorrelateSelect`, and `corrTemplate` ignore `scope.claims(c)` · **S**
- **Where:** `sql/expr.go:123-141, 2443-2477`; `sql/corrsub.go:210-247`; `sql/subselect.go:241-284`
- **Mechanism:** When an inner subquery column is ambiguous (`u JOIN v` both having `x`), `e.sc.resolve(c)` returns an error, but none of these four functions check `e.sc.claims(c)` before climbing to the outer scope — silently evaluating `outer_t.x` instead of raising `"column reference \"x\" is ambiguous"`.
- **Fix:** Stop outward resolution and return `err` whenever `e.sc.claims(c)` is true (matching `scope.resolveIn` at `join.go:204-217`).

### NP-22 · Cross-type numeric mismatch in `hashJoinKey` & `hashKey` causes silent missed joins and duplicate `DISTINCT`/`GROUP BY` rows · **M**
- **Where:** `sql/join.go:548-587`; `sql/hashkey.go:57-101`; `sql/typecheck.go:2062-2152`
- **Mechanism:** `CASE`/`COALESCE` branches mix runtime Go types (`int64`, `Decimal`, `float64`) under one declared type (`TNumeric` or `TFloat`) because `coerceTo` only converts `tyUnknown`. `hashJoinKey` folds `int64→float64` (`tagFloat`) while leaving `Decimal` as `tagDecimal` → silent missed join matches (`WITH a AS (SELECT CASE WHEN i=1 THEN 1 ELSE 1.5 END k ...) JOIN (SELECT 1.0 k)` returns 0 rows!). `hashNorm` fails to reconcile non-integral `Decimal("1.5")` vs `float64(1.5)` → `SELECT DISTINCT` returns 2 rows for `1.5`.
- **Fix:** In `typecheck.go` (`caseExpr`, `coalesce`, `greatest`/`least`), wrap narrower branches in explicit `ExCast`s to the unified type (matching Postgres). As defense-in-depth (and for `NP-44`), fold `Decimal` via `d.Float64()` (and `nanKey` for NaN) in `hashJoinKey` — bucket collisions are safely re-verified by `ON`/`WHERE`.

### NP-23 · Constraint & `ON CONFLICT` coercion ordering bugs (`ADD CHECK`, `CHECK`, `ON CONFLICT`) · **M**
- **Where:** `sql/check.go:62-70, 183-226`; `sql/exec.go:1348-1350, 1399-1416, 1620-1636`; `sql/upsert.go:180-212, 294-305`
- **Mechanism:**
  1. `ALTER TABLE ... ADD CHECK` (`execAddConstraint`) calls `validateCheckExpr`, which discards `typeRowExpr`'s typed AST, then evaluates the raw untyped expression on existing rows (`d >= '2020-01-01'` fails; `ts::date` compares raw microseconds; `m1 / m2` does integer division).
  2. `CHECK` on non-identity `INSERT`/`UPDATE`/`DO UPDATE` evaluates *before* engine column coercion (`NUMERIC(5,2)` rounding, `VARCHAR(n)` trimming, `INTERVAL` typmod), letting `1.004` pass `CHECK (n = 1.004)` and commit `1.00` (failing `VACUUM (VERIFY)`!).
  3. `ON CONFLICT` probes pre-coercion values and compares `CIText` vs `string` case-sensitively (`exec.go:483`), so `INSERT INTO t VALUES (2, upper('abc')) ON CONFLICT (u) DO NOTHING` misses the conflict and fails with a duplicate-key error (same for `NUMERIC(5,2)` `1.004` vs `1.00` and `VARCHAR(3)` `'abc   '` vs `'abc'`).
- **Fix:** Return the typed `Expr` from `validateCheckExpr` and evaluate it in `execAddConstraint`. Expose/apply full column coercion (`bytdb.CoerceRow`) prior to `up.conflict`, and evaluate `checkRow` on `stored.Vals` uniformly after `InsertReturning`/`UpdateReturning` (relying on txn rollback on error, matching the existing `drawsIdentity` path and eliminating temporary row clones).

### NP-24 · Three silent wrong-result SQL bugs: `HAVING` stripping `FILTER`/`ORDER BY`/`Sep`, `DISTINCT` dropping `NULLS FIRST/LAST`, and calendar-month window corruption · **S**
- **Where:** `sql/parser.go:4149-4157`; `sql/exec.go:1991-2029`; `sql/window.go:1722-1735`
- **Mechanism:**
  1. `simpleItem` converts `*ExAgg` to legacy `SelectItem` checking `n.Arg == nil && !n.Distinct` instead of `n.plainAgg()`, silently stripping `FILTER (WHERE ...)`, `ORDER BY`, and `string_agg` `Sep` in `HAVING`!
  2. `resolveQualifiedOrder` in `SELECT DISTINCT` rewrites qualified `ORDER BY t.x ASC NULLS FIRST` into a positional `OrderItem` without copying `Nulls: o.Nulls`.
  3. `assignAggFrame`'s `UNBOUNDED PRECEDING` fast path assumes `hi` never decreases, which is false for `TIMESTAMP` with calendar-month `INTERVAL` `RANGE` offsets (`2024-03-30 12:00 - 1 mon` = `Feb 29 12:00` > `2024-03-31 00:00 - 1 mon` = `Feb 29 00:00`), leaking out-of-frame rows into the aggregate.
- **Fix:** Use `n.plainAgg()` in `simpleItem`; copy `Nulls: o.Nulls` in `resolveQualifiedOrder`; in `assignAggFrame` reset `acc = newAcc(); done = 0` whenever `hi < done`.

### NP-25 · Type/expression wrong results & integer overflows (`IN`/`ANY`/`CASE` typing, casts, `substring`/`overlay`, `citext` `string_agg` sep) · **M**
- **Where:** `sql/typecheck.go:1952-1960, 1998-2025, 2083-2093`; `sql/expr.go:1377-1393, 1517-1521, 1910`; `sql/funcs.go:436, 521-532, 864, 1410`; `sql/parser.go:3692-3701`; `sql/agg.go:369-375`
- **Mechanism:**
  1. `typer.in` discards `nl` from `cmpPair` (`d IN (TIMESTAMP ...)` compares days to micros → FALSE); `typer.anyAll` and `typer.caseExpr` miss `date→timestamp` casts and `tyUnknown` LHS coercion.
  2. `::bool` (`castVal` → `coerceLit`) passes arbitrary non-strings (`1.5`, `now()`, `jsonb`) straight through as `TBool`. `castValFrom` allows casting `date`/`timestamp` to `numeric`/`money`/`bit`, leaking raw epoch integers.
  3. `from + n` overflows signed `int64` in `substring` (`substring('abc', 1, MaxInt64)` → `""`) and `overlay`; `intArg` truncates `float64` without range check and rejects `Decimal`; `to_timestamp(1e20)` overflows `int64`; `setval(..., MaxInt64)` wraps to `MinInt64`; `signedInt` rejects `MinInt64` in sequence DDL; `accum.collect` rejects `bytdb.CIText` delimiter in `string_agg` despite `aggArgCheck` permitting it.
- **Fix:** Unify operand types cleanly in `typer.in`/`anyAll`/`caseExpr`; whitelist `::bool` and temporal target casts in `castVal`/`castValFrom`; use overflow-safe arithmetic in `substring`/`overlay`/`to_timestamp`/`setval`/`signedInt`; handle `Decimal` in `intArg` and `bytdb.CIText` in `accum.collect`.

### NP-26 · Engine identity, read-only `Txn`, closed `Txn`, & OCC same-txn restart correctness · **M**
- **Where:** `dml.go:128-135, 237-255, 354, 434-447`; `identity.go:56-100, 416-428`; `seq.go:116-283`; `seqobj.go:276-392`; `txn.go:724-745`
- **Mechanism:**
  1. `fillIdentity` bumps explicit counters *before* `coerceRow`/`enforceIntWidth`/uniqueness checks: one failed `Insert("t", 100000, "x")` into a `smallint` identity column bumps the counter to `100001`, permanently bricking future auto-draws (same for `MaxInt64` on `bigint`).
  2. `updateRow` lacks `if !tx.Writable()`, so a read-only `Txn.Update` durably advances identity counters in OCC mode before failing; read-only `Update`/`Delete` on missing rows return `(false, nil)`.
  3. All 7 sequence methods on `Txn` omit `t.open()` (`t.done`) checks, allowing mutations or returning bogus `"relation does not exist"` / `(0, false, nil)` on closed transactions.
  4. Same-txn `Truncate(..., true)` or `RestartIdentity` followed by `Insert` in OCC mode draws from the stale allocator before commit-time invalidation, causing later PK collisions.
- **Fix:** Defer explicit identity bumps in `insertRow` until after `coerceRow` and uniqueness probes pass (matching `updateRow`); guard `updateRow`/`deleteRow` with `!tx.Writable()`; add `t.open()`/`t.done` checks to all 7 `Txn` sequence methods; route same-txn post-restart/truncate draws through `t.ids` before flushing on commit.

### NP-27 · Forward bounded scans omit `ScanOptions.To` → SERIALIZABLE false conflicts (`40001`) and wasted overrun-row decodes · **S**
- **Where:** `sql/exec.go:102-106`; `dml.go:494-527`; `index.go:317-347`; `txn.go:873-891`
- **Mechanism:** `scanPlanOne` only populates `opts.To, opts.ToIncl = p.revEnd()` when `p.reverse == true`. Every forward bounded scan (`WHERE user_id = 1`, `WHERE id >= 10 AND id < 20`) passes `To: nil`, causing `scanRows`/`scanIndexRows` to call `markReadRange(v, start, END_OF_TABLE/INDEX)` — falsely conflicting concurrent `SERIALIZABLE` writes to completely disjoint keys (`user_id = 999999`)! It also forces every forward secondary-index probe (including every outer row of `BenchmarkDLIndexNLJoin`) to fetch and decode one extra non-matching row past the upper bound before `stopped()` rejects it.
- **Fix:** Add `toIncl bool` handling to `scanRows`/`scanIndexRows` (matching `scanRowsRev`/`scanIndexRowsRev`: `if toIncl { end = string(tuple.PrefixEnd([]byte(end))) }`) and set `opts.To, opts.ToIncl = p.revEnd()` on forward scans whenever `len(p.stops) > 0` (keeping `stopped()` only if needed or removing redundant forward overrun).

### NP-28 · Data race on `sessState.txidTx`/`txid` and cross-goroutine `pg_advisory_xact_lock` corruption on bare `*sql.DB` · **S**
- **Where:** `sql/sessinfo.go:35-54, 184-189, 229-231, 432-442`; `sql/sql.go:569-572, 844-848`
- **Mechanism:** Concurrent goroutines calling `db.Exec` on a bare `*sql.DB` share one `d.ss`. `txid_current()` reads/writes `ss.txidTx`/`ss.txid` unsynchronized (Go `-race` violation). `endXact()` does `Load() > 0` then `Store(0)` then `releaseOwner(d.ss, false, true)` — an unrelated goroutine finishing an autocommit query drops another goroutine's active xact advisory lock, or clobbers `xactHeld` to `0` and leaks the lock forever.
- **Fix:** Give each autocommit `run()` on a bare `*sql.DB` (`d.ss.ses == nil`) its own ephemeral xact owner + `txid` state, and use `Swap(0) > 0` in `endXact()`.

### NP-29 · Core type, DDL, view, and subquery-cache correctness bundle · **M**
- **Where:** `jsonb/jsonb.go:200-236`; `interval/parse.go:1115-1124`; `alter.go:122-145, 671-704`; `ddl.go:332-365`; `fk.go:67-85, 117-142`; `sql/subcache.go:162-171`; `sql/views.go:107-186, 214-229, 426-458`; `sql/sql.go:1019-1026, 1227-1250`
- **Items:**
  1. `jsonb.appendNumKey`: check all-zero mantissa *before* `len(ed) > 9` so `'0e1000000000'::jsonb = '0'::jsonb` holds and unique indexes don't admit duplicates.
  2. `interval/parse.go:1120`: fix basic ISO 8601 `PT010203.5` fractional seconds (`adjustFractMicros(fval, MicrosPerSecond, itm)`, not `1`).
  3. `AlterColumnType`: re-validate `Default` when narrowing `IntBytes`; format `TTimestamp`/`TDate` (and quote non-finite floats/decimals) in `castDefault`.
  4. `backfillIdentity`: validate `len(keys)` against `col.IntBytes` (`MaxInt16`/`MaxInt32`).
  5. `AddForeignKey`: shadow/clone `fk` inside OCC retry closure; reject duplicate `RefCols` in `uniqueKeyCovers`.
  6. `RenameTable`: guard or rewrite table-qualified columns in stored `CHECK` constraints so renames don't brick writes.
  7. `subqueryLocalOnly`: mark volatile/stateful functions (`currval`, `lastval`, `gen_random_uuid`, `random`, `clock_timestamp`, `pg_advisory_*`, `set_config`, `current_setting`) non-cacheable.
  8. Views: detect sequence-writing views before choosing `ReadTxn`; use shared `collectFromTables` for `UPDATE FROM`/`DELETE USING` (walking `FuncArgs` and not colliding function names); skip materializing CTE-shadowed views; validate `CREATE VIEW` statically (like `staticView`) instead of executing the full query.

---

## Phase 4 — Wire, Driver, Replication & CLI Hardening

### NP-30 · `pgwire` protocol, shutdown-deadline, portal-lifecycle & SCRAM hardening · **M**
- **Where:** `pgwire/conn.go:185-215, 269-315, 328, 366-371, 432-438, 476-504, 552-556, 812-816, 877-945, 949-1047, 1129-1142, 1241-1275`; `pgwire/pgwire.go:210`; `pgwire/auth.go:156, 363-366, 405-426`
- **Fixes:**
  1. Disable `stallWriter`'s 60s override (`c.inSession = false`) during `terminateForShutdown` and idle-timeout `FATAL` flushes (keep 1s cap). Re-check `c.srv.shuttingDown.Load()` after arming deadlines in `startup()` and `armBodyDeadline()`.
  2. Check `if r.bad` in `simpleQuery`, `describe`, `execute`, `closeTarget`. Implement portal suspension (`maxRows > 0`, per Q1) or return `0A000`.
  3. Clear `c.portals` at transaction end (`TxIdle` at `Sync` / `COMMIT` / `ROLLBACK`), reject duplicate named portal (`42P03`), and clone `bytea`/`uuid` params so idle portals never pin 50 MiB `readBody` slices.
  4. Check `!slices.Equal(res.Types, pt.prep.info.Types)` at `conn.go:1039`; call `c.revalidate(p, false)` in `bind()` and detect inferred parameter type changes in `revalidate`.
  5. Break out of `sendDataRows` immediately if `c.w.Write(buf)` errors (stop encoding millions of rows on a broken pipe); set `failed = true` in `simpleQuery` if `sendDataRows` fails; fix `parse()` error `base` offset for leading whitespace and trailing semicolon before comments.
  6. Keep `nextPID` positive and collision-free in `s.backends`; send `FATAL` (not `ERROR`) on `ApplyStartupParams` failure; cap pre-auth `GSSENC`/`SSLRequest` retries; reject non-empty SCRAM `authzid` and unknown `m=` attributes.

### NP-31 · `pgwire` binary/text value codec overflow & validation fixes · **S**
- **Where:** `pgwire/values.go:314-343, 466-609, 681-741`
- **Fixes:**
  1. Add signed overflow & Postgres range checks to `timestampFromWire`, `timestampToWire`, `dateFromWire`, `dateToWire` so extreme finite dates/timestamps cannot wrap into or past `±Infinity` sentinels.
  2. Enforce `int2`/`int4`/`float4` bounds in text param decode and map `strconv.ErrRange` to `22003`; validate/canonicalize `oidTextArray`/`oidJSON`/`oidJSONB` at `Bind`; check `elemOID` & `len(raw) == 12` for `ndim == 0` and `p == len(raw)` for `ndim == 1` in `decodeTextArrayBinary`.

### NP-32 · `Describe`, `ORDER BY $1`, and `EXPLAIN` parity · **S**
- **Where:** `sql/describe.go:89-213`; `sql/params.go:109-111, 637-641`; `sql/explain.go:54-60, 100-122, 240-260`
- **Fixes:**
  1. Use `targetName(st.Table, st.Alias)` + `st.From`/`st.Using` in `Describe` and `EXPLAIN` for `UPDATE`/`DELETE`, and handle `Insert.Query` (`INSERT ... SELECT`) in both.
  2. Handle `OrderBy[i].IsLit` in `noteSelectVals` and `bindSelect` (fixing `ORDER BY $1`).

### NP-33 · `stdlib` pool isolation, `BeginTx` guard, `±infinity` conversion, & DSN canonicalization · **S**
- **Where:** `stdlib/stdlib.go:265-377, 644-655, 756-814, 1044-1117`
- **Fixes:**
  1. `ResetSession`: after `ROLLBACK`, call fast `c.sess.Reset()` (resetting `SET` vars, advisory locks, and sequence state; per Q2).
  2. `BeginTx`: refuse if `c.sess.Status() != bsql.TxIdle` instead of silently ignoring requested isolation/`ReadOnly` on an open raw `BEGIN`.
  3. `convert()`: handle `TimestampInfinity`/`DateInfinity` (return `"infinity"`/`"-infinity"`, per Q3), promote `int64` for `TFloat`, and handle untyped `bytdb.JSONB`.
  4. `CheckNamedValue`: pass `time.Time` directly (consistent with `sql.NullTime`). Reject duplicate query keys (`len(vals[name]) > 1`) and canonicalize defaults in `ParseDSN`.

### NP-34 · Replication & S3 production resilience · **M**
- **Where:** `replicate/s3/s3.go:41-55, 148-251, 309-318`; `replicate/restore.go:92-99, 104, 128-143, 246-251, 299-300`; `replicate/replicator.go:241-289, 338, 391, 442`
- **Fixes:**
  1. Add bounded exponential-backoff retry (3–4 attempts with jitter) in `s3.Client` for `408`/`429`/`5xx`/transient network errors; apply `opContext` timeout **per `ListObjectsV2` page**; set `CheckRedirect: func(...) error { return http.ErrUseLastResponse }`; drain `List` response bodies; sort SigV4 query params by `(encodedKey, encodedVal)`.
  2. `Restore`: make `loadManifest` 404 retryable; on mid-`assemble` 404, re-list and **resume from offset `total`** instead of discarding GB already written; create temp file with mode `0o600`; reject negative hex offsets (`start < 0`) and invalid manifests (`man.Size <= 0 || man.Generation != gen`).
  3. `Replicator`: shutdown final flush skips pruning, pending deletes, and merging; guard `Start()`/`Close()` with a mutex; perform an initial ship on startup (or immediately on first tick=0); check `ctx.Err()` inside delete loops.

### NP-35 · `bytdbd` daemon & `bytdb` CLI hardening · **M**
- **Where:** `pgwire/pgwire.go:401-424`; `pgwire/cmd/bytdbd/main.go`, `replication.go`, `reload.go`; `pgwire/cmd/bytdb/scan.go`, `dot.go`, `main.go`, `shell.go`, `importcsv.go`
- **Fixes:**
  1. `ListenUnix`: only unlink an existing socket on `errors.Is(err, syscall.ECONNREFUSED)`.
  2. `bytdbd`: validate `-replicate-interval > 0` and `-compact-growth-pct >= 0`; track `ConsecutiveErrors`/`LastProgressTime` on `replicate.Status` for accurate `/healthz`; refuse wiping all users on SIGHUP reload of an empty auth file.
  3. `bytdb` CLI: support `$$...$$`/`$tag$...$tag$` in `scan.go`; run `.describe`'s fallback via `s.db.Exec` so mistyping `\d foo` never aborts an open `BEGIN`; handle batch SIGINT cleanly through `s.close()` instead of raw `os.Exit(130)`; call `expandHome` in `.backup`; surface `s.outFile.Close()` errors; reject duplicate CSV target columns in `.import`.

### NP-36 · Edge-case reliability polish bundle · **S**
- **Where & fixes:**
  - `sql/check.go:78-120`: reject `*ExWindow` and SRFs in `validateRowExpr` (`CHECK` / `USING`).
  - `sql/expr.go:614-640`: don't `TrimSpace` quoted array elements; reject unclosed quotes in `parseArrayLiteral`.
  - `sql/lexer.go:298-307`: reject NUL bytes in `E'\0'`/`E'\x00'` and octal values `> 0377`.
  - `sql/funcs.go`: preserve `±Infinity` in `timezone()`/`toChar()`, handle BC years in `toChar` `YY`, reject UTF-16 surrogates in `chr()`, fix `ascii(U+FFFD)`, fix `sign('NaN'::float8)`.
  - `sql/parser.go:3364`: check `setEx[col]` alongside `set[col]` for `UPDATE SET col = DEFAULT`.
  - `sql/typecheck.go:1895`: type `ExWindow` using the typed copy `&c` (with empty-scope fallback when no `FROM`).
  - `sql/syscat.go:571`: reuse one `Views()` snapshot in `pg_class`; handle `*exRow` in `walkExpr`/`bindExpr`.
  - `engine.go:1268`: add `e.checkReentrantWrite("compact")` to `Engine.Compact`.
  - `seqalloc.go:340`: drop empty `counterAlloc` on error in `bumpCounterAllocTo`.
  - `seqobj.go` / `engine.go`: check `SeqDesc.FormatVersion <= descFormatVersion` and propagate `Sequences()` decode errors.
  - `index.go:79`: reject creating an index named `PKConstraintName(old.Name)` (or colliding constraint name).
  - `numeric.go:226`: reject negative `IntervalTypmod` in `validTypmod`.
  - `types.go:282`: apply `splitZoneName(s)` in `ParseDate`.
  - `memguard.go:219`: initialize `lastForcedGC` to `-int64(memForceGCInterval)` so forced recovery GC works in the first second after process start.

---

## Phase 5 — Core Engine & Tuple Hot-Path Performance

Directly targets the highest-leverage `pprof` CPU & allocation hotspots in `bytdb` and `tuple`.

### NP-37 · Zero-decode/re-encode `rowFromIndexEntry` + `tuple.SkipOne(data, desc)` · **S**
- **Where:** `index.go:437-473`; `tuple/tuple.go:659-690`
- **Profile evidence:** `BenchmarkDLIndexNLJoin` (72.3 ms, 1.09M allocs — `rowKey` 9.3%, `decodeOne` 26.7%). Every index entry decodes & discards indexed columns, decodes the PK into `[]any`, re-encodes the exact same raw PK bytes into `rk`, then decodes the PK a 3rd time.
- **Fix:** Add `tuple.SkipOne(data []byte, desc bool)` (zero-alloc descending skip). In `rowFromIndexEntry`, skip the fixed 18-byte `(tableID, indexID)` header, skip `len(idx.Cols)` elements with `SkipOne`, validate PK arity by skipping `len(desc.PKCols)` elements over the remaining raw `pkBytes` (`data` or `val`), and build `rk` by appending `pkBytes` directly onto `appendTablePrefix(stackBuf[:0], desc.ID)`.

### NP-38 · Eliminate hot-path boxing (`coerce`, `normalizeFloat`), SIMD `scanEscaped`/`appendEscaped`, `DecodeInt`, & skip unneeded PK decode · **M**
- **Where:** `dml.go:683-898, 916-1083`; `tuple/tuple.go:192-270, 518-527, 743-771, 923-933`; `engine.go:1511-1525`
- **Profile evidence:**
  - `dml.go:coerce`: 3.5–5.2% of ALL allocs across `engget`/`nljoin`/`insidx`/`wire` because `case int64: return n, nil` (and `float64`/`string`/`[]byte`) re-boxes into a fresh heap `any` instead of `return v, nil`.
  - `tuple.normalizeFloat`: **5.5–14.8% of ALL allocs** in `join`/`syscat` because `normalizeFloat(f) (any, error)` re-boxes every `float64`!
  - `decodeRowCols` + `tuple.decodeOne`: **74.0% of ALL allocs** in `BenchmarkDLCountSum100k` (299,874 allocs = 100k `[]any` + **100k unneeded PK `id` boxings** + 100k `amount` boxings!).
  - `tuple.scanEscaped`: 2.4–3.0% flat CPU scanning byte-by-byte.
- **Fix:**
  1. Return `v, nil` in `dml.go:coerce` whenever the input already has the canonical Go type.
  2. Handle `nil`, `bool`, `int64`, `float64`, `string`, `[]byte` directly in `tuple.appendVals` (avoiding `normalize`/`normalizeFloat` boxing altogether).
  3. Use SIMD `bytes.IndexByte` in `tuple.scanEscaped`, and `slices.Grow` + zero-escape fast path (`bytes.IndexByte(s, 0) < 0`) in `tuple.appendEscaped`.
  4. Add `tuple.DecodeInt` for `decodeRowCols`'s column-ID tag loop, skip the constant 18-byte `(tableID, indexID)` key prefix directly (avoiding `[]byte(key)` escape where possible), and **skip decoding PK columns when `need != nil && !need[pkOrd]`** (removes 100k allocs / 33% from `BenchmarkDLCountSum100k` alone — note: ensure callers that rely on PK columns, such as `stopped()` or `DELETE`/`UPDATE`, include them in `need` or leave `need == nil`).
  5. Pre-size `encodeRowValue` (`make([]byte, 0, len(desc.Columns)*16)`), use `tuple.AppendInt` + single-val `AppendOneValue`, add `rowKeyFromRow` (eliminating `pkValues`), coerce+encode directly into a stack `[64]byte` in `fullPKKey` (eliminating `coercePK`'s `[]any` slice), and use a stack `[18]byte` in `tablePrefix`/`indexPrefix`.

### NP-39 · Caller-reusable row scratch buffer (`ScanOptions.ReuseBuf` / borrowed scan rows) · **M**
- **Where:** `dml.go:521, 588, 1026-1083`; `txn.go:835-910`; `sql/exec.go`, `sql/agg.go`, `sql/join.go`
- **Profile evidence:** `decodeRowCols` `make([]any, len(desc.Columns))` accounts for **38.3% of allocs in `BenchmarkDLCountSum100k`** (100k allocs) and **13–20% across `grp`, `join`, `nljoin`, `wire`**.
- **Fix:** Add an opt-in `ReuseVals bool` (or internal `decodeRowInto(desc, key, val, need, dst []any)`) on `ScanOptions` for streaming consumers that do not retain `row.Vals` past the callback (single-table `aggScanGroups`, `topN` rejected rows, filtered-out rows before retention, and Phase 7's streaming wire scan; clearing `dst` between rows). Cuts `BenchmarkDLCountSum100k` allocations by another ~100k (down ~67% total with `NP-38`!).

### NP-40 · Lock-free descriptor cache (`atomic.Pointer`), pointer-identity blob check, 1-alloc `descKey`, & `ReferencingFKsShared` · **S**
- **Where:** `engine.go:679-680, 1368-1397, 1530-1532`; `fk.go:251-278`; `drop.go:192-213`; `txn.go:662-693`
- **Profile evidence:** `descKey` is **28.6% of all allocs** in `BenchmarkDLEngineGetParallel` (and 12.4% in `BenchmarkDLInsertIndexed`), and `e.cacheMu.RLock()` bounces a shared cache line across cores on every one-shot `Get`. `Txn.ReferencingFKs` deep-clones every child `TableDesc` on every `UPDATE`/`DELETE` even though SQL FK checks are read-only.
- **Fix:** Build `descKey` with a stack buffer + `appendIndexPrefix` + `AppendString`; store `descCache` in a copy-on-write `atomic.Pointer[map[string]descCacheEntry]` (lock-free reads); fast-path `unsafe.SliceData(ent.blob) == unsafe.SliceData(blob)` before `bytes.Equal`; add `descFromBlob` so `referencingFKs`/`DropTables` don't discard `Ascend`'s blob and re-fetch; add `Txn.ReferencingFKsShared` for read-only SQL FK callers.

### NP-41 · Core algorithmic & DDL/memguard wins (`FormatJSONB` `O(N^2)`, DDL backfills, `memGuard`, OCC `NextVal`) · **M**
- **Where:** `jsonb_out.go:230-304`; `ddl.go:285-365, 582-605`; `fk.go:154-210`; `index.go:114-149`; `memguard.go:173-240`; `embed_api.go:360-376`; `types.go:134-140`; `engine.go:611-638`; `dml.go:261-267`
- **Fixes:**
  1. `jsonb_out.go`: sort object member spans before rendering so nested out-of-order JSONB documents render in `O(N log K)` instead of `O(N^2)` (eliminating 1.5 GB copies on deep 130 KB docs).
  2. `columnHasNoNulls`: walk with `DecodeInt`+`Skip` (0 allocs/row); `backfillColumn`/`backfillIdentity`: pre-encode constant suffix once and size output slice once; pass `need` masks in `CreateIndexSpec`/`validateExistingRefs`.
  3. `memGuard`: stack `[2]metrics.Sample` + `sampling.CompareAndSwap(false, true)` singleflight in `resample`.
  4. `Engine.NextVal`/`SetVal`: bypass empty `WriteTxn` in OCC mode (matching `Engine.NextSeq`).
  5. `updateRow`: skip `slices.Clone(oldRow.Vals)` when `len(desc.Indexes) == 0` and use a `uint64` bitmask for `touched` when `<= 64` columns; fast-dispatch `ParseTimestamp` layouts; keep `ordByName` even when `maxID > 4096`.

---

## Phase 6 — SQL Planner & Executor Performance

### NP-42 · Zero-alloc hash keys in `HashJoin` & `GROUP BY` + ungrouped fast path + streaming `string_agg` · **M**
- **Where:** `sql/join.go:565-587, 943-1008`; `sql/agg.go:348-394, 1559-1660`; `sql/hashkey.go`
- **Profile evidence:**
  - `hashJoinKey` = **94.24% of all allocs & 25.7% CPU in `BenchmarkDLCatalogAttributes200`**, and **44.7% of all allocs in `BenchmarkDLHashJoin`**.
  - `aggScanGroups.func1` = **44.5% of all allocs in `BenchmarkDLGroupBy100k`**.
  - `accum.collect` = **14.7% of all allocs in `BenchmarkDLStringAgg100k`**.
- **Fix:**
  1. `hashStep`: reuse scratch `ks []any` and `kb []byte` on `joinRun`, append via `hashJoinKeyInto(buf[:0], ...)`, and look up `ht[string(kb)]` inline at the probe site (Go zero-alloc map-lookup intrinsic!). Add specialized `map[int64][][]any` / `map[string][][]any` fast paths for 1-column `TInt`/`TString` joins.
  2. `aggScanGroups`: fast-path `q.grouping == 0` (single `*group` outside loop, zero map lookups/allocs); for `q.grouping > 0`, reuse scratch `keyVals` + `kb` and clone only on `!ok` (new group), plus specialized `map[int64]*group` / `map[string]*group` for 1-column `int64`/`string` `GROUP BY` (sorting final keys at end).
  3. `accum.collect`: when `a.fn == AggStringAgg && len(spec.order) == 0`, append directly into a per-group `strings.Builder` instead of buffering `[]aggItem` (halving peak memory and eliminating `aggItem` slice growth).

### NP-43 · Window execution overhaul: 1× `orderVals`, dense-slice sort, reused `exEnv`, & O(N) sliding frames · **M–L**
- **Where:** `sql/window.go:617-735, 1054-1110, 1695-1785`
- **Mechanism:** `sortPartition` evaluates `w.OrderBy` (then discards it), sorts with 2 hash-map lookups per comparator call (`map[int][]any`), and `assignWindow`/`peerGroups`/`newFramer` re-evaluate `w.OrderBy` a 2nd and 3rd time. `assignAggFrame` heap-copies `re := *env` per frame-row and recomputes sliding/`EXCLUDE` frames from scratch in O(N×W) / O(N²).
- **Fix:** Evaluate `w.OrderBy` once into a flat `[][]any` slice, sort a flat index+vals slice, pass precomputed values downstream, and reuse one `re := *env`. Add O(N) incremental sliding frames & O(1) `EXCLUDE CURRENT ROW`/`GROUP` for exact invertible aggregates (`COUNT`, exact `SUM`/`AVG`, `BIT_XOR`, `BOOL_AND`/`BOOL_OR`) and monotonic deque for `MIN`/`MAX`.

### NP-44 · Planner & join-strategy upgrades (`foldCastPred`, `bytea`/`IS NULL` pushdown, smaller build side, `TNumeric` hash joins) · **M**
- **Where:** `sql/typecheck.go:1287-1291`; `sql/plan.go:118-140, 368-421`; `sql/join.go:484-557`; `sql/corrsub.go:96-178`
- **Fixes:**
  1. Extend `foldCastPred` to fold constant casts for all indexable types (`WHERE id = 5::int4`, `WHERE name = 'a'::text`, `WHERE price = 9.99::numeric` stop falling back to full table scans!).
  2. Add `TBytes` (`bytea` PK/index!) and `OpIsNull` pushdown in `planScan`, and tighten multiple `lo`/`hi` bounds on the same column instead of keeping only the first.
  3. In `chooseHashJoin`: add `TNumeric` to `hashCompatible` (with `NP-22`'s `Decimal→float64` bucket key), `continue` past an incompatible secondary key instead of bailing to O(N×M) nested loop, pick the smaller side as build table for unindexed 2-table `INNER JOIN`, and cache uncorrelated `hashes[k]` across outer rows in `corrsub.go`.

### NP-45 · Expression & built-in function hot paths (`*exOrd`, `zoneLocation`, `LIKE`, `regexp`, `jsonb`, `toChar`) · **M**
- **Where:** `sql/expr.go:123-141, 152, 247, 785-866, 1729`; `sql/funcs.go:351-375, 970-982, 1444, 1454-1472, 1956-2148`; `sql/jsonb_ops.go:106-160, 329-345`; `sql/regexp_funcs.go:145-153, 595-645`; `sql/lexer.go:130, 241`
- **Fixes:**
  1. Bind `*ExCol` → `*exOrd` once per statement after `buildScope` (eliminates per-row `scope.resolve` string scans across `Cond`, `SELECT` exprs, `ORDER BY`, `UPDATE SET`, `CASE`, windows).
  2. Cache `*time.Location` in `zoneLocation` (bounded map/LRU of 512 entries — eliminates per-row `/usr/share/zoneinfo` disk syscalls, 200–1000× speedup on `AT TIME ZONE`).
  3. Fast-path common `LIKE`/`ILIKE` patterns (`exact`, `prefix`, `suffix`, `contains`) without RE2; replace global `clear(patCache.m)` with bounded eviction; cache `replace~ci`/`split_part~ci` (or ASCII fast path).
  4. In `regexp_funcs.go`: compile `shifted` lazily (only when `startByte > 0`), cache `*pgRegexp` in `patCache`, and pass `limit` (`1` or `n`) to `FindAllStringSubmatchIndex`.
  5. O(1) first-byte `jsonb_typeof` (~25,000× on 10 KB docs); collapse chained `->`/`->>` into one walk; memoize constant RHS JSONB/paths in `subMemo`.
  6. `utf8.RuneCountInString(s)` in `length()` (zero alloc); stack `[4]any` args in `evalEx`; remove `map[bool]string` + `fmt.Fprintf` in `toChar` (and cache parsed format tokens); lookup table in `translateRunes`; zero-alloc unescaped `scanQuoted` and `strings.Builder` in `lexer.go`.

### NP-46 · Caching, catalog, & multicore concurrency scalability (`s.sdb`, `parseCache`, `pg_indexes`, `tableChecks`) · **M**
- **Where:** `sql/session.go:849-850`; `sql/parsecache.go:38, 65-72`; `sql/syscat_more.go:396-409, 452`; `sql/syscat_psql.go:97-189`; `sql/check.go:130-151`; `sql/exec.go:1103-1136`; `sql/views.go:153, 380`
- **Fixes:**
  1. Copy `cat: s.db.cat, parses: s.db.parses` onto `s.sdb` in `session.go:849` (fixes O(T²) catalog regression inside `BEGIN ... COMMIT`!).
  2. Replace exclusive `sync.Mutex` on `parseCache` hits with `sync.RWMutex` + SIEVE/clock visited bit (or 16-way sharding) so concurrent reads don't serialize on every query.
  3. Factor `formatIndexDef(desc, ix, 0)` so `pg_indexes` is `O(T·I)` instead of `O(T²·I)`; compute `d.liveParams()` once outside `pg_settings`'s loop; memoize immutable built-in catalogs (`pg_proc`, `pg_operator`, `pg_cast`, `pg_amop`, `pg_amproc`, `pg_description`) with `sync.OnceValue`.
  4. Cache parsed/typed `tableChecks` and constant `columnDefaults` per `*TableDesc` (version-invalidated); route `materializeView`/`staticView` through `dw.parse` (`parseCache`).

### NP-47 · Executor streaming, FK fast paths, & prepared point-select allocation trim · **M**
- **Where:** `sql/fk.go:31-66, 104-169, 266-318`; `sql/exec.go:619-623, 1589-1645, 1862-1968`; `sql/agg.go:1780-1812`; `sql/sql.go`, `sql/join.go`, `sql/plan.go`
- **Profile evidence:** `BenchmarkDLPointSelectPrepared` takes **74 allocs / 4,552 B/op** (`prepareFrom` 20.1%, `buildScope` 13.1%, `planScanOrdered` 9.0%, `conjuncts` 5.4%, `newSubMemo` 4.8%).
- **Fixes:**
  1. Precompute FK ordinals + reuse one rebound `*plan` (or direct `tx.Get` for PK parents) per FK per statement instead of calling `planScan`+`tableEnv`+`newSubMemo` per row; skip redundant parent re-check on `DELETE`.
  2. Stream `SELECT DISTINCT` into `seen` inside `runJoin` (early exit on `LIMIT`); stop `UNION ALL ... LIMIT` after satisfying limit; replace `map[*group][]any` in `execSelectAgg` with flat slice + `topN` when `Limit >= 0`.
  3. Only call `budget.check(top.held())` when `top.add` grows the heap (fixes per-row `CheckMemory()` when `OFFSET+LIMIT` is 0 or a multiple of 1024); reuse `pk` slice and compact `[][]any` in `execUpdate`.
  4. Trim prepared point-select allocations: lazily allocate `subMemo` maps only when a subquery executes (saves 3 map allocs on every non-subquery statement); add a fast 1-table path in `prepareFrom`/`buildScope`/`planScanOrdered` + lazy `Txn.descs` map (single-slot cache for 1-table txns).

---

## Phase 7 — Wire, Driver, Replication & CLI Performance

### NP-48 · `pgwire` per-frame allocation, deadline, & accept-path optimization · **M**
- **Where:** `pgwire/proto.go:126-155`; `pgwire/conn.go:269-315, 856-916, 1169-1218, 1283-1299`; `pgwire/pgwire.go:465-498`; `pgwire/values.go:249, 643-740`; `types.go:206-239`
- **Mechanism & Fixes:**
  1. `readBody` currently allocates 3 heap objects (~728 B) per 5-byte frame because `bytes.Buffer.ReadFrom` grows by `MinRead = 512`. Add a reusable `conn.readBuf` (capped at 64 KiB) using `io.ReadFull` for `n <= readBodyPrealloc`, keeping `bytes.Buffer`+`io.CopyN` only for `n > readBodyPrealloc` (cuts ~15–20 allocs / ~4 KiB per extended query).
  2. Skip redundant `SetReadDeadline` calls in `conn.run()` when `c.r.Buffered() > 0` (arm only before a real network read — cuts 8–10 timer/netpoll updates per pipelined extended query!).
  3. Move 64 KiB `bufio.Writer`, `NewSession()`, map allocations, and `newCancelSecret()` outside `s.mu` (and defer 64 KiB writer + session until auth succeeds).
  4. Reuse `conn.sendBuf` / stack buffers for `ready`, `sendCommandComplete`, `sendRowDescription`, `bind`; append directly into `dst` in `encodeTextArrayBinary`; avoid running `strconv.AppendFloat` twice per ordinary float in `types.go:AppendFloat`.

### NP-49 · Streaming wire result delivery for non-sorting `SELECT`s · **M**
- **Where:** `pgwire/conn.go:743-748, 1024-1046`; `sql/session.go`, `sql/exec.go`
- **Profile evidence:** `BenchmarkDLWireScan100kText` allocates **37.78 MB / 800k objects** building `res.Rows` (`[][]any`) before writing byte 1 to TCP, serializing DB scan (21.7% CPU) and TCP flush (34.8% CPU) instead of overlapping them.
- **Fix:** Add an internal `Session.ExecStmtStream(ctx, st, args, onHeader, onRow)` path for streaming `SELECT`s (no `ORDER BY` needing sort, no window, no `DISTINCT`/setop requiring full materialization, no `UNION`). Emit `RowDescription` on first row (or header callback), encode each borrowed row directly into `c.rowBuf` → `c.w` (64 KiB `bufio.Writer`), and fall back to materialized `ExecStmtCtx` for all other statements. Target: 37.8 MB → ~64 KB peak heap and ~2× throughput on large wire scans.

### NP-50 · S3, `stdlib`, and CLI performance wins · **S**
- **Where:** `replicate/s3/s3.go:41-55, 157-171`; `replicate/merge.go:126-143`; `stdlib/stdlib.go:477-499, 665, 975`; `pgwire/cmd/bytdb/importcsv.go`, `render.go`, `schema.go`
- **Fixes:**
  1. `s3.Client`: set `MaxIdleConnsPerHost: 16` (so all 6 `Restore` workers reuse persistent TLS connections); pre-allocate `Get` buffer from `resp.ContentLength` when `> 0` (4× less allocation churn on 8 MiB chunks).
  2. `replicate/merge.go`: trim leading `full: true` chunks from `r.chunks` so `mergeableRun` stays O(tiers).
  3. `stdlib`: replace global `enginesMu` hold across `bytdb.Open`/`Close` with per-path open/close synchronization; guard `bsql.SplitScript(query)` with `strings.IndexByte(query, ';') >= 0`; clear `r.vals[r.i] = nil` as `rows.Next` advances.
  4. `bytdb` CLI: in `.import`, read at most 2 rows (not 10,001) when target table exists, cap sample by 16 MiB for new tables, and batch multi-row prepared `INSERT`s (100–250 rows/stmt, falling back to row-by-row on error for exact line numbers); stream `render.go` exporters via `bufio.Writer`; pre-compile `orderViews` regexes O(V).

---

## Phase 8 — Verification, Fuzzing & Benchmark Gates

Every PR lands with its own verification before moving to the next phase:

1. **Regression tests (Phases 1–4):**
   - Port each reliability finding's minimal repro into its owning package's `*_test.go`.
   - Deadlock/hang tests (`NP-03`, `NP-06`, `NP-07`, `NP-11`, `NP-12`, `NP-19`) MUST run inside goroutines with bounded timeouts so regressions fail fast instead of hanging CI.
   - Run `go test -race -count=1 ./...` across root, `./pgwire`, `./stdlib`, `./replicate`, `./tuple`, `./decimal`, `./interval`, `./jsonb` (both in workspace and with `GOWORK=off` once pins match).
2. **Fuzz corpus expansion (Phase 2):**
   - Seed `FuzzParse` / `FuzzExec` with chained `EXPLAIN`, deep `DEFAULT (((...)))`, chained `BETWEEN SYMMETRIC` / `IS DISTINCT FROM`, nested `substring(...)`, extreme `::numeric(p,s)` / `::bit(n)`, `repeat`/`lpad` overflow cases, and `COALESCE(NULL::interval, 'x')`.
   - Seed `FuzzTupleOrder` with `1e-16383`, `5e-16383`, `123e-16383`, and `0e1000000000` JSONB; seed `pgwire` fuzzing with truncated `Bind`/`Execute`/`Describe`/`Close` frames and extreme binary `numeric`/`timestamp`/`date` values.
3. **Postgres 17 differential suite (`sql/difftest/`, Phase 3):**
   - Add corpus files covering `HAVING` with `FILTER`/`ORDER BY`, `SELECT DISTINCT ... ORDER BY t.x NULLS FIRST`, calendar-month `INTERVAL` `RANGE` windows, `ON CONFLICT` with `citext`/`numeric(p,s)`/`varchar(n)`, `CASE`/`COALESCE` cross-type joins and `DISTINCT`, `IN`/`ANY` `date` vs `timestamp`, `EXPLAIN`/`Describe` on `UPDATE ... FROM` / `DELETE ... USING`, and `ORDER BY $1`.
4. **Performance gates (`benchstat`, Phases 5–7):**
   - Capture before/after `benchstat` (`-count=6`) on all existing `BenchmarkDL*` benchmarks across root, `./sql`, and `./pgwire`.
   - Add targeted benchmarks for previously unmeasured paths fixed here: sliding & `EXCLUDE` window frames, `AT TIME ZONE` over 10k rows, `LIKE` prefix/contains over 100k rows, `BYTEA` PK point lookup, 10k-row FK-checked `INSERT`, `pg_indexes` on 200 tables, and `pgwire` pipelined extended-query loop.
   - Expected target improvements on existing benchmarks:
     - `BenchmarkDLCountSum100k`: ~300k → **~100k allocs** (3× fewer) and ~25–40% faster.
     - `BenchmarkDLGroupBy100k`: ~747k → **~250k allocs** (3× fewer) and ~35–50% faster.
     - `BenchmarkDLHashJoin` & `BenchmarkDLCatalogAttributes200`: **~50–90% fewer allocs** and ~2–4× faster.
     - `BenchmarkDLIndexNLJoin`: **~40–60% fewer allocs** and ~1.8–2.5× faster.
     - `BenchmarkDLPointSelectPrepared`: **74 → ~25–35 allocs** and ~30–45% faster.
     - `BenchmarkDLWireScan100kText`: **37.8 MB → ~64 KB peak heap** and ~1.5–2× faster.

### Measured (Apple M3, `go1.26.1`, benchstat `-count=6`, all p ≤ 0.05 unless marked ~)

**NP-37** (`ed4bd2a`, measured 2026-12-13): the new `BenchmarkDLIndexScan`
(10k-row full scan of each secondary-index shape, one column read).

| Index | Time | Allocs/op |
|---|---:|---:|
| `by_k` (plain) | −14.1% | 69.5k → 39.7k |
| `by_kd` (descending) | −14.9% | 69.5k → 39.7k |
| `by_u` (unique) | −14.8% | 69.2k → 39.7k |
| `by_s` (text) | −24.1% | 89.5k → 39.7k |

**NP-38** (`738abe4` vs `ed4bd2a`, measured 2026-12-14, N-116). Method: the
`ed4bd2a` tree was extracted with `git archive`, each side's test binaries
built once, then run alternately (base, head) in two rounds of `-count=3`
so drift lands on both sides. The baseline saved on 2026-12-13 agrees with
the fresh `ed4bd2a` run within 1.5% (IndexScan +2.8%), so the two runs are
comparable. `FuzzTupleOrder` (60 s, 21.8M execs) and `FuzzTupleRoundTrip`
(60 s, 3.2M execs) ran clean on `738abe4`.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLCountSum100k` | 12.58 → 10.50 ms (−16.5%) | 299.9k → 200.1k (−33.3%) | 9.16 → 8.40 MiB |
| sql `DLGroupBy100k` | 22.48 → 19.58 ms (−12.9%) | 747.4k → 647.7k (−13.4%) | 20.2 → 19.5 MiB |
| sql `DLStringAgg100k` | −4.8% | 1.037M (same) | same |
| sql `DLPointSelect` | −3.2% | 71 → 69 | 4.38 → 4.36 KiB |
| sql `DLPointSelectPrepared` | 2.104 → 2.037 µs (−3.2%) | 71 → 69 | 4.38 → 4.36 KiB |
| sql `DLTopNUnindexed` | −10.8% | 299.8k (same) | same |
| sql `DLHashJoin` | 29.93 → 25.64 ms (−14.3%) | 987.1k → 767.4k (−22.3%) | 31.2 → 29.6 MiB |
| sql `DLIndexNLJoin` | 55.75 → 50.26 ms (−9.8%) | 1,092.2k → 894.8k (−18.1%) | 34.3 → 32.0 MiB |
| sql `DLInSubquery` | −9.2% | 501.1k (same) | same |
| sql `DLCatalogAttributes200` | 128.6 → 113.9 µs (−11.4%) | 6,236 → 5,035 (−19.3%) | 83.9 → 74.3 KiB |
| root `DLIndexScan/*` | −5.5% … −7.2% | 39.7k (same) | same |
| root `DLEngineGet` | 435.9 → 397.2 ns (−8.9%) | 12 → 11 | 415 → 399 |
| root `DLEngineGetParallel` | 186.4 → 178.0 ns (−4.5%) | 12 → 11 | 415 → 399 |
| root `DLWriteTxnOneInsert` | ~ | 31 → 29 | ~ |
| root `DLUpdateUnindexedCol` | −2.0% | 38 → 34 | −0.6% |
| root `DLInsertIdentity` | ~ | 13 → 10 | 834 → 823 |
| root `DLInsertIndexed` | −1.7% | 42 → 38 | ~ |
| pgwire `DLWireScan100kText` | 40.39 → 39.03 ms (−3.4%) | 799.9k (~) | ~ |
| pgwire `DLWireScan100kBinary` | 25.66 → 24.42 ms (−4.8%) | 799.8k (same) | ~ |
| pgwire `DLWirePointRead` / `…Unix` | ~ | 105 → 103 | −0.3% |

- **The key-masking expectation holds exactly:** `DLCountSum100k` and
  `DLGroupBy100k` each lose 100k allocations (one boxed `id` per row).
  `DLHashJoin` loses 220k: 110k unread keys (`orders.id`, `cust_noidx.pk`)
  and 110k from `hashJoinKey`'s float64 key no longer being re-boxed by
  `normalizeFloat` inside `tuple.Encode` (one per probe and build row). NP-39 is expected
  to take the next 100k from `DLCountSum100k` (the per-row `[]any`).
- **Where allocations did not move, the query names the key.**
  `DLTopNUnindexed` and `DLStringAgg100k` read `id` (select list, aggregate
  ORDER BY), and the wire scan reads every column. `DLInSubquery` names only
  `cust.id`, but `sql/colneed.go` collects column *names* whatever their
  qualifier (a deliberate over-approximation), so `orders.id` is decoded
  too. The same holds for `DLIndexNLJoin`'s `c.id = o.cust`. A probe
  against a copy of `cust` keyed `k` confirmed the cost: 99.7k fewer
  allocations on each query (N-117, a qualifier-aware mask). Their time
  still fell 3–11% from the encoder/decoder changes.
- **`DLIndexNLJoin`** fell 18% in allocations from NP-38 alone. NP-37
  doesn't touch it (it probes `cust`'s primary key), so the plan's NP-37
  evidence for it was wrong.

**NP-39** (measured 2026-12-14 against `aa91c35`; same method as NP-38:
`git archive` base tree, prebuilt binaries, base/head alternating in two
rounds of `-count=3`). The first run exposed two regressions, both fixed
before the numbers below (see the last bullets). The PG17 difftest (51
corpus files), the `/verify` wire check and `-race` ran clean on the
final code.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLCountSum100k` | 10.68 → 8.55 ms (−19.9%) | 200.1k → 100.1k (−50.0%) | 8.40 MiB → 789 KiB (−90.8%) |
| sql `DLGroupBy100k` | 19.84 → 17.86 ms (−10.0%) | 647.7k → 547.7k (−15.4%) | 19.5 → 11.8 MiB (−39.2%) |
| sql `DLStringAgg100k` | 32.88 → 30.19 ms (−8.2%) | 1,037.4k → 937.4k (−9.6%) | 40.2 → 32.6 MiB (−19.0%) |
| sql `DLTopNUnindexed` | 10.80 → 9.25 ms (−14.4%) | 299.8k → 199.8k (−33.4%) | 9.16 → 1.53 MiB (−83.3%) |
| sql `DLHashJoin` | 25.67 → 23.37 ms (−9.0%) | 767.4k → 667.4k (−13.0%) | 29.6 → 21.9 MiB (−25.8%) |
| sql `DLIndexNLJoin` | 50.52 → 48.91 ms (−3.2%) | 894.8k → 794.8k (−11.2%) | 32.0 → 24.4 MiB (−23.8%) |
| sql `DLInSubquery` | 16.59 → 14.47 ms (−12.8%) | 501.1k → 400.6k (−20.1%) | 11.6 → 3.95 MiB (−66.0%) |
| sql point selects, IN-lists, catalog | ~ | same | same |
| root (all) | ~ | same | same |
| pgwire `DLWireScan100k*` | ~ (Text +1.6%, two outlier samples) | same | same |
| pgwire `DLWirePointRead` / `…Unix` | ~ | same | same |

The sql suite came out at −5.8% geomean time, −12.4% allocations and
−37.3% bytes.

- **The plan's expectation holds exactly.** `DLCountSum100k` lost the
  per-row `[]any` (100k), so with NP-38 it went 299.9k → 100.1k
  allocations (−66.6%; the plan said ~67%). Its bytes fell 91%: the row
  slices were nearly all of them. Each aggregate, join, top-N and IN
  subquery above lost one slice per scanned row of its driving table.
- **API, as built:** `ScanOptions.ReuseVals` (rows are lent: `Vals` is
  valid only for the loop body; the values in it are fresh per row and
  may be kept) plus `ScanOptions.Scratch *[]any`, a slot that carries the
  reused slice from one scan to the next, so a nested loop's inner step
  or an IN-list's probes allocate it once. Internally `decodeRowInto`
  decodes into a cleared slice. **The next release notes must list
  `ReuseVals` and `Scratch`.**
- **SQL:** each join row carries a `lent` flag through `rec`/`stepNext`.
  A row is lent when it is a scan's scratch slice or a virtual table's
  shared row that passed through uncopied. At the yield, `runJoin`
  copies a lent row (its consumer keeps rows) and `runJoinLent` doesn't.
  `runJoinLent` serves aggregates, all six subquery shapes and the window
  base copy. `execSelect` lends rows when it collects through top-N
  (`topN.offer` copies only rows that enter the heap, and later winners
  reuse the slice of the row they displace) or a set-returning select
  list (which copies every row). The hash build copies only the rows it
  holds. The FK existence probe lends.
- **Point gets are not lent.** `tx.Get` returns a fresh row, and copying
  it at the yield would add an allocation. A get plan therefore gets no
  scratch slot. A plan is a get for every IN-list probe or for none.
- **Regression 1 (fixed):** `execSelect` kept the top-N scratch row in a
  closure-captured variable, which the closure also assigned. Go
  heap-allocates such a variable on its own, so every SELECT paid +1
  allocation (24 B): point selects, IN-lists, catalog queries, wire point
  reads. The scratch now lives on the `topN`.
- **Regression 2 (fixed):** `SELECT * FROM t` (the wire scans) keeps every
  row. There lending saves nothing and costs a clear and a copy per row
  (+2.7% on `DLWireScan100kText`). A scan step whose rows pass straight
  to a keeping consumer, with no ON and no WHERE, now hands its rows over
  as before (`keepsAll` in `rec`).
- **What is left per row in the joins:** `DLIndexNLJoin`'s inner side is a
  point get on `cust` per outer row. `Txn.Get` decodes every column into
  a fresh slice and ignores the plan's mask (N-118).

**NP-40** (measured 2026-12-14 against `28251e3`; same method as NP-38
and NP-39: `git archive` base tree, prebuilt binaries, base/head
alternating in two rounds of `-count=3`). The new
`BenchmarkDLUpdateFKParent200` was copied into the base tree so that
both sides run it. The tests, `-race`, the PG17 difftest (51 corpus
files) and a `/verify` wire check (FK enforcement on both protocols, DDL
churn under 4 concurrent readers) passed on the final code.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| root `DLEngineGet` | 404.4 → 343.7 ns (−15.0%) | 11 → 6 (−45%) | 399 → 303 (−24%) |
| root `DLEngineGetParallel` | 179.0 → 147.5 ns (−17.6%) | 11 → 6 (−45%) | 399 → 303 (−24%) |
| root `DLWriteTxnOneInsert` | ~ | 29 → 24 | −0.6% |
| root `DLUpdateUnindexedCol` | ~ | 34 → 29 | −0.8% |
| root `DLInsertIndexed` | ~ | 38 → 33 | −2.2% |
| root `DLInsertIdentity` | ~ | 10 → 9.5 (~) | −1.9% |
| sql `DLUpdateFKParent200` (new) | 69.64 → 20.05 µs (−71.2%) | 1,719 → 79 (−95.4%) | 50.9 → 11.8 KiB (−76.8%) |
| sql `DLPointSelectPrepared` | 2.109 → 2.021 µs (−4.2%) | 69 → 64 | 4.36 → 4.26 KiB |
| sql `DLPointSelect` / `DLUUIDPointSelect` | ~ / −4.3% | 69 → 64 / 66 → 61 | −2.3% / −2.2% |
| sql `DLInList10PK` / `DLAnyArrayPK` | −1.4% / −1.3% | 198 → 193 / 164 → 159 | −1.3% / −1.1% |
| sql 100k-row scans and joins | see below | same | same |
| pgwire `DLWirePointRead` / `…Unix` | ~ | 103 → 98 | −1.1% |
| pgwire `DLWireScan100k*` | ~ / −1.2% (Binary) | same | same |

The root suite came out −19.7% in allocations; the sql suite −8.9%
geomean time, −20.1% allocations and −9.9% bytes, most of it from the
new benchmark.

- **The plan's expectation holds, and the key cache takes it further.**
  The plan asked for a 1-allocation `descKey`, and `descKey` now costs
  exactly that (a stack buffer and the new `tuple.AppendString`). The
  cache's per-name slot also keeps its key, so a resolution of a cached
  table never builds one and allocates nothing at all. That is all 5
  allocations `Get`, a point select, an insert and a wire point read
  each lost. (`InsertIdentity` resolves once per 100-row transaction, so
  it lost 0.05 per row, which flips its rounded count between 9 and 10.)
- **Lock-free reads:** `EngineGetParallel` fell 17.6% against 15.0% for
  the single-goroutine `EngineGet`. Part of the parallel gain is
  `cacheMu.RLock` gone from every call. The cache map is copy-on-write
  behind an `atomic.Pointer`, and each name's entry is swapped in place
  in its own slot. So the common write, re-parsing a table after its
  DDL, takes no lock and copies nothing. Only a new name or an eviction
  copies the map. `Open` builds the whole map and publishes it once.
- **Pointer-identity blob check:** btypedb returns the slice it stores,
  so the cache now keeps that slice instead of a string copy, and
  `sameBlob` compares pointers before bytes.
  `TestNP40OpenFillsCache` pins that premise. A miss no longer copies
  the descriptor JSON either.
- **Catalog walks were the big one.** Every SQL DELETE, and every UPDATE
  that changes a row, walks the whole catalog once per transaction for
  the target's inbound FKs, referenced or not. Per table the walk
  decoded the name out of the key (`tuple.Decode`), rebuilt the key, and
  did a second `Get` for bytes `Ascend` had just yielded. Then
  `ReferencingFKs` deep-copied every referencing descriptor. Now the
  name is a substring of the key (`descNameFromKey`), the yielded bytes
  go straight to the cache (`descFromBlob`), and the SQL layer reads the
  memo through the new `Txn.ReferencingFKsShared`. Over 203 tables that
  is 1,719 → 79 allocations per UPDATE and 3.5× faster. `DropTables`'
  dependent walk takes the same path.
- **Two 100k-row scans came out slightly slower,** and NP-40 does not
  touch them per row. The first run showed `DLCountSum100k` +3.4% and
  `DLGroupBy100k` +1.3%. A focused rerun (4 alternating rounds of
  `-count=4`, n=16) gave +0.86% and +0.68%, significant but small. The
  per-row code is unchanged, and the change per statement (one
  descriptor resolution) is under a microsecond, against the ~75 µs that
  +0.86% represents. Likely code layout; not investigated further. Their
  allocations and bytes are unchanged.
- **API, as built:** `Txn.ReferencingFKsShared` (read-only: the shared
  descriptors and the transaction's memo slice) and
  `tuple.AppendString`. **The next release notes must list both.**
- **Not done here (raised):** `Engine.TableShared`'s memo still takes
  `latestMu.RLock` per call, which matters for parallel SQL (N-119; no
  parallel SQL benchmark yet). The wire check also found that pgwire
  refuses 5–7% of extended-protocol reads racing a concurrent `ALTER`
  with `0A000`, where Postgres makes the `ALTER` wait. The baseline
  behaves the same, so it predates NP-40 (N-120).

**NP-41** (measured 2026-12-14 against `0306bfd`; same method as NP-38
to NP-40: `git archive` base tree, prebuilt binaries, base/head
alternating in two rounds of `-count=3`). The new `bench_np41_test.go`
and `BenchmarkAppendJSONB/deep` were copied into the base tree so both
sides run them; the DDL benchmarks run at `-benchtime 40x`, each op on a
freshly filled 10k-row table built outside the timer. The tests, `-race`
(root, sql, stdlib, tuple), the PG17 difftest (51 corpus files), 60 s of
`FuzzFormatJSONB` (571k execs, now also checking both reorder paths) and
of `FuzzTimestampRoundTrip` (3.6M execs), and a bytdbd-vs-PG17 wire
check (42 checks, below) passed on the final code.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| root `AppendJSONB/deep` (new: 117 KB, 9,000 levels out of order) | 28.54 → 2.31 ms (−91.9%) | 0 → 40 | 0 → 2.4 MiB |
| root `AppendJSONB/render` (typical record) | +1.8% (see below) | 0 | 0 |
| root `DLSetNotNull10k` (new) | 1,806 → 475 µs (−73.7%) | 70,303 → 169 (−99.8%) | 2.41 MiB → 46 KiB |
| root `DLAddForeignKey10k` (new) | 4.06 → 1.81 ms (−55.4%) | 190.1k → 20.4k (−89.3%) | 4.24 → 1.12 MiB |
| root `DLCreateIndex10k` (new) | 5.16 → 4.13 ms (−20.0%) | 90.9k → 30.9k (−66.0%) | 8.18 → 6.88 MiB |
| root `DLAddIdentity10k` (new) | 3.25 → 2.62 ms (−19.5%) | 40.2k → 20.4k (−49.2%) | 11.4 → 8.8 MiB |
| root `DLAddColumnDefault10k` (new) | 3.10 → 2.63 ms (−15.4%) | 30.4k → 20.4k (−33.0%) | 11.4 → 8.8 MiB |
| root `DLNextValOCC` (new) | 324.2 → 122.3 ns (−62.3%) | 13 → 6 | 740 → 116 |
| root `DLParseTimestamp/date` (new) | 1,587.5 → 77.1 ns (−95.2%) | 39 → 0 | 1,352 → 0 |
| root `DLParseTimestamp/T` | 1,181.5 → 118.8 ns (−89.9%) | 26 → 0 | 872 → 0 |
| root `DLParseTimestamp/zoneZ` | 605.9 → 71.1 ns (−88.3%) | 17 → 0 | 536 → 0 |
| root `DLParseTimestamp/space` | 710.3 → 159.1 ns (−77.6%) | 9 → 0 | 360 → 0 |
| root `DLParseTimestamp/offset` (+05:30) | 221.2 → 198.2 ns (−10.4%) | 3 (same) | same |
| root `DLUpdateNoIndex` (new) | −0.9% | 28 → 27 | −0.8% |
| root `DLCheckMemoryParallel` (new) | ~ (2.5 ns) | 0 | 0 |
| sql `DLUpdateFKParent200` | ~ | 79 → 78 | −0.3% |
| root, sql and pgwire suites otherwise | ~ (sql −0.1% geomean; `DLHashJoin` −2.1%, `DLCountSum100k` −1.2%, `DLTopNUnindexed` +0.8%) | same | same |

- **`FormatJSONB` is linear now.** The in-place reorder moved each
  reordered object's body once per reordered level above it: O(N·D).
  It now has a move budget (`4·len + 4 KiB`); once a reorder would
  overdraw it, every out-of-order object finishing after that is recorded
  (its body and sorted member spans), and `applyReorders` rearranges all
  of them in one pass at the end, copying only the outermost recorded
  objects and moving each byte once. The switch is one-way and
  sound part-way (objects finish innermost first, and a reorder never
  changes a body's length). The deep document's remaining 2.3 ms is
  mostly the 9,000-deep recursion (stack growth, GC scanning the stack)
  and the bookkeeping slices, not copying. Over the wire it reads back in
  2.5–3.0 ms, byte-identical to the expected text.
- **The plan's literal fix ("sort member spans before rendering") was
  not used:** finding a member's value span means skipping the value,
  which re-scans everything nested in it once per level, still O(N·D).
- **`AppendJSONB/render` +1.8% is mostly layout.** The untouched
  `AppendJSONB/copy` (a plain `append`) moved +3.5% between the same two
  binaries. A head tree built with the *old* renderer swapped in put
  `copy` at +2.6% and `render` at +1.3% against head (n=16+32), so the
  renderer change costs ordinary documents ≤ ~1%.
- **DDL backfills:** `ADD COLUMN DEFAULT` encodes the constant
  (ID, value) pair once and builds each row's value in one exact-size
  allocation (3.0 → 2.0 allocations per row over a bare ADD COLUMN;
  identity 4.0 → 2.0, measured by `TestNP41BackfillAllocsPerRow`). The
  stored bytes are identical to before (`TestNP41BackfillBytes` passes on
  both trees). `SET NOT NULL` walks values with `DecodeInt`/`Skip` and the
  new `tuple.IsNull`, allocation-free per row. `CREATE INDEX` and
  `ADD FOREIGN KEY` decode only the indexed/key columns into one lent
  slice; the FK scans also encode into one reused buffer.
- **`SET NOT NULL` now answers exactly as `decodeRow` reads.** The base
  run exposed two shapes `encodeRowValue` never writes, where the old
  walk disagreed with what a reader sees: a non-int column tag (skipped
  before, now reported as corruption), and two pairs for one column (it
  passed the row if any pair held a value; a reader sees the last pair,
  which now decides).
- **`memGuard`:** the plan's stack `[2]metrics.Sample` cannot work:
  `metrics.Read` passes its argument to a runtime function with no Go
  body, so escape analysis sends any buffer to the heap. Instead the
  guard owns one buffer, used only by the goroutine that wins a new
  `sampling` flag (single flight). Losers keep the expiring verdict if it
  is at most one interval past due, else read for themselves, so
  staleness is bounded by two intervals. A shared reading costs one
  allocation (the verdict) instead of two. The parallel `CheckMemory`
  benchmark shows nothing at 2.5 ns/op: expiries are once per 2 ms.
- **`Engine.NextVal`/`SetVal` under concurrent writes** go straight to
  the allocator / `setValDirect`, as `NextSeq` does, keeping the
  DDL-callback refusal. As with `NextSeq`, a draw from a reserved range
  can succeed after `Close`. The 6 allocations left are `sqlSeqKey`'s
  variadic key build (4) and `allocSeqObj` (2).
- **`updateRow`:** no row copy when the table has no secondary index
  (−1 allocation per update, `DLUpdateNoIndex`, `DLUpdateFKParent200`).
  The `uint64` bit set for `touched` changed nothing measurable on
  `DLUpdateUnindexedCol` (4 columns): Go 1.25+ already stack-allocates a
  small non-escaping `make([]bool, n)`. It helps tables of 33–64 columns.
- **`ParseTimestamp`** picks the layout from the text's shape
  (`tsLayoutFor`) before the full loop, and `specialTime` skips its case
  fold for digit-led text. `TestNP41TimestampLayoutPick` checks results
  and errors against the old loop over 5,250 inputs, and that every
  layout before a successful pick fails.
- **`ordByName`** is built even when column IDs pass the 4096 cap; the
  ID table itself still falls back to a linear scan there.
- **Wire check (bytdbd vs PG17, 42 checks, all equal):** jsonb output
  over simple, extended-text and binary formats (nested, array-heavy and
  200–400-level documents, plus a 2,000-level one PG17 accepts), ADD
  COLUMN with int/text/uuid defaults and identity (numbers in key order,
  next draw), SET NOT NULL refused then allowed, CREATE INDEX / UNIQUE
  INDEX (duplicate refusal code and message), UPDATE moving index
  entries, ADD FOREIGN KEY valid and a composite dangling key (DETAIL
  `Key (a, b)=(7, zz) is not present in table "np41_p2".`), UPDATE …
  RETURNING without indexes, and 19 timestamptz inputs including the
  out-of-range ones (SQLSTATE).
- **API, as built:** `tuple.IsNull`. **The next release notes must list
  it**, and the two behaviour notes above (`SET NOT NULL` on malformed
  rows; `NextVal` after `Close` under concurrent writes).

**NP-42** (measured 2026-12-14 against `6920170`; same method as NP-38
to NP-41: `git archive` base tree, prebuilt binaries, base/head
alternating in two rounds of `-count=3`). The new `bench_np42_test.go`
was copied into the base tree so that both sides run it. The tests,
`-race` (root, sql, stdlib, tuple), vet, staticcheck, the PG17 difftest
(52 corpus files, with the new `9o_hash_keys.sql`, mutation-checked:
dropping the streamed delimiter fails 5 of its lines), 60 s of the new
`FuzzNP42HashKey` (1.89M execs) and a bytdbd-vs-PG17 wire check (41
checks, below) passed on the final code.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLHashJoin` | 23.93 → 16.67 ms (−30.3%) | 667.4k → 227.4k (−65.9%) | 21.9 → 16.9 MiB (−23.0%) |
| sql `DLCatalogAttributes200` | 115.1 → 52.4 µs (−54.5%) | 5,026 → 223 (−95.6%) | 74.4 → 17.7 KiB (−76.2%) |
| sql `DLGroupBy100k` | 18.14 → 13.75 ms (−24.2%) | 547.7k → 247.7k (−54.8%) | 11.8 → 8.3 MiB (−30.0%) |
| sql `DLStringAgg100k` (ORDER BY id) | 30.77 → 25.15 ms (−18.3%) | 937.4k → 537.4k (−42.7%) | −0.1% |
| sql `DLInSubquery` | 14.76 → 11.65 ms (−21.1%) | 400.6k → 199.6k (−50.2%) | 3.95 → 1.65 MiB (−58.3%) |
| sql `DLCountSum100k` (no GROUP BY) | 8.64 → 7.55 ms (−12.6%) | same | same |
| sql `DLIndexNLJoin` (count(*), no GROUP BY) | −3.8% | same | same |
| sql `DLInList10PK` | −9.3% | 193 → 155 | −5.2% |
| sql `DLStringAggNoOrder100k` (new) | 25.22 → 16.88 ms (−33.1%) | 737.6k → 387.6k (−47.5%) | 30.3 → 8.6 MiB (−71.7%) |
| sql `DLStringAggWindow2k` (new, running frame) | 16.32 → 1.10 ms (−93.3%) | 55.7k → 31.9k | 33.1 → 2.7 MiB (−91.7%) |
| sql `DLGroupByText100k` (new) | −18.4% | 400.1k → 200.1k | −59.9% |
| sql `DLGroupByTwoKeys100k` (new) | −20.2% | 637.7k → 347.7k | −37.0% |
| sql `DLCountDistinct100k` (new) | −26.3% | 307.6k → 107.6k | −56.9% |
| sql `DLSelectDistinct100k` (new) | −14.9% | 507.8k → 307.8k | −7.6% |
| sql `DLHashJoinText` (new) | −14.0% | 470.2k → 250.2k | −28.7% |
| sql `DLCatalogColumns200` | +0.9% (see below) | same | +0.02% |
| sql point selects, TopN, UpdateFKParent200 | ~ | same | same |
| pgwire (all four) | ~ | same | same |

The sql suite came out at −24.9% geomean time, −39.7% allocations and
−34.7% bytes. Root has no changed code path (only the new
`tuple.AppendFloat`) and was not rerun.

- **The plan's expectations hold or are beaten.** It asked for 44–94%
  fewer hash-join and GROUP BY allocations: HashJoin −66%,
  CatalogAttributes200 −96%, GroupBy100k −55% (547.7k → 247.7k, against
  the plan's ~250k). What is left per row is value decoding (a boxed
  int or float) and, in the joins, the combined row per match (N-123).
- **Keys (`hashkey.go`):** `appendHashKey(dst, vals)` writes hashKey's
  bytes (checked byte for byte against the old builder, which stays in
  the test as the oracle, and by the fuzz target) without boxing: the
  int folds go through `tuple.AppendInt`, NaN and the infinities
  through pre-boxed values, and every value that keeps its form is
  handed to `tuple.Append` as the interface it already is (the variadic
  slice stays on the stack; only freshly boxed values escape).
  `appendJoinKey` does the same for the join's float line, through the
  new `tuple.AppendFloat`. `hashKey` itself is now `appendHashKey(nil,
  ...)`, so its callers that keep the key are unchanged.
- **Probes:** `count(DISTINCT)`, the IN-list and IN-subquery probes,
  `dedupRows`, `dedupScalars`, set operations, the scalar-subquery
  DISTINCT and UPDATE ... FROM's first-match set build their keys in a
  stack or reused buffer; a map lookup reads it in place and only an
  insertion copies it. The window partition key is left to NP-43.
- **Hash join (`joinTable`):** the map holds bucket indexes, so a build
  row for a known key is filed with a lookup and an append, not a map
  assignment (which converts the key to a string, allocating, every
  time). Each table builds keys in its own scratch buffer.
- **GROUP BY (`grouper`):** a scratch key-value slice and buffer, copied
  only when a row opens a group. Without GROUP BY, `aggScanOneGroup`
  feeds one group with no key and no map (that is CountSum100k's and
  IndexNLJoin's gain).
- **Specialized maps, measured separately** (same head, toggled by
  `specializeGroups`/`specializeJoins`, n=6): over the generic zero-alloc
  versions they gave GroupBy100k −8.5%, HashJoin −9.5%, StringAgg100k
  −5.8%, CatalogAttributes200 −17.5%, so they were kept.
  - One GROUP BY key picks its map from the first non-NULL value:
    `int64` → `map[int64]*group`, `string` → `map[string]*group` keyed by
    the value itself, NULL's group aside. `sorted()` reproduces key-byte
    order (NULL first, then ints numerically or strings bytewise). Any
    other value moves every group to the generic map first, so grouping
    never depends on the mode.
  - A one-column hash join whose two sides are statically int64-backed
    (int, date, timestamp, money) keys buckets by the int64. A non-int64
    value on either side re-keys the table onto the float line; ints
    above 2^53 that share a float key merge then, which only reorders
    rows within the merged bucket. Catalog oid joins take this path.
- **string_agg:** without ORDER BY in the call it appends each value to a
  per-group `strings.Builder` as it arrives (delimiter still evaluated
  per row, values still charged to the budget); `value()` returns the
  builder's string without a copy. A window's running frame reads it
  after every row, which made `DLStringAggWindow2k` O(rows) instead of
  O(rows²): −93%. With ORDER BY, one key is kept inline in the item (a
  one-element slice per row before); two or more keep the slice. The
  plan's fix alone would not have touched `DLStringAgg100k`, which has
  ORDER BY id; the inline key is what took its 100k allocations.
- **Group order for floats** is key-byte order, not numeric: integral
  floats fold to int keys, whose tag sorts first, so 1.5 comes after 3.
  That predates NP-42 (SQL leaves it unspecified); the tests pin it.
- **`DLCatalogColumns200` +0.9%** (focused rerun, 4 alternating rounds
  of `-count=4`: +1.16%, p<0.001, n=16) runs no code NP-42 changed per
  row; a base/head CPU-profile diff showed only scheduler noise. Its
  +1 byte per op looked like the new `joinStep.hashInts` growing the
  struct, so the field was moved into `colsDone`'s padding (the struct
  keeps its pre-NP-42 size). A rerun after the move still read +0.78%
  (p=0.021, n=16) and the same +0.02% bytes, so the byte is not
  joinStep's either. Left as layout; not investigated further.
- **Wire check (bytdbd vs PG17, 41 checks, all equal):** 32 simple-
  protocol queries compared as raw text bytes and 9 extended-protocol
  queries with `$n` parameters compared as decoded values, over 20k- and
  3k-row tables: GROUP BY int / text / date / float / two keys /
  expression with NULL keys, ungrouped aggregates over zero rows, hash
  joins int = int, date = date, text = text, int = float, LEFT JOIN and
  three-way, count DISTINCT, IN lists and subqueries, DISTINCT,
  INTERSECT / EXCEPT ALL / UNION, string_agg streamed (scan order,
  per-row and NULL delimiters, FILTER, citext, all-NULL, '') and held
  (one key, two keys, NULLS FIRST), array_agg ORDER BY, window
  string_agg (running, partitioned, sliding), and the catalog oid join.
- **API, as built:** `tuple.AppendFloat`. **The next release notes must
  list it.**

**NP-43** (measured 2026-12-14 against `6876098`; same method as NP-38
to NP-42: `git archive` base tree, prebuilt binaries, base/head
alternating in two rounds of `-count=3`). The new `bench_np43_test.go`
was copied into the base tree so that both sides run it. Only the sql
suite ran: root and pgwire have no changed path. The following passed on
the final code:
- the tests, `-race` on sql, vet and staticcheck
- the PG17 difftest: 53 files, with the new `9p_window_frames.sql`
  (mutation-checked: dropping the numeric-scale guard fails its sliding
  sum line)
- a 19-check bytdbd-vs-PG17 wire check over 20k rows (below)

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLWindowRowNumber100k` (one partition, 2-key sort) | 66.41 → 38.62 ms (−41.9%) | 999.9k → 499.6k (−50.0%) | 86.9 → 42.9 MiB |
| sql `DLWindowRankPart100k` (10k partitions) | 58.53 → 23.42 ms (−60.0%) | 1,677.6k → 407.6k (−75.7%) | 120.4 → 35.7 MiB |
| sql `DLWindowRunningSum100k` (default frame) | 68.01 → 28.35 ms (−58.3%) | 2,100.4k → 699.9k (−66.7%) | 157.5 → 41.9 MiB |
| sql `DLWindowSlidingSumInt20k` (201 rows wide) | 176.8 → 4.55 ms (−97.4%) | 4,289k → 99.4k (−97.7%) | 575.3 → 10.0 MiB |
| sql `DLWindowSlidingSumFloat20k` (recomputed) | 176.3 → 31.1 ms (−82.4%) | 4,290k → 99.9k (−97.7%) | 575.3 → 10.0 MiB |
| sql `DLWindowSlidingMax20k` (deque) | 187.1 → 4.38 ms (−97.7%) | 4,270k → 79.9k (−98.1%) | 575.2 → 9.9 MiB |
| sql `DLWindowSlidingRangeCount20k` | 25.98 → 9.44 ms (−63.7%) | 738.2k → 118.4k (−84.0%) | 83.4 → 9.6 MiB |
| sql `DLWindowExcludeCurrent2k` (whole partition) | 166.6 → 0.81 ms (−99.5%) | 4,044k → 27.6k (−99.3%) | 551.9 → 1.3 MiB |
| sql `DLWindowExcludeGroup2k` | 4.27 → 0.51 ms (−87.9%) | 106.5k → 9.1k (−91.5%) | 13.1 → 0.8 MiB |
| sql `DLWindowNthValueSliding20k` | 11.48 → 4.26 ms (−62.9%) | 339.9k → 79.9k (−76.5%) | 30.6 → 9.5 MiB |
| sql `DLStringAggWindow2k` (NP-42's, running frame) | 1.09 → 0.51 ms (−53.2%) | 31.9k → 11.9k (−62.8%) | 2.74 → 0.98 MiB |
| sql, the 21 non-window benchmarks | ~ (−2.7% … +1.2%) | same | same |

The sql suite came out at −49.3% geomean time, −56.2% allocations and
−59.0% bytes. Among the unchanged paths, `DLGroupBy100k` (+1.16%,
p=0.026), `DLUUIDPointSelect` (+1.13%) and `DLPointSelect` (+0.44%) run
no code NP-43 changed, and others moved the other way (`DLHashJoin`
−2.7%, `DLCatalogAttributes200` −1.2%). Read as layout noise.

- **The plan's mechanism holds.** Each part is described below.
- **Partitions (`winExec.partitions`):** a counting sort over one index
  array. The key is built in a reused buffer and a lookup reads it in
  place (NP-42's probe pattern), so 10k partitions cost four
  allocations, not several each.
- **Sort and keys (`sortPartition`):** the window ORDER BY is evaluated
  once per row into one flat backing array. The sort entries carry
  their key slice, so a comparison reads no map. The sort is pdqsort
  with the base row index as its last key, which is the old stable
  order, since rows arrive ascending. A mutant without the tiebreak
  fails `TestNP43TiesKeepScanOrder`. rank's tie test, the peer groups
  and the RANGE framer's key column read the same values. Before, each
  of them evaluated the ORDER BY again.
- **One environment:** `winExec.env` is one copy of the statement's env
  whose row moves along. Every per-row evaluation copied it before, and
  the copy escaped (144 B each). In a sliding frame that was one
  allocation per row of every frame: the 4.29M of `SlidingSum`.
  `execSelectWindow`'s projection likewise keeps one env. The window
  value slots are one flat array (`newWinVals`), and each base row is
  copied with room for the appended outputs. Those three took a further
  3 allocations a row, which is `RowNumber100k`'s 50%.
- **Aggregate frames (`window_agg.go`), four strategies:**
  - **anchored:** unchanged; one accumulator that only grows.
  - **moving** (`mover`): count, integer and numeric sum/avg, money,
    bool_and/or/every and integer bit_xor. Each step retracts the rows
    that left the head, then adds the rows that entered the tail
    (Postgres's order).
  - **deque** (min/max): a monotonic deque.
  - **recompute:** everything else.
  - EXCLUDE with an invertible aggregate slides to the bounds,
    retracts the hole, reads the value and adds the hole back
    (`hollow`).
- **When a retraction declines:** `mover.pull` declines whenever a
  retraction would not leave exactly the fresh state. The frame is then
  rebuilt from scratch, which is the recompute strategy's own step.
  The cases:
  - an int64 total that would overflow
  - a numeric NaN or infinity
  - the last numeric at the total's scale (Postgres's
    do_numeric_discard declines there too)
  - floats, intervals and bit strings
- **Floats keep the per-frame recompute,** as in Postgres (a float sum
  has no inverse transition). They gain only from memoized inputs and
  the shared env: −82%.
- **Memoized inputs:** each position's FILTER verdict and argument
  value are evaluated the first time a frame needs it, in the order
  the recompute would reach it, so errors surface at the same row. A
  call whose argument or FILTER calls a volatile function (pg_proc
  `provolatile = 'v'`, found through subqueries too) is neither
  memoized nor moved. It evaluates per frame row as before, as
  Postgres does.
- **One order-dependence remains, and it is documented in the code.**
  An int or money total whose fresh running sum leaves int64 part-way,
  though the frame's total fits, errors when recomputed but not when
  moved. Postgres's moving mode (cash_pl/cash_mi) has the same property.
- **Tests (`np43_window_test.go`):**
  - `TestNP43StrategiesMatchRecompute`: 1,500 random window aggregates.
    It covers 38 aggregate forms with and without FILTER, ROWS / RANGE /
    GROUPS frames of every bound shape, and every EXCLUDE, over 60 rows
    of NULLs, ties, mixed-scale numerics with NaN and ±Infinity, bigints
    near 2^63, money, floats and month-end timestamps.
  - It compares each query against `windowStrategies = false` (the
    pre-NP-43 computation). 1,160 run, and the rest are refused frame
    shapes, which error the same way on both sides.
  - Counted during development: 4.5k moving partitions with 50k
    retractions (744 declined), 17k hollowed EXCLUDE frames and 1.3k
    deque partitions.
  - The numeric-scale and deque-tie mutants fail it, along with
    `TestNP43MovingValues`, which pins those values.
  - `TestNP43AllocsPerRow` bounds the growth in allocations per row
    from 1k to 2k rows. The other tests cover calendar RANGE moving
    back, volatility and stability.
  - `TestNP19CancelInMemoryLoops`'s sliding case now sums a float. The
    int sum it used finishes inside the 100 ms deadline since NP-43, so
    it no longer tested cancellation.
- **Corpus `9p_window_frames.sql` (30 queries):** every moving and
  deque aggregate over sliding, shrinking and skipping ROWS frames.
  - RANGE over int, numeric, float, timestamp and date keys, GROUPS
    frames and every EXCLUDE.
  - A divide-by-zero that only an excluded row reaches, which neither
    side evaluates.
  - The 22012 counterpart.
  - ROWS frames over tied keys output only tie-blind columns, since
    each engine orders ties its own way.
- **Wire check (bytdbd vs PG17, 19 checks, all equal):** 15
  simple-protocol queries compared as raw text bytes and 4
  extended-protocol queries with `$n` parameters (frame offsets
  included), over a 20k-row table, 8.85 MB in all.
  - Sliding, partitioned, shrinking and RANGE/GROUPS frames.
  - Every EXCLUDE mode, ranking and value functions, grouped windows,
    and timestamp RANGE offsets by days and hours.
- **Found on the way, both older than NP-43:**
  - A first wire run with `'1 mon' PRECEDING` differed on one row:
    Postgres's frame head never moves back, and bytdb takes the exact
    edge (N-125, decision needed).
  - The corpus could not include `max(ts)`: an aggregate over a
    timestamp is described and rendered as timestamptz (N-124).
- **No new API.**

**NP-44** (measured 2026-12-14 against `24dd014`; same method as NP-38
to NP-43: `git archive` base tree, prebuilt binaries, base/head
alternating in two rounds of `-count=3`). The new `bench_np44_test.go`
was copied into the base tree so that both sides run it. The sql and
pgwire suites ran; root has no changed path (only the new
`Txn.CountUpTo`). The following passed on the final code:
- the tests (root, sql, stdlib, tuple, replicate, pgwire), `-race` on
  sql, vet and staticcheck
- the PG17 difftest: 54 files, with the new `9q_planner_pushdown.sql`
  (mutation-checked: dropping the IS NULL stop case fails its IS NULL
  lines)
- a 51-check bytdbd-vs-PG17 wire check over 20k-row tables (below)

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLCastPointSelect` (`id = 5::int4`) | 11.86 ms → 1.92 µs (−99.98%) | 199.8k → 62 | 1.53 MiB → 4.3 KiB |
| sql `DLHashJoinBuildLeft` (10k JOIN 100k, unindexed) | 19.52 → 15.92 ms (−18.4%) | 357.4k → 227.4k (−36.4%) | 30.8 → 16.9 MiB (−45.1%) |
| sql `DLCorrSubHashJoin` (200 outer rows, 10k build) | 335.2 → 2.10 ms (−99.4%) | 11.98M → 68.4k (−99.4%) | 543.5 → 3.17 MiB |
| sql `DLIsNullIndex` (`c IS NULL AND k >= 50000`, index (c, k)) | 12.85 ms → 168 µs (−98.7%) | 147.1k → 1.1k | 2.27 MiB → 27 KiB |
| sql `DLTightBounds` (`k > 10 AND k > 99000`) | 25.97 ms → 391 µs (−98.5%) | 199.9k → 2.1k | 3.82 MiB → 46 KiB |
| sql `DLByteaPointSelect` (bytea primary key) | 845 → 2.02 µs (−99.8%) | 29.8k → 60 | 392 → 4.2 KiB |
| sql `DLHashJoinNumericKey` (numeric = indexed int, 1k × 1k) | 156.1 ms → 551 µs (−99.6%) | 749.1k → 5.9k | 5.9 MiB → 429 KiB |
| sql `DLHashJoinSkippedKey` (int key + uuid = bytea, 1k × 1k) | 202.3 ms → 644 µs (−99.7%) | 3.98M → 10.6k | 53.6 MiB → 522 KiB |
| sql, the 32 existing benchmarks | ~ (−1.3% … +1.7%) | same | +16 B a statement |
| pgwire (all four) | ~ | same | point reads +0.6% (+48 B in the first run) |

- **The plan's mechanism holds, with two parts narrowed after measuring
  (below).** Each part, as built:
- **Casts (`foldCastPred`):** every type `litFits` admits folds when the
  cast's type is the column's: int widths, text and varchar, numeric and
  numeric(p,s), float8 and float4, bool, bytea, citext, money, interval,
  bit and varbit, as well as D-37's timestamp, date and uuid. The fold
  cannot change an answer (the Cond's ExCmp and the Pred both decide
  through checkPred, with the very value the cast evaluates to), and
  typing runs per execution, so `$1::int4` folds after binding as well.
  `TestNP44FoldCastsMatchCond` compares 300+ queries folded and as Conds
  (`foldAllCasts=false`).
- **bytea keys:** `litFits` admits `[]byte` for a bytea column (keys sort
  as bytes.Compare, as compareVals and byteacmp do). Point gets, ranges,
  ordered walks and index nested-loop joins on bytea keys follow.
- **IS NULL:** an equality on NULL for a nullable non-key column, stopped
  by `stopped`'s new nil-value case. **Narrowed:** it scores 3 (a value
  equality 4) and nothing on its own. With 100k rows 99% NULL, an index
  scan over the NULL group was 4.6× slower than the full scan (22 vs
  4.7 ms, 99k vs 1.1k allocations), and without statistics bytdb cannot
  tell a soft delete's `deleted_at IS NULL` from a queue's selective
  `processed_at IS NULL`. Beside a value equality or a range on the same
  index it only narrows a region the path reads anyway. The −1 also
  keeps `user_id = 5 AND deleted_at IS NULL` on the user_id index
  whichever index was created first. The per-row index cost is N-128.
- **Bounds:** `tighterBound` keeps the largest lower and smallest upper
  bound (strict wins a tie), LIKE prefix bounds included.
- **Hash joins:** numeric joins the float line in `hashCompatible`
  (equal values round to one float64: Decimal.Float64 rounds correctly,
  and compareVals compares numeric with float as float). An index blocks
  the hash join only if `srcCanPush` says the outer values could probe it
  (a numeric can't probe an int key). An incompatible equality is left
  out of the key and checked by ON/WHERE (`isHashKey` keeps EXPLAIN's
  Hash Cond to the real keys). `TestNP44NumericAndSkippedHashKeys`
  compares 216 joins with the nested loop (`hashJoins=false`).
- **Smaller build side:** a two-table inner hash join builds its left
  table when the right holds at least twice its rows and at least 1,024
  (`flipShape`, `buildLeft`, `runFlipped`). Only plans whose consumer
  ignores row order allow it (SELECT, aggregate, window, their EXPLAIN;
  not UPDATE ... FROM, not subqueries), and only with nothing pushed into
  the right table, so its count is its build. Sizes come from the new
  **`Txn.CountUpTo`** (a capped key walk that records no read), galloping
  by ×8 caps: 130 µs for 100k against 10k (0.8% of `DLHashJoin`, flat in
  the run). EXPLAIN counts the same way and draws the scanned table
  first.
- **Kept build tables:** a correlated subquery's hash step whose build
  reads nothing of the outer row (no correlated template, not a FROM
  function) keeps its table in the statement's memo
  (`joinStep.keepHash`, `subMemo.hashes`), as Postgres keeps a hash
  join's table across rescans. **Narrowed:** a statement that writes
  between runs (ON CONFLICT DO UPDATE per conflict, RETURNING per row)
  keeps nothing (`subMemo.writesBetween`). Each run there reads the
  earlier writes (Postgres's would not: N-127), so a kept table, frozen
  at its first run, would change the answer.
- **+16 B a statement:** `subMemo`'s six maps filled the 48-byte size
  class exactly, and the new flag and map move it to 64. Allocation
  counts are unchanged and time is flat (the first run, at +48 B with
  the tables on `fromPlan`, read p=1.000 on point selects). NP-47's lazy
  subMemo maps will save more than this.
- **Tests (`np44_planner_test.go`, `count_upto_test.go`):** besides the
  oracles above:
  - `TestNP44IndexPathsMatchFullScan`: 600 random conjunctions over
    ascending, descending and unique indexes against an unindexed copy.
  - `TestNP44FlipMatchesWrittenOrder` and `TestNP44NoFlip`, plus an
    execution-order check that the run flips as EXPLAIN says.
  - `TestNP44BuildLeft`: 13 size pairs at the decision's edges.
  - `TestNP44KeptHashTables`: 9 subquery shapes, and 103 allocations per
    outer row kept against 19,438 rebuilt.
  - `TestNP44NoKeptTablesAcrossWrites`, `TestNP44IsNullRanksBelowValue`.
  - `TestCountUpTo`, including a serializable commit that `Count`'s read
    makes conflict and `CountUpTo`'s does not.
  - 13 mutants, all caught. Among them: unswapped flip keys, the flipped
    probe skipping ON, kept tables ignoring correlation, the upsert
    opt-out, the IS NULL score and its alone-rule, no stop for IS NULL.
- **Corpus `9q_planner_pushdown.sql` (106 queries):** casts on every
  pushable type, IS NULL beside equalities on ascending, descending and
  unique indexes, stacked bounds, bytea keys and a join on them, numeric
  hash joins, small-first joins and kept-table subqueries.
- **Wire check (bytdbd vs PG17, 51 checks, all equal):** 36
  simple-protocol queries compared as raw text, 9 extended-protocol
  queries with `$n::type` parameters (int4, uuid, bytea, numeric), and 6
  EXPLAIN checks that bytdbd runs the pushed and flipped plans. 871 KB
  compared.
- **Found on the way, all older than NP-44:**
  - `to_hex`, `encode` and `decode` don't exist (N-126). The corpus
    builds its bytea values by casting text.
  - ON CONFLICT DO UPDATE and RETURNING subqueries see the statement's
    own earlier writes (N-127).
  - An index scan costs 4.6× a full scan per row: one row-key string
    and one B-tree get per entry (N-128).
- **API, as built:** `Txn.CountUpTo`. **The next release notes must
  list it.**

**NP-45** (measured 2026-12-15 against `08ce005`, on an **Apple M5**. The
entries above were measured on an M3, so both sides were measured fresh
here. Method as for NP-38 to NP-44, a `git archive` base tree and
prebuilt binaries, except that base and head alternate on every run,
`-count=1` × 6, not by rounds of `-count=3`: see "How it was measured"
below.) The new `bench_np45_test.go` (26 benchmarks) was copied into
the base tree so that both sides run it. The sql and pgwire suites ran;
root has no changed path. The following passed on the final code:
- the tests (root, sql, stdlib, tuple, replicate, pgwire), `-race` on
  sql, vet and staticcheck
- the new oracle tests (`np45_test.go`, below), 36 mutants, 60 s of
  `FuzzNP45Like` (360k inputs, and 30 s more on the final code) and
  60 s of `FuzzNP45JsonbWalk` (1.64M inputs, and 30 s more on the
  final code)

**Not run: the PG17 difftest and the wire check against PG17.** This
machine has no Postgres and no container runtime (N-130). The new
`9r_expr_funcs.sql` passes the corpus format check and each of its
statements runs on bytdb, but it has not been compared. **Run instead,
after the commit: a wire check of base bytdbd (`08ce005`) against head
(`88fe390`).** It covered the corpus in both protocols, 2,000-row
column-driven LIKE joins, memo-heavy correlated and windowed queries,
jsonb over 2,000 documents, and 16 queries with `$n` parameters. All 139
checks were equal in values and column OIDs, as were 8 hand-checked
edges (POSIX offset, DST, regexp N, doubled quotes, ILIKE with `k`). It
found N-131, which is older than NP-45: `doc ? $1` describes `$1` as
jsonb.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLExprArith100k` (`sum(a * 2 + b)` over 100k rows) | 12.72 → 11.06 ms (−13.1%) | same | same |
| sql `DLExprWhere100k` (`where a + 1 > b`) | 12.12 → 10.62 ms (−12.4%) | same | same |
| sql `DLExprCase100k` (`case when a % 2 = 0 then s end`) | 12.99 → 11.35 ms (−12.6%) | same | same |
| sql `DLExprJoinQualified` (`sum(o.amount + c.region)`, index join) | 42.93 → 41.50 ms (−3.3%) | same | same |
| sql `DLAtTimeZone10k` (`America/New_York`) | 128.9 → 1.49 ms (−98.8%) | 179.8k → 39.8k | 83.1 MiB → 550 KiB |
| sql `DLAtTimeZoneOffset10k` (`'+05:30'`) | 174.1 → 1.42 ms (−99.2%) | 209.8k → 39.8k | 396.5 MiB → 550 KiB |
| sql `DLLikePrefix100k` (`'note number 12%'`) | 14.96 → 9.46 ms (−36.7%) | same | same |
| sql `DLLikeContains100k` (`'%ber 12%'`) | 32.46 → 10.34 ms (−68.1%) | same | same |
| sql `DLLikeSuffix100k` (`'%99'`) | 31.44 → 9.53 ms (−69.7%) | same | same |
| sql `DLLikeUnderscore100k` (`'note _umber 12%'`, still a regex) | 17.95 → 13.86 ms (−22.8%) | same | same |
| sql `DLILikeContains100k` (`'%NUMBER 12%'`) | 39.07 → 10.39 ms (−73.4%) | same | same |
| sql `DLRegexMatch100k` (`s ~ 'ber 12'`) | 15.57 → 11.65 ms (−25.2%) | same | same |
| sql `DLRegexpReplace10k` (`regexp_replace(s, '[0-9]+', 'N')`) | 4.85 → 3.64 ms (−24.9%) | 99.8k → 79.8k (−20.0%) | 1.84 → 1.53 MiB |
| sql `DLRegexpSubstrN10k` (`regexp_substr(s, '[0-9]', 1, 2)`) | 6.22 → 3.78 ms (−39.3%) | 128.6k → 79.8k (−37.9%) | 3.85 → 2.06 MiB |
| sql `DLJsonbArrowText100k` (`doc->>'name'`) | 91.0 → 14.1 ms (−84.6%) | 3.10M → 400k | 183.7 → 11.4 MiB |
| sql `DLJsonbArrowChain100k` (`doc->'nested'->>'x'`) | 162.3 → 22.0 ms (−86.4%) | 5.40M → 600k | 331.0 → 13.7 MiB |
| sql `DLJsonbPathText100k` (`doc#>>'{nested,x}'`) | 110.5 → 22.4 ms (−79.7%) | 3.90M → 500k | 196.1 → 12.2 MiB |
| sql `DLJsonbTypeofLarge` (2k docs of 10 KB) | 126.4 → 1.93 ms (−98.5%) | 2.84M → 8.1k | 287.7 → 19.6 MiB |
| sql `DLJsonbContains100k` (`doc @> '{"tags":["b"]}'`) | 166.9 → 29.8 ms (−82.2%) | 5.80M → 200k | 407.9 → 9.2 MiB |
| sql `DLJsonbKeyExists100k` (`doc ? 'nested'`) | 167.0 → 19.8 ms (−88.2%) | 5.80M → 200k | 355.2 → 9.2 MiB |
| sql `DLLength100k` (`sum(length(s))`) | 12.70 → 11.66 ms (−8.1%) | same | same |
| sql `DLToChar10k` (`'YYYY-MM-DD HH24:MI:SS'`) | 8.80 → 2.32 ms (−73.7%) | 89.8k → 49.8k (−44.5%) | 1.53 MiB → 863 KiB |
| sql `DLTranslate100k` (`translate(s, 'aeiou', 'AEIOU')`) | 21.45 → 19.16 ms (−10.7%) | same | same |
| sql `DLCitextReplace10k` (`replace(ci, 'NOTE', 'n')`) | 8.38 → 4.31 ms (−48.6%) | 249.8k → 99.8k (−60.0%) | 16.6 → 3.8 MiB |
| sql `DLCitextSplitPart10k` (`split_part(ci, ' ', 2)`) | 6.02 → 3.53 ms (−41.4%) | 229.8k → 109.8k (−52.2%) | 12.1 → 4.7 MiB |
| sql `DLLexStrings` (lex a 1,000-row INSERT) | 228.8 → 130.0 µs (−43.2%) | 11.0k → 5.0k (−54.5%) | 1.21 → 1.07 MiB |
| sql, the 58 existing benchmarks | none slower; window benchmarks −3.4% … −9.2%, `NumericTPCHQ1` −8.1% (float −12.5%), `DLInSubquery` −6.7% | +1 on a statement that reads a column through an expression (`DLInList10PK`, `DLAnyArrayPK`, `DLUpdateFKParent200`); point selects same | +160 B with that allocation; point selects and catalog reads same |
| pgwire (all four) | ~ | same | same |

The sql suite's geometric mean is −32.3% in time, −26.4% in
allocations and −33.6% in bytes. **How it was measured:** the first
full run alternated base and head by rounds of `-count=3`, and about
ten benchmarks that NP-45 doesn't touch read +1.5% … +3.4%. Re-run with
base and head alternating on every run (`-count=1` × 8), all but the
two regex paths came out flat (see struct keys, below), so the round
order had let thermal drift fall on head. The final full run above
alternates on every run (× 6). The column memo then moved behind a
pointer, and the 17 benchmarks that change could move (point selects,
the catalog, IN lists, FK updates, the expression and window
benchmarks, `NumericTPCHQ1`) and the wire point reads were measured
again the same way. They match the table: the expression benchmarks
−13.1% … −13.7%, point selects back to base's bytes.

- **The plan's mechanism holds, with three parts changed after checking
  (below) and one declined.** Each part, as built:
- **Column references (1), changed:** the plan's `*ExCol → *exOrd`
  rewrite would write the tree the parse cache shares between sessions,
  or need a per-statement copy that every walker of the tree (typing,
  decorrelation, windows, EXPLAIN) understands. Instead each statement's
  scope keeps a memo from column node to row position (`scope.colMemo`,
  at most 32 nodes, searched by pointer), filled the first time a node
  resolves by name. A pointer is only remembered in the scope that
  owns it, so an outer reference in a correlated subquery never is.
  Name resolution was 12% of `DLExprArith100k` (7.5 ns a reference).
  The memo sits behind a pointer with its first 8 entries inline: as a
  slice it took `scope` from 72 to 96 bytes, out of its size class,
  and both full runs showed +32 B on every point select. Behind the
  pointer, a statement that uses the memo makes one allocation of
  160 B, and one that doesn't pays nothing.
- **Zones (2):** `zoneLocation` caches the zones it loads (256, failures
  not cached). A named zone cost about 12 µs a row (its file read and
  parsed), and an offset like `'+05:30'` 41 KB a row, because
  `LoadLocation` searches every zoneinfo source before the offset is
  tried. The root package's own `LoadLocation`, for timestamp text
  ending in a zone name, is N-129.
- **Bounded caches (3's eviction):** `boundedCache` (`boundcache.go`)
  keeps two generations of `sync.Map`: a full current generation
  becomes the previous one, and a hit there is copied forward. It
  replaces patCache's clear-at-1,024, under which one column-driven
  LIKE made every constant pattern in the process recompile. Hits make
  no allocation (the cache is generic over its key, which an `any` key
  would let escape on the promotion path).
- **Found while measuring: struct keys.** The first full run had the two
  regex paths (`_` LIKE, `~`) +1.1–1.8% after interleaving. A cache hit
  cost 42.6 ns with the `patKey` struct as key, and 6.1 ns with a
  string: `sync.Map` hashes a key as an interface, and for a struct the
  runtime's generic typehash walks it field by field. That was about a
  third of a LIKE row, and base paid it too. Every per-row cache is now
  keyed by the text alone, with one cache per flag combination:
  `likeCaches` and `reOpCaches` by case mode, `ciNeedleCache`,
  `jsonbDocCache` and `jsonbPathCache`, and `pgreCache` with 32 flag
  slots under each pattern. That took LIKE prefix from −9.4% to −36.7%,
  `_` LIKE from +1.8% to −22.8%, and `~` from +1.1% to −25.2%. It also
  keeps LIKE matchers and regexes in separate caches: in one cache,
  `compilePattern` on a LIKE key found the `*likeMatcher` and panicked
  (no caller did that, but a test did).
- **LIKE (3):** `likeMatcher` splits the pattern at its unescaped `%`
  and matches the pieces with `strings.Index` and prefix and suffix
  checks; ILIKE and citext compare with ASCII folding. A pattern with
  `_`, invalid UTF-8 or U+FFFD keeps the regex. So does a folded `k` or
  `s` against a non-ASCII subject (the Kelvin sign and long s fold to
  them); `TestNP45FoldOrbits` pins that no other ASCII letter folds
  outside ASCII. citext `replace` and `split_part` compile their
  needle once.
- **regexp (4):** a `pgRegexp` is cached by pattern and flags. Its
  `(?s:.)(P)` form for offset searches compiles on the first such
  search (compare-and-swap). The match loop stops at the occurrence
  asked for (`regexp_instr`, `regexp_substr`, `regexp_replace` with N).
  One behavior change, more permissive: a pattern whose shifted form
  alone exceeds RE2's limits now fails only when an offset search needs
  that form.
- **jsonb (5), changed:** stored jsonb is canonical text (keys sorted
  and unique, compact, no HTML escaping), so `->`, `->>`, `#>`, `#>>`,
  `jsonb_typeof`, `jsonb_array_length`, `@>`, `?`, `?|` and `?&` walk
  it (`jsonb_walk.go`) instead of decoding. Inside a chain each step
  passes a span of the document and only the final result is copied,
  so a small result never pins a large document. The plan's "memoize
  constant right sides in subMemo" became the process-wide caches
  above, since a decoded needle depends only on its text. `<@` and
  non-stored jsonb still decode, and anything the walk finds
  non-canonical goes to the old decoder.
- **Small functions (6):** `length` counts with `RuneCountInString`.
  The old `len([]rune(s))` did not allocate either (the compiler counts
  in place), so `DLLength100k`'s gain is the column memo's. `to_char`
  caches its parsed template (128) and renders into a stack buffer
  without `fmt`. `translate` maps ASCII through a table. The lexer
  returns a literal without a doubled quote as a substring of the
  source. **Declined: stack `[4]any` arguments in `evalEx`.** The
  arguments escape through the `f.eval` function-value call
  (`-gcflags=-m`), so a stack array would move to the heap anyway.
- **Tests (`np45_test.go`):** each new path against the old one, kept
  as the reference:
  - the memo against resolution by name (`colMemoOn=false`): 17 queries
    (joins, USING, correlated at two levels, grouped, windows, CASE, a
    missing column, ON naming a later table) and a writing sequence
    (UPDATE ... FROM, RETURNING, ON CONFLICT, CHECK)
  - the matcher against the LIKE regex: 38 hand cases, 20,000 random
    pairs over an alphabet of wildcards, escapes, `ß`, K, ſ, U+FFFD and
    invalid bytes, and `FuzzNP45Like`
  - the jsonb walk against decoding (`jsonbWalk=false`): 3,000 random
    documents with escaped keys, numbers spelled several ways,
    containment needles derived from each document, `FuzzNP45JsonbWalk`,
    and 8 SQL queries over 300 rows
  - `to_char`, `translate` and the lexer against their old code (kept in
    the test file); limited regexp loops against unlimited ones; the
    zone cache against `loadZone`; the 32 flag slots against fresh
    compiles; and the cache's bound, promotion, aging and races
  - `TestNP45HitsDoNotAllocate`, for every per-row cache
  - 36 mutants: 34 caught. The other two are equivalent: a container
    check in `jsonbEqualText`, and an object check in
    `jsonbElemMatchText`, each already decided by its caller.
- **Corpus `9r_expr_funcs.sql` (50 compared statements, 2 errors):**
  column references through joins and subqueries, LIKE shapes and
  column-driven patterns, citext needles with metacharacters, regexp
  functions with N and a start offset on multibyte text, AT TIME ZONE
  across DST changes and POSIX offsets, jsonb accessors and predicates,
  and `length`, `translate`, `to_char` and quoted literals. Not compared
  with Postgres yet (N-130).
- **API:** none. Two unexported test switches, `colMemoOn` and
  `jsonbWalk`.

**NP-46** (measured 2026-12-15 against `e21f4cb` on the **Apple M3**,
4 performance and 4 efficiency cores. Same method as NP-45: a `git
archive` base tree with the new `bench_np46_test.go` copied in,
prebuilt binaries, base and head alternating on every run, `-count=1` ×
6, the order swapped each round. The full sql and pgwire suites ran;
root has no changed path.) The following passed on the final code:
- the tests (root, sql, stdlib, tuple, replicate, decimal, interval,
  jsonb, citext, pgwire and its commands), `-race` on sql and stdlib,
  vet and staticcheck
- the new oracle tests (`np46_test.go`, below) and 27 mutants (23
  caught, 4 equivalent)
- **the PG17 difftest**, the whole corpus with the new
  `9s_catalog_caches.sql` (two older differences pinned, N-141 and
  N-142)
- **a three-way wire check** of head bytdbd, base bytdbd (`e21f4cb`) and
  PG17: 333 steps and 567 runs over the simple, extended-text and
  extended-binary protocols, two connections per server (one holding a
  block while the other runs DDL). Head equals base on every run, so
  NP-46 changed no answer; 380 runs match PG17 and the other 187 differ
  the same way on base (below). A 16-connection stress of 4,800
  statements per server had no mismatch.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLCatalogColumnsInBlock200` (`information_schema.columns` for one table, in a block, 200 tables) | 149.9 → 23.1 µs (−84.6%) | 5,482 → 68 | 590 → 6.2 KiB |
| sql `DLCatalogAttributesInBlock200` (`pg_attribute` ⋈ `pg_class`, in a block) | 363.8 → 87.8 µs (−75.9%) | 11,062 → 230 | 1,239 → 17.6 KiB |
| sql `DLPgIndexesBuild200` (the row builder: 200 tables, 802 indexes) | 5.42 → 0.225 ms (−95.9%) | 22.9k → 7.4k | 11.0 MiB → 280 KiB |
| sql `DLPgSettings` (in a session with two SETs) | 19.2 → 15.7 µs (−18.4%) | 505 → 436 | 46.0 → 34.4 KiB |
| sql `DLPgProcByName` | 105.0 → 16.7 µs (−84.1%) | 4,990 → 129 | 297 → 8.1 KiB |
| sql `DLPgTypeByOID` | 10.5 → 5.8 µs (−44.8%) | 334 → 129 | 24.5 → 7.9 KiB |
| sql `DLPgDescriptionCount` | 114.9 → 17.9 µs (−84.4%) | 3,610 → 175 | 112 → 9.9 KiB |
| sql `DLInsertChecksDefaults` (prepared, 3 CHECKs, 6 defaults) | 16.6 → 14.2 µs (−14.6%) | 115 → 58 | 18.6 → 15.9 KiB |
| sql `DLUpdateChecks` (prepared, by key) | 24.1 → 21.9 µs (−9.3%) | 138 → 99 | 23.2 → 20.7 KiB |
| sql `DLViewPointSelect` (a view over 10 rows) | 27.4 → 18.1 µs (−34.0%) | 497 → 350 | 34.5 → 21.4 KiB |
| sql `DLParseCacheHitParallel` (8 goroutines, one text) | 83.3 → 2.5 ns (−97.0%) | 0 | 0 |
| sql `DLPointSelectParallel` (unprepared, 8 goroutines) | **796.5 → 913.7 ns (+14.7%)** | same | same |
| sql, the 85 existing benchmarks | flat; point selects −1.6% … −2.2%, `DLCountDistinct100k` +1.5% (p=0.041, ±23% on head) | same | same |
| pgwire (all nine) | flat | same | same |

The sql suite's geometric mean is −14.5% in time and −17.6% in
allocations, all of it from the new benchmarks.

- **The regression (N-144).** `DLPointSelectParallel` is the one
  benchmark slower, and the parse cache is the only NP-46 change on its
  path. Re-run across GOMAXPROCS: flat to 1% faster at 1, 2 and 4,
  +4..6% at 6 and 8 (957 → 997 ns in that run). Mutex and block
  profiles show no Go-level waiting on either build; the waits are in
  runtime-internal locks (allocator, sweep, scheduler:
  `_LostContendedRuntimeLock` 2.27 s on base, 3.80 s on head), and only
  about 2.8 of 8 cores are busy. The old mutex parked some goroutines,
  which kept fewer queued on the runtime's locks. GOGC=400 speeds both
  up and leaves head ~10% behind. A Linux run in docker was too noisy to
  decide either way (spreads of 100% and more; the parse-cache hit fell
  96% there too). The user chose to keep the lock-free cache (N-144):
  the bottleneck is the statement's allocations, which NP-47 cuts.
- **Where head differs from PG17 (187 runs, all the same on base):** the
  schema name in `indexdef` (60 runs; the harness's schema, not a bug);
  `timestamp` columns described as `timestamp with time zone` (a
  documented gotcha) and timestamp defaults shown as raw microseconds in
  `column_default` (N-140, same root as the uuid/bytea/citext defaults);
  the serializable default isolation (documented); lower-case
  `pg_settings` names (N-143); a varchar RETURNING column typed text;
  and N-141, N-142.
- **The plan's mechanism holds, with two parts changed after checking
  (below).** Each part, as built:
- **The block's DB (1):** BEGIN now copies the session's whole DB and
  sets `tx` (`session.go`), instead of naming five fields. The list had
  left out `cat` and `parses`, so every catalog query inside a block
  rebuilt its rows from the whole catalog, and every view read parsed
  its body. A whole copy also carries any field added later;
  `TestNP46BlockDBCarriesSessionState` compares every field.
- **Memo builds read the latest catalog:** with blocks now reaching the
  memo, `sysRows` builds on a copy of the DB with `tx` and `vtabs`
  cleared, so the rows stored under version v come from the catalog the
  version names, as catmemo's protocol assumes. Checked by probing: view
  shapes typed in an old snapshot came out the same, because
  `describeSelect` reads the latest catalog and the typing pass
  tolerates a missing table. So the guard changes nothing visible today
  (its mutants survive, recorded as equivalent); it keeps the protocol
  true by construction.
- **Parse cache (2), changed:** the plan's RWMutex with a clock bit
  would still write one shared word per hit (RLock's reader count), the
  cost NP-40 took out of the descriptor cache. The cache is now NP-45's
  `boundedCache`: two generations of 512 texts, a hit an atomic load and
  a `sync.Map` read. Eviction goes from LRU to generations; a working set
  of up to 512 texts stays, and at most about 1,024 trees are held
  (before: 512).
- **Catalog builds (3):** `pg_indexes` renders each index with the new
  `formatIndexDef` from the descriptor in hand; `indexdef` (by oid) keeps
  its walk and uses the same formatter. `pg_settings` takes a getter with
  the live values computed once (`settingGetter`). Twelve constant
  tables are marked `static` and built once per process (`pg_proc`,
  `pg_operator`, `pg_cast`, `pg_description`, `pg_language`, `pg_type`,
  `pg_namespace`, `pg_am`, `pg_database`, `pg_tablespace`, `pg_roles`,
  `information_schema.schemata`); a static builder gets a nil DB, so one
  that starts reading the DB fails the test that builds each one.
  `pg_amop` and `pg_amproc`, which the plan named, are empty tables now
  (no rows to build).
- **Checks and defaults (4), changed:** the plan said "version-
  invalidated"; the key is the descriptor pointer instead
  (`desccache.go`), since DDL publishes a new `*TableDesc` and the old
  one is never mutated. `cachedChecks` keeps the parsed and typed checks;
  `cachedDefaults` keeps literal defaults coerced and rebuilds `now()`,
  `current_date` and any value of a mutable Go type per statement
  (`shareableDefault`). `columnDefaults` was split into `columnDefault`
  per column for that. ALTER COLUMN TYPE's edited clone and the other
  DDL paths still call `tableChecks` directly. Typed trees had never
  been shared across goroutines before (N-045 declined caching them);
  check trees can be because they have no parameters, and evaluation
  writes nothing into a node (the colMemo is per scope).
- **View bodies (4's second half):** `materializeView`, `staticView` and
  `viewsWriteSequences` parse through the parse cache (`parseView`). A
  view read parsed its text at least twice per statement.
- **Tests (`np46_test.go`):** each part against the old path or an
  independent statement of the same fact:
  - `TestNP46BlockDBCarriesSessionState`: every DB field but `tx` equal
    after BEGIN.
  - `TestNP46CatalogMemoInBlock`, `TestNP46BlockCatalogFollowsLatest`
    (a block opened before another session's ADD COLUMN, CREATE TABLE
    and CREATE VIEW; the block and later autocommit both read the new
    catalog).
  - `TestNP46StaticCatalogs`: each static table built with a nil DB,
    equal to a fresh build, built once and shared across DBs.
  - `TestNP46PgIndexesMatchesIndexdef` (each row against
    `pg_get_indexdef`) and `TestNP46PgSettingsMatchesSettingValue` (bare
    DB, session, read-only block).
  - `TestNP46ChecksDefaultsMatchPerStatement`: 32 statements, with DDL
    that changes checks and defaults between them, on twin databases
    with the cache on and off (`descDerivedOn`).
  - `TestNP46ClockDefaultsPerStatement`, `TestNP46MutableDefaultsNotShared`,
    `TestNP46CachedChecksStayPristine` (8 writers, `-race`),
    `TestNP46HitsDoNotAllocate`.
  - `TestNP46ViewTreesStayPristine` and `TestNP46ViewBodiesParsedOnce`
    (counts parses through the new `parseHook`).
  - `TestNP46ParseCacheOneTreePerText` (concurrent misses return the
    stored winner); `TestParseCacheLRU` now tests the generations.
  - 27 mutants, 23 caught. The 4 survivors are equivalent today:
    clearing `tx`, `vtabs` or both on the memo build, and building a
    static table with an empty DB instead of nil.
- **Corpus `9s_catalog_caches.sql`:** `pg_indexes` and `pg_get_indexdef`
  over unique, descending, multi-column, quoted and constraint indexes;
  catalog tables and `pg_settings` inside read-only and writable
  blocks; the built-in catalogs; CHECKs and literal defaults through
  ALTER SET/DROP DEFAULT, ADD/DROP CONSTRAINT and ADD COLUMN; views read
  repeatedly, nested and in a block.
- **Found on the way, all older than NP-46:** N-140 (uuid, bytea and
  citext literal defaults stored as null; timestamp defaults as raw
  microseconds), N-141, N-142, N-143.
- **API:** none. Two unexported test switches: `descDerivedOn` and
  `parseHook`.

**NP-47** (measured 2026-12-15 against `fe8c437` on the **Apple M3**.
Same method as NP-46: a `git archive` base tree with the new
`bench_np47_test.go` copied in, prebuilt binaries, base and head
alternating on every run, the order swapped each round, × 6, over the
sql, pgwire and root suites; root is included because `txn.go`
changed.) The following passed on the final code:
- the tests (root, sql, stdlib, tuple, replicate, decimal, interval,
  jsonb, citext, pgwire and its commands), `-race` on sql and stdlib,
  vet, staticcheck (v0.8.2), and `FuzzExec` for 60 s (2.87M execs)
- the new oracle tests (`np47_test.go` and root `np47_txn_test.go`,
  below), and 36 mutants (30 caught, 6 equivalent)
- **the PG17 difftest**, the whole corpus (57 files) with the new
  `9t_executor_streaming.sql`
- **a three-way wire check** of head bytdbd, base bytdbd (`fe8c437`) and
  PG17: 120 steps and 209 runs over the simple, extended-text and
  extended-binary protocols (the 9t corpus, then FK DML, parameterized
  LIMIT/OFFSET and point selects through pgx's prepared statements).
  Head equals base on every run but one statement in three modes: `select
  10 / (a - a) from st ... limit 0` fails with 22012 on base and returns
  no rows on head and PG17 (LIMIT 0 no longer evaluates rows). 183 runs
  match PG17; the other 23 differ the same way on base (below). A
  16-connection stress of 4,800 statements per server had no mismatch.

| Benchmark | Time | Allocs/op | B/op |
|---|---:|---:|---:|
| sql `DLPointSelectPrepared` | 2.003 → 1.572 µs (−21.5%) | 64 → 39 | 4.27 → 3.70 KiB |
| sql `DLPointSelect` (unprepared) | 2.030 → 1.590 µs (−21.7%) | 64 → 39 | 4.27 → 3.70 KiB |
| sql `DLPointSelectParallel` (8 goroutines) | 917.8 → 774.5 ns (−15.6%) | 70 → 45 | |
| sql uuid / bytea / cast point selects | −20.0% / −21.9% / −22.8% | 61/60/62 → 36/35/37 | |
| sql `DLInList10PK` / `DLAnyArrayPK` | −4.9% / −4.6% | −11.5% | |
| sql `DLInsertFKPK1k` (1,000 child rows, primary-key parent) | 1.969 → 1.387 ms (−29.6%) | 41.8k → 18.1k | 3.78 → 2.54 MiB |
| sql `DLInsertFKUnique1k` (primary-key and unique parent) | 3.479 → 2.295 ms (−34.0%) | 83.7k → 38.2k | 5.73 → 3.26 MiB |
| sql `DLUpdateFKChild1k` | 3.280 → 2.083 ms (−36.5%) | 81.1k → 34.7k | 4.70 → 2.24 MiB |
| sql `DLDeleteCascade100` (1,250 cascaded rows) | 2.044 → 1.694 ms (−17.1%) | 32.3k → 20.3k | 2.21 → 1.57 MiB |
| sql `DLUpdateParentKeys100` | 778.6 → 428.9 µs (−44.9%) | 20.3k → 7.2k | 1,125 → 382 KiB |
| sql `DLUpdateRange1k` (with a CHECK) | −2.2% | 18.9k → 16.9k | −2.5% |
| sql `DLDistinctLimit` (`DISTINCT status ... LIMIT 3`) | 15.75 ms → 2.15 µs | 400k → 55 | 29.0 MiB → 4.4 KiB |
| sql `DLDistinct100k` / `DLSelectDistinct100k` | −24.9% / −25.5% | 307.8k → 127.6k | 28.0 → 3.8 MiB |
| sql `DLUnionAllLimit` (`UNION ALL ... LIMIT 10`) | 23.67 ms → 3.43 µs | 600k → 73 | 54.8 MiB → 7.4 KiB |
| sql `DLLimitZeroSorted` (`ORDER BY ... LIMIT 0`) | 9.61 ms → 837 ns | 200k → 19 | 1.53 MiB → 2.4 KiB |
| sql `DLGroupTopN` (10 of 10k groups) | 18.78 → 13.80 ms (−26.5%) | −0.1% | −10.0% |
| sql `DLGroupOrderBy` (10k groups sorted) | 18.82 → 15.61 ms (−17.1%) | 267.6k → 257.6k | −4.5% |
| sql `DLTopN1024` | 11.86 → 10.31 ms (−13.1%) | same | same |
| sql `DLTopNUnindexed` | −3.0% | same | same |
| sql catalog, checks, view benchmarks | −1.5% … −8.0% (`DLPgTypeByOID`) | −3% … −25% | |
| sql `DLCatalogColumns200` / `…InBlock200` | **+2.2% / +2.2%** | 63 → 47 / 68 → 52 | −2.4% / −2.9% |
| sql `DLStringAgg100k` / `DLInSubquery` / `WindowRangeFrame/float` | **+0.8% / +0.9% / +0.7%** | same | same |
| sql, the other existing benchmarks | flat to −2% | same | same |
| pgwire `DLWirePointRead` / `…Unix` | −2.8% / −3.1% | 98 → 73 | 8.27 → 7.69 KiB |
| pgwire scans and numeric fetches | flat | same | same |
| root `DLWriteTxnOneInsert`, `DLUpdateNoIndex`, `DLInsertIndexed`, … | −0.8% … −2.7% | 2 fewer each | −0.3% … −2.8% |
| root `DLEngineGetParallel` | **143.5 → 146.1 ns (+1.8%)** | same | same |

The sql suite's geometric mean is −25.6% in time and −29.2% in
allocations.

- **The prepared point select's 64 allocations are now 39**, not the
  plan's 25–35. What went: three subquery-memo maps, the transaction's
  descriptor map (its map and first group), one of the scope's two
  allocations twice (typing and running), the plan's binds map twice
  (`fromPlan`, `plan`), the point get's key and pushed slices, the
  conjunct slices, the step's condition copy, and six of `execSelect`'s
  closure captures. What is left, profiled (37 under `Stmt.Exec`, 2 in
  the benchmark loop):
  - decoding the row: 6, of which 5 are for the three columns the query
    never reads (N-146, which needs a masked `Txn.Get`)
  - binding the parameters into an AST copy: 5
  - the typing pass: 4 (typed trees are not cached per prepared
    statement, by decision, N-045)
  - the statement driver: 4
  - projection and the collected row: 6
  - the executor's state, scopes, plan and join callback: 9
  - the engine's read transaction and key: 3
- **N-144 is closed.** The parallel unprepared point select is now
  774.5 ns, below NP-46's base (796.5 ns, before the lock-free parse
  cache). The allocations the runtime's allocator lock was queuing on
  are what NP-47 cut.
- **The small costs.** A CPU profile diff of `DLCatalogColumns200`
  shows the bytdb-owned change as the per-row `binds.get` (a linear scan
  of one entry) against the old map lookup, roughly even. The rest is
  runtime noise (`madvise`, `kevent`), so the +2.2% is real (p=0.002) but
  its cause is not pinned down. `DLEngineGetParallel` is +1.8% (p=0.009)
  with its bytes and allocations unchanged (303 B, 6), so the `Txn`
  struct's new single-slot fields did not change its size class. Its
  single-threaded twin `DLEngineGet` is flat (p=0.31), so this is not
  pinned down either.
- **Where head differs from PG17 (23 runs, all the same on base):** two
  older bugs, raised as N-147 and N-148.
  - N-147: `LIMIT $1` inside a derived table, a CTE or a UNION chain
    takes a text parameter and refuses the bound value (XX000).
  - N-148: a child with two foreign keys to one parent, NO ACTION
    created before ON DELETE CASCADE. Postgres fires the NO ACTION check
    first and refuses the delete; bytdb cascades first and lets it pass.
  The other differences are rows that drift after that delete.
- **The plan's mechanism holds, with these parts as built:**
- **FK probes (1):** `fkLookup` (`fklookup.go`) is one table and column
  list's probe for a statement. Its equality Preds are allocated once,
  the plan is built on the first probe and refreshed with `plan.rebind`
  (re-planned if a value's kind changes, as `joinStep.rowPlan` does),
  and the env and lent row slot are reused. When the equalities are
  exactly the parent's primary key, the probe is `Txn.Exists`: no row
  fetched or decoded. A unique key that contains the primary key
  (`(id, x)` beside `PRIMARY KEY (id)`) plans a get on `id` but still
  checks `x` on the row; `TestNP47FKLookupMatchesRowExists` pins it.
  The child-side queue, the parent re-checks of UPDATE and upsert
  (`refCheck`, with the referenced ordinals resolved once), and cascades
  (one prepared step per constraint for the whole statement, so a
  300-level self-referencing tree plans once) all go through it.
  `fkRowExists` stays as the tests' one-shot oracle; `fkVerifyRow`,
  `fkVerifyReferenced`, `fkRefTuple` and `fkDeleteMatching` are
  replaced.
- **DELETE's re-check, skipped:** every image a DELETE verifies is a
  row it removed, its referenced key was a primary or unique key, and a
  DELETE writes no row, so the "is the old key still there" probe can
  only answer "gone". UPDATE keeps it, since a rotation (1 → 9, then
  3 → 1) is legal. The plan's "swap" example fails on the primary key
  mid-statement, in Postgres too, so the tests and corpus use rotations.
- **DISTINCT (2):** `execSelectMode` with `selectMode{distinct}` hashes
  each projected output row as the join yields it (the key `dedupRows`
  computes) and keeps only new ones, copying a lent row only then. With
  no ORDER BY it stops at OFFSET+LIMIT distinct rows. Only the plain
  shape streams; aggregate and window DISTINCT collect and dedup as
  before. The row cap now applies to the distinct rows:
  `TestNP47DistinctHoldsDistinctRows`.
- **UNION ALL (2):** a chain whose arms are all UNION ALL, under a
  LIMIT and with no ORDER BY, runs each arm with a LIMIT of the rows
  still missing. Arms past the limit run with LIMIT 0, which now returns
  before the join in any SELECT (types still come out, and name errors
  in a skipped arm still surface). **Changed behavior, as in Postgres:**
  arms past the limit evaluate nothing, so `nextval` in them draws
  nothing (`TestNP47UnionAllStopsDrawing`), and `... limit 0` no longer
  raises a per-row error. One difference from Postgres stays: a literal
  in a skipped arm that would fail conversion (`select a from t union
  all select 'x' limit 1`) used to error and now does not. Postgres
  rejects it at parse time; bytdb converts literals per row, as `select
  'x' where false` already showed.
- **Grouped sort (2):** `sortGroups` evaluates each kept group's sort
  values once into one flat slice and stable-sorts (group, values)
  pairs. Under a LIMIT, a top-N heap of OFFSET+LIMIT groups replaces
  the sort; its arrival tie-break is the stable sort's.
- **Top-N budget (3):** `topN.put` reports growth, and the row budget
  is charged only then. A full heap of 1,024 rows, or an empty one
  under LIMIT 0, used to poll `CheckMemory` for every row.
- **UPDATE (3):** a scan's rows are lent and the matches copied into a
  `rowArena` (chunks doubling from one row to 1,024 values, each copy
  capped at its length); a point get keeps its own row. One key slice
  serves every row's write, the per-row SET-map slice exists only with
  SET expressions, and the CHECK row is rebuilt in one scratch slice.
- **Point select (4):** `newSubMemo` makes no maps (each is made on its
  first write). `Txn` keeps its first descriptor in a slot and makes
  the map for a second table. A one-table scope and `fromPlan` come
  with their table and step in the same allocation (`newScope`,
  `newFromPlan`). `binds` is an inline set of four with a map past
  that (a long OR chain keeps map lookups). A one-column primary-key
  get keeps its key and pushed slices in the plan. `appendConjuncts`
  builds conjunct lists in stack buffers. `rowPlan` reads a
  template-free step's conjuncts in place. `execSelect`'s state lives
  in one `selectRun`, with `project` a method.
- **Tests (`np47_test.go`, root `np47_txn_test.go`):**
  - `TestNP47FKMatchesPerRow`: 4 seeds × 250 random statements (child
    inserts, parent key rotations and shifts, cascades into a NO ACTION
    grandchild, a self-referencing cascade, upserts that move keys,
    citext and numeric keys) on twin databases, `fkPlanOnce` on and off.
    Every outcome must match, including the error's detail, table and
    constraint fields, and so must the final rows.
  - `TestNP47FKLookupMatchesRowExists` (each probe shape against
    `fkRowExists`, and when `Exists` is used),
    `TestNP47FKErrorsNameTheRow`, `TestNP47FKExpectedOutcomes`
    (rotation, a child with two foreign keys, any referenced column),
    `TestNP47CascadeDeepTree`.
  - `TestNP47DistinctMatchesDedup` (400 queries, `streamDistinct` on
    and off), `TestNP47DistinctHoldsDistinctRows`,
    `TestNP47UnionAllMatchesWholeArms` (300 chains, `unionArmLimits` on
    and off; N-145's shapes skipped), `TestNP47UnionAllStopsDrawing`,
    `TestNP47LimitZero`.
  - `TestNP47GroupSortLimit` (the heap against the whole sort, sliced),
    `TestNP47GroupSortExpected` (ties and NULLS FIRST/LAST against an
    order computed in Go, over 60 groups).
  - `TestNP47TopNGrowth`, `TestNP47RowArena`,
    `TestNP47UpdateArenaMatchesHandedRows` (`lendRows` on and off),
    `TestNP47BindsMatchMap`, `TestNP47LongOrChain`,
    `TestNP47ConjunctsMatchRecursive`, `TestNP47SubMemoLazy`,
    `TestNP47PointSelectAllocs` (at most 42), and
    `TestNP47TxnDescriptorSlot`.
  - 36 mutants, 30 caught. The 6 survivors are equivalent: the
    `Exists` guard's redundant `pushed` check, the re-plan on a changed
    value kind (typed columns cannot change kind), keeping a cascaded
    row whose delete reported nothing (cannot happen), never skipping
    DELETE's re-check, probing a key tuple with a NULL (matches
    nothing), and dropping an arm's own OFFSET (the parser always wraps
    such an arm).
- **Corpus `9t_executor_streaming.sql`:** DISTINCT with ORDER BY,
  OFFSET and LIMIT (unordered limits compared by count), UNION ALL
  chains with arm limits and offsets, LIMIT 0 forms that would fail per
  row, grouped top-N with ties broken by the full key, top-N, FK inserts,
  updates and deletes over every probe shape (refused ones as `@error
  23503`), a rotation and a swap (`@error 23505`), and many-row UPDATEs
  with a CHECK and RETURNING.
- **Found on the way, all older than NP-47:** N-145 (a set operation
  nested in a UNION chain sometimes can't find its derived arm), N-146
  (a point get decodes every column), N-147, N-148.
- **API:** none public. Three unexported test switches: `fkPlanOnce`,
  `streamDistinct` and `unionArmLimits`.

**NP-48, NP-49, NP-50** (measured 2026-12-16 against `18b8b33` on an
**Apple M1 Pro**, so the times are not comparable with the M3 rows
above; the deltas are.) Method: a `git archive` base tree with the new
`bench_np48_test.go` copied in, and three prebuilt pgwire test binaries:
base, NP-48 alone, and NP-48+49. They ran in rotating order, three
rounds of `-count 2`. `NP48ConnectRaw` ran on its own, six rounds with
35 s pauses, because back-to-back connects ran out of ephemeral ports;
the first attempt's samples were thrown away. The following passed on
the final code:
- the tests (root, sql, stdlib, replicate, replicate/s3, pgwire and its
  commands), `-race` on root, sql, stdlib, replicate, pgwire and its
  commands, vet, and staticcheck (v0.8.2)
- the fuzz targets, 60 s each: `FuzzNP48AppendFloat` (3.39M execs),
  `FuzzNP48ParseTextArray` (3.48M), `FuzzNP48TextArrayBinary` (1.40M),
  and `FuzzMessageParse` (2.39M) on the new body reader
- mutants, all caught: NP-48 3 of 3, NP-49 3 of 3, the late
  RowDescription change 1 of 1, NP-50 10 of 10
- **the PG17 difftest**, the whole corpus (57 files), against a
  throwaway `postgres:17` (17.11) container
- **a three-way wire check** of head bytdbd, base bytdbd (`18b8b33`) and
  PG17: 26 steps and 66 runs over the simple, extended-text and
  extended-binary protocols, raw Execute-with-maxRows sequences, and
  1,600 streamed scans over 16 concurrent connections (no mismatch).
  Head differs from base in 10 runs, every one a scan that fails
  mid-way. Head now sends the rows before the error, as PG17 does
  (`select id, 100 / a from t` gives 149 rows, then 22012); base sent
  the error alone. Head differs from PG17 in 6 runs, all the same on
  base:
  - `SELECT FROM t` (zero columns) is a syntax error in bytdb (N-150)
  - a suspended portal (`Execute` with maxRows) that fails mid-scan
    sends no rows before the error (N-149)
  - `select 1 / 0` in the extended protocol fails at Execute in bytdb,
    at Bind in Postgres

| Benchmark (pgwire, 2,000 iterations) | NP-48 time | NP-48+49 time | Allocs/op | B/op |
|---|---:|---:|---:|---:|
| `DLWireScan100kText` | ~ | 49.29 → 42.59 ms (−13.6%) | 799.8k → 599.8k | 36.03 → 6.11 MiB (−83%) |
| `DLWireScan100kBinary` | ~ | 31.14 → 25.01 ms (−19.7%) | 799.8k → 599.8k | 36.03 → 6.11 MiB (−83%) |
| `DLWirePointReadUnix` | −11.5% | −16.9% | 78 → 57 | 7.94 → 4.57 KiB |
| `DLWirePointRead` (TCP) | ~ | ~ | 78 → 57 | 7.94 → 4.57 KiB |
| `NP48ExtendedRaw` (one Parse/Bind/Execute/Sync) | −15.0% | ~ (p=0.065) | 70 → 48 | 7.48 → 4.14 KiB |
| `NP48PipelinedRaw` (16 Bind/Execute, one Sync) | −25.5% | −23.4% | 1,059 → 753 | 119.4 → 66.0 KiB |
| `NP48SimpleRaw` | ~ | ~ | 49 → 30 | 4.04 → 2.28 KiB |
| `NP48ScanFloatText` (2,000 rows) | −6.8% | −24.3% | 6,070 → 2,039 | 381 → 19.3 KiB |
| `NP48ScanTextArrayBinary` (2,000 rows) | −41.0% | −50.5% | 30,072 → 4,040 | 1,006 → 81.8 KiB |
| `NP48ConnectRaw` (connect, startup, close) | ~ | ~ | 84 → 74 | **136.6 → 139.4 KiB (+2.0%)** |

The pgwire geomean is −20.1% in time, −45.8% in allocations and −73.4%
in bytes.

| In-package twin | Old | New |
|---|---:|---:|
| root `NP48AppendFloat` (one pass vs two) | 75.6 ns | 55.7 ns (−26%) |
| root `NP48ParseTextArray` (walk vs old) | 307 ns, 10 allocs | 290 ns, 9 allocs |
| sql `NP49Scan2k` (materialized vs streamed) | 418 µs, 11.8k allocs, 469 KiB | 234 µs, 7.8k allocs, 80 KiB |
| CLI `.import` of 100k rows into a new table | 0.37 s | 0.26 s (−30%) |
| CLI `.import` of 100k rows into an existing table | 0.44 s | 0.33 s (−25%) |

- **The scan's 37.8 MB is now 6.1 MiB allocated, not the plan's
  ~64 KB.** The plan's figure is peak heap. What stays is per-row
  garbage: each row's decoded values and the text of its cells. Nothing
  holds the result any more, so the live heap stays at the 64 KiB write
  buffer plus one row. NP-49's time gain is the scan and the socket
  write overlapping. The plan's ~2× was not reached: −14% (text) and
  −20% (binary).
- **The connection costs 2.6 KiB more** while its allocations drop by
  10. The handshake now uses a 4 KiB writer, swapped for the 64 KiB one
  once the client authenticates, so a connection that fails auth never
  allocates the large one. Connect time is unchanged.
- **NP-48 as built:**
  - **Frame bodies (1):** bodies up to 16 KiB are read into the
    connection's buffer (`readBodyInto`), which grows by powers of two
    from 256 B; anything that outlives the frame is copied. Larger
    bodies still go through `bytes.Buffer`. A test sends every
    parameter type in both formats and overwrites the buffer to prove
    nothing keeps pointing into it (`TestNP48BodyNotRetained`).
  - **Deadlines (2):** a read deadline is armed only when the next frame
    is not already wholly buffered: `frameBuffered` peeks at the 5-byte
    header and compares the length with `Buffered()`. The plan's
    `Buffered() > 0` would have let a half-received frame block without
    a deadline (`TestNP48PartialFrameAfterBufferedOne`). The 16-pair
    pipeline arms 9 deadlines for 33 frames.
  - **Accept path (3):** the connection is built before `s.mu` is
    taken; the session is opened after authentication; the
    statement-cancel context is reused until it is cancelled.
  - **Send path (4):** messages are built in one retained send buffer
    (`msgBegin`/`msgEnd`); command tags use `strconv.AppendInt`; `Bind`'s
    temporary slices are reused and cleared. `encodeTextArrayBinary` is
    now `appendTextArrayBinary`, walking the literal with the new
    `bytdb.EachTextArrayElem` (no element strings). `AppendFloat`
    rewrites the `e` form's digits for the positional range instead of
    formatting twice.
- **NP-49 as built:** `sql.RowSink` (`Header`, `Row` callbacks) and
  `Session.ExecStmtStream`. A SELECT streams when the executor would
  not have to sort or collect anything. That excludes WITH, set
  operations, DISTINCT, aggregates, windows, sequence writes and views.
  An ORDER BY that an index satisfies still streams. The rows are lent
  from the join (`runJoinLent`). OFFSET is skipped after evaluation, so
  a skipped row's error still surfaces, as in Postgres. The scan stops
  at LIMIT. The simple protocol and an `Execute` without a row limit
  stream; an `Execute` with maxRows keeps the materialized path
  (suspension). Extended streams check the result's OIDs against what
  Describe announced before the first row (`errResultTypeChanged`).
  **The wire check moved `RowDescription` to go with the first row**
  (or with CommandComplete for an empty result). Sending it with the
  header made `select 1 / 0` answer RowDescription, then error. Base and
  Postgres send the error alone.
  - **Changed behavior, as in Postgres:** an error after rows were sent
    reaches the client after them. Streamed rows are not charged to
    `MaxResultRows`, since they are never held; a sort, group or
    materialized result still is. A statement that has sent rows is not
    retried on a serialization conflict.
- **NP-50 as built:**
  - **S3 (1):** `MaxIdleConnsPerHost: 16`. `readBody` reads a body of
    declared length (up to 64 MiB) into one exact buffer; a short body
    is `io.ErrUnexpectedEOF`, which Get retries.
  - **Replication (2):** `trimFullPrefix` before each merge scan; a
    20,000-list random test checks that the run found is the same.
  - **stdlib (3):** a per-path lock (`lockPath`, dropped when unused)
    serializes one path's opens and closes; `enginesMu` covers only the
    maps and counts. `isScript` looks for `;` before `SplitScript`;
    `rows.Next` clears the slot it has handed out.
  - **CLI (4):**
    - **`.import` reading:** an existing table reads 2 sample rows, not
      10,001, and a new table's sample stops at 16 MiB.
    - **`.import` batching:** 128 records per INSERT (fewer past 65,535
      parameters). Each batch runs under the savepoint
      `bytdb_import_batch`. A failed batch rolls back to it and replays
      one record at a time, so the error names the failing record's
      line, and the import still fails as a whole. A user's savepoint of
      the same name is untouched.
    - **Exports:** six exporters write through a 64 KiB `bufio.Writer`.
      The box modes still lay out the whole result.
    - **`.schema`/`.dump`:** `orderViews` compiles one matcher per view.
- **Tests:**
  - **NP-48:** root `np48_test.go` (old-code oracles for `AppendFloat`
    and `ParseTextArray`, 200k / 100k random cases), pgwire
    `np48_test.go`, `bench_np48_test.go`
  - **NP-49:** sql `np49_test.go` (every streamable shape against the
    materialized twin, blocks, errors, LIMIT stop, no retry, nested
    selects never stream), pgwire `np49_test.go` (message sequences,
    the shape check, and the streamed bytes equal to the materialized
    ones for every type, in text and binary)
  - **NP-50:** `np50_test.go` in stdlib, replicate, replicate/s3 and the
    CLI. The CLI's checks batched imports against one record per
    statement, a bad record's line, a user's block and savepoint, batch
    sizing, view order, and streamed exports.
- **API, for the release notes:**
  - `bytdb.EachTextArrayElem` and `bytdb.TextArrayElem` (an
    allocation-free walk of an array literal)
  - `sql.RowSink` and `Session.ExecStmtStream`
  - behavior: streamed SELECTs over the wire are not charged to
    `MaxResultRows`, and rows can precede an error
- **Found on the way, both older than NP-48:** N-149 and N-150.

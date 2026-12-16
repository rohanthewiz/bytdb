# Session: neon-relia-perf Phase 7, NP-48..50: wire frames, streaming SELECTs, S3/stdlib/CLI

- **Session ID:** `bba935ff-49a6-4b82-ae14-98e57ba72af7`
- **Date:** 2026-12-16
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 7: NP-48, NP-49, NP-50; results in
  Phase 8's "Measured"). This was the plan's last phase; N-112 is closed.
- **Base:** `18b8b33` (NP-47)
- **Machine:** Apple M1 Pro. This machine has no `bytdb-pg17` container; a throwaway
  `postgres:17` (17.11) container ran on 127.0.0.1:55434 and was stopped afterwards.
  The `app-pg` container on :55433 belongs to another app (PG 16.9) and was not
  touched.
- **Commits:** one, by `/sess-wrap`: the three items, their tests and benchmarks, the docs,
  the plan, the next-list and this doc together.

## Summary

The user asked to "continue with phase 7 of the plan", then "pls resume" after a context
break, then "when completely done, do a /sess-wrap".

- **NP-48 (pgwire per-frame costs):**
  - frame bodies up to 16 KiB are read into a per-connection buffer
  - no read deadline is armed when the next frame is already wholly buffered (checked
    against the frame's length, not just `Buffered() > 0`)
  - messages are built in one retained send buffer, and Bind's temporaries are reused
  - the connection is built outside `s.mu`, the session opens after auth, and the
    cancel context is reused
  - text[] binary encoding walks the literal, and `AppendFloat` formats once
- **NP-49 (streaming wire results):**
  - a SELECT the executor need not sort or collect streams row by row through
    `sql.RowSink` / `Session.ExecStmtStream`; the 100k-row scan allocates 6.1 MiB
    instead of 36 MiB and runs 14–20% faster
  - `RowDescription` goes out with the first row, so an error before any row still
    answers alone. The wire check against PG17 led to this.
- **NP-50:**
  - **S3:** `MaxIdleConnsPerHost: 16` and exact-size Get bodies
  - **Replication:** the leading full chunks are trimmed before each merge scan
  - **stdlib:** opens and closes run under per-path locks; `isScript` checks for `;`
    before `SplitScript`; rows are dropped once handed out
  - **CLI `.import`:** 2 sample rows for an existing table (16 MiB cap otherwise), and
    128-record INSERT batches under a savepoint, replayed singly on failure so the
    error still names the line
  - **CLI output:** streamed exporters, and `orderViews` compiles each matcher once

## Changes

### pgwire (`proto.go`, `conn.go`, `pgwire.go`, `values.go`)
- `readBodyInto(r, limit, &c.readBuf)`: bodies ≤ `readBodyPrealloc` use `io.ReadFull`
  into a scratch buffer that grows by powers of two from 256 B. A buffer over
  `readBufRetain` (16 KiB) is not kept, and bigger bodies keep the `bytes.Buffer` path.
- `frameBuffered()` peeks at the 5-byte header; the idle and body deadlines are armed
  only when the whole frame is not already buffered.
- `msgBegin`/`msgEnd` over `c.sendBuf` (kept up to 16 KiB). `ready`,
  `sendRowDescription` and `sendCommandCompleteN` build in place, the last with
  `strconv.AppendInt`.
- Bind temporaries via the generic `scratch[T]` (kept up to 256 entries), cleared after
  use.
- Cancellation: `stmtCtx`/`stmtCancel`/`armed`, the context reused until cancelled;
  `releaseCancel` on close.
- Startup: a 4 KiB writer during the handshake, swapped for the 64 KiB one after auth;
  `openSession()` after SCRAM; in `Serve`, the conn is built before `s.mu`.
- `appendTextArrayBinary` replaces `encodeTextArrayBinary`, using
  `bytdb.EachTextArrayElem`.
- Streaming:
  - `wireStream` holds the formats, describe flag, wanted OIDs, columns, types,
    started/silent flags, row count and `pendingDesc`
  - `streamHeader` checks the shape against Describe and owes the description;
    `streamRow` sends the owed `RowDescription` and then the row
  - `execStreamed` runs the statement through the sink; `sendStreamedComplete` sends
    the owed description for an empty result, then the tag
  - `sendDataRow` was split out of `sendDataRows`
  - `simpleQuery` streams, and `execute` streams when `maxRows <= 0`

### Root (`types.go`)
- New `TextArrayElem` (`Raw`, `Null`, `Escaped`; `String`, `AppendTo`, `Len`) and
  `EachTextArrayElem`. `ParseTextArray` is rebuilt on them.
- `AppendFloat`: `eToFixed` rewrites the `e` form's digits for the positional range.

### sql (`stream.go` new, `sql.go`, `session.go`, `exec.go`)
- `RowSink{Header, Row}`, `Session.ExecStmtStream`, `DB.streamable`.
- `runCtxSink` carries the sink. The OCC retry loop stops once a stream has started.
- `dispatch` routes streamable SELECTs to `execSelectMode` with `selectMode.sink`.
- `selectRun.emit` evaluates, skips OFFSET after evaluation, projects, sends and stops
  at LIMIT; the rows are lent by `runJoinLent`.

### replicate (`s3/s3.go`, `merge.go`, `replicator.go`)
- `MaxIdleConnsPerHost: 16`; `readBody` trusts a Content-Length up to 64 MiB
  (`maxGetPrealloc`) and otherwise falls back to `io.ReadAll`.
- `trimFullPrefix()` at the top of the `maybeMerge` loop. The doc comments for `chunks`
  and `mergeableRun` are updated.

### stdlib (`stdlib.go`)
- `pathLocks`/`pathLock`/`lockPath`/`unlockPath`. `acquire` and `release` take the
  path's lock and hold `enginesMu` only for map and refcount work; `bytdb.Open` and
  `Close` run outside it.
- `isScript(query)` checks for `;` before `SplitScript`. `rows.Next` nils the slot it
  read.

### CLI (`pgwire/cmd/bytdb`: `importcsv.go`, `render.go`, `schema.go`)
- `.import` reading: `sampleCap` is 2 for an existing table, and `importSampleBytes` is
  16 MiB.
- `.import` batching:
  - `importBatchRows` (128, a var so the tests can force 1), `importMaxParams`
    (65,535), `importBatch(ncols)`, `importInsertSQL(table, cols, rows)`
  - `pending` records are flushed under `SAVEPOINT bytdb_import_batch`
  - a failed batch runs ROLLBACK TO and RELEASE, then `oneByOne`; the tail goes one by
    one
- Exporters (markdown, list, line, json, html, insert) go through
  `bufio.NewWriterSize(w, exportBufSize)`.
- `orderViews` builds `mentionRE` once per view; `mentions` keeps its signature.

### Docs
- `docs/architecture.md`: a new section on streaming results (the three behavior
  changes, a diagram) and NP-48's buffer reuse.
- Plan: the NP-48..50 "Measured" entry. Next-list: N-112 closed with a Phase 7
  summary; N-149 and N-150 raised.

## Tests, benchmarks
- **Root:**
  - `np48_test.go`: old-code oracles for `AppendFloat` (200k×3 random) and
    `ParseTextArray` (100k random)
  - two fuzz targets, an allocation test, and the twin benchmarks
- **pgwire:**
  - `np48_test.go`:
    - frame body reading, `frameBuffered`, `TestNP48BodyNotRetained` (every parameter
      OID and format, with the buffer scribbled over)
    - bind scratch caps, cancel scope, command tags
    - text[] binary against the old encoder, plus a fuzz target
    - pipelined deadlines (≤ 9 for 33 frames), and a partial frame after a buffered one
  - `np49_test.go`: message sequences (including errors before any row: `EZ`), the shape
    check with the owed description, and streamed bytes equal to materialized ones for
    every type in text and binary
  - `bench_np48_test.go`: raw-socket benchmarks that also build against the base tree
- **sql:** `np49_test.go`
  - every streamable shape against its materialized twin
  - blocks, errors, the LIMIT stop, no retry after streaming, nested selects never
    streaming
  - `BenchmarkNP49Scan2k`
- **NP-50:** `np50_test.go` in stdlib (path locks, concurrency, `isScript`, rows
  dropped), replicate (trim against a random oracle), replicate/s3 (`readBody`, idle
  conns) and the CLI. The CLI's covers:
  - batched against one record per statement, into new and existing tables
  - a bad record's exact line
  - a user's block and a savepoint of the same name
  - batch sizing and SQL, view order, streamed exports
- Mutants: NP-48 3/3, NP-49 3/3, the late RowDescription 1/1, NP-50 10/10, all caught.
- Fuzz, 60 s each: AppendFloat 3.39M, ParseTextArray 3.48M, TextArrayBinary 1.40M,
  MessageParse 2.39M execs.
- Suites: all of root and pgwire; `-race` on root, sql, stdlib, replicate/..., pgwire and
  its commands; vet; staticcheck v0.8.2 (built into the scratchpad, since the installed
  one is too old for go1.26).

## Measurements
Three-way rotation (base `18b8b33`, NP-48 alone, NP-48+49), three rounds of `-count 2`;
`ConnectRaw` ran separately, six rounds with 35 s pauses. See the plan for the table.
- **100k-row scans:** text −13.6%, binary −19.7%; 36.03 → 6.11 MiB and 800k → 600k
  allocations.
- **Point read (Unix socket):** −16.9%, 78 → 57 allocations.
- **Pipelined 16 queries:** −23.4%, 1,059 → 753 allocations.
- **Extended query:** 70 → 48 allocations.
- **2,000-row scans:** float text −24%, text[] binary −51% (30,072 → 4,040
  allocations).
- **Connect:** 84 → 74 allocations, **+2.6 KiB** (the handshake writer), time flat.
- **pgwire geomean:** −20.1% time, −45.8% allocations, −73.4% bytes.
- **`.import` of 100k rows:** new table −30%, existing table −25%.

## Wire check (head vs base vs PG17)
A pgx client (`scratchpad/np48/wire/client`) over the simple, extended-text and
extended-binary protocols, raw Parse/Bind/Execute(maxRows) sequences through a hijacked
pgconn, and 16 connections × 100 streamed scans: 26 steps, 66 runs.
- **Head vs base:** they differ in 10 runs, all scans that fail mid-way, where head now
  matches PG17 (rows, then 22012).
- **Head vs PG17:** they differ in 6 runs, all the same on base:
  - `SELECT FROM t` (N-150)
  - a suspended portal failing mid-scan (N-149)
  - extended `select 1 / 0`, which fails at Execute here and at Bind in Postgres
- **The first pass caught one difference that head added:** simple-protocol
  `select 1 / 0` sent RowDescription before the error. The fix is the lazy description.
- **Schema notes for future checks:** bytdb's `int` is 8 bytes (OID 20) and `timestamp`
  comes back as timestamptz (1184), so the check's schema uses `bigint`/`timestamptz`
  and PG runs with `timezone=UTC`.

## Found on the way
- **N-149:** a suspended portal materializes, so a mid-scan error sends no rows.
- **N-150:** `SELECT FROM t` is a syntax error.

## Decisions
- **Lazy RowDescription:** the extra message before an error was harmless to pgx, but
  making it lazy keeps "fails before any row" identical to base and to Postgres's
  planner errors.
- **Execute with maxRows** stays materialized; streaming it needs an open cursor (N-149).
- **`.import` batch failures:** a failed batch is found by savepoint rollback and a
  single-record replay, not by parsing the error, so the line numbers stay exact
  whatever the error.
- **Deadline check:** based on whether the whole frame is buffered, not on
  `Buffered() > 0`, so a half-received frame can't block without a deadline.
- **Box render modes** still build their output whole, because their widths need every
  row.

## Gotchas learned
- `NP48ConnectRaw` run back to back exhausts ephemeral ports ("can't assign requested
  address"), and its FAIL lines corrupt benchstat input. Run it alone, with pauses.
- `CREATE TABLE IF NOT EXISTS` from concurrent sessions races on the catalog, so don't
  use it in stress tests.
- This M1 Pro had neither benchstat nor a go1.26-capable staticcheck; both were built
  into the scratchpad with `GOWORK=off go install`.
- Docker Desktop was not running; it was started for the PG17 container and quit
  afterwards.

## Commands
- **A/B:** `scratchpad/np48/ab3b.sh`, then
  `benchstat base=base.main.txt np48=np48.main.txt np49=np49.main.txt`.
- **difftest:** `cd sql/difftest && BYTDB_DIFF_PG_URL='postgres://postgres:<pw>@127.0.0.1:55434/postgres?sslmode=disable' go test -count=1 -run TestCorpus .`
- **PG17:** `docker run -d --rm --name bytdb-pg17-np48 -e POSTGRES_PASSWORD=<pw> -p 127.0.0.1:55434:5432 postgres:17`

## Next

Closed: N-112. Declined: None. Raised: N-149, N-150.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.

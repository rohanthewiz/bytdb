# Session: neon-relia-perf Phase 4: wire, driver, replication & CLI hardening

- **Session ID:** 74ba4d46-e5d0-4484-8653-3321ec6a5cbc
- **Date:** 2026-12-13
- **Plan:** `ai_docs/plans/neon-relia-perf.md` (Phase 4: NP-30 … NP-36)
- **Base:** `650e6e3` (Phase 3, NP-20..29)

## Summary

The session opened with `/sess-gist` of the Phase 3 doc, then implemented
Phase 4. Each SQL-visible defect was reproduced with a temporary probe
before it was fixed. The NP-36 behaviors, and their messages and
SQLSTATEs, were checked against Postgres 17 (docker `bytdb-pg17`). Every
item is pinned by regression tests. Spot checks confirmed that the
dead-socket rollback test and the restore-resume test fail without their
fixes.

Results:
- `go test ./... ./pgwire/...`: green.
- A full `-race` run over both modules: clean.
- `/verify`: a scratch bytdbd on :5439, driven by a pgx client. 18 checks
  passed, including portal suspension driven frame by frame over a
  hijacked pgx connection.
- `/verify` found one defect, now fixed. `E'\0'` reached the client as
  42601, because errorBody treats any error that carries a lexer position
  as a syntax error. `positionedDataError` now keeps 22021 for it.

`../btypedb` is present again, so go.work builds both modules directly.
No GOWORK=off or scratch go.work was needed.

## Changes by item

- **NP-30** (`pgwire/conn.go`, `pgwire.go`, `auth.go`, `errors.go`,
  `proto.go`, `split.go`)
  - Portal suspension (Q1).
    - `portal` gains `ran`, `rows`, `res` and `sent`. A portal runs its
      statement once, on the first Execute.
    - `fetch` pages the stored result and answers PortalSuspended ('s')
      when the limit is reached, even when the limit lands exactly on the
      last row, as Postgres does.
    - The last page's CommandComplete counts that page's rows
      (Postgres's `nprocessed`).
    - A finished portal answers no rows ("SELECT 0") for a row-returning
      statement and 55000 "cannot be run" otherwise. It never re-runs.
    - `ready()` clears portals when the status is idle, so they close at
      transaction end. A duplicate named Bind is 42P03.
  - Shutdown.
    - `sendFatal` turns `inSession` off, so stallWriter's 60s re-arm
      cannot override the 1s cap. The 57P01, 25P03 and 57P05 FATALs all
      use it.
    - `startup()` and `armBodyDeadline` re-check `shuttingDown` after
      arming their deadlines. A body in flight gets
      `shutdownBodyGrace` (1s).
  - Malformed frames: Query, Describe, Execute and Close check `r.bad`.
    `bad … message` and `bad Describe/Close kind` map to 08P01.
  - Revalidation.
    - `bind()` revalidates, and `revalidate` compares the inferred
      parameter OIDs (`sameParamOIDs`).
    - Execute's late check compares wire OIDs (`sameResultOIDs`), not
      only the column count.
  - `sendDataRows` stops at the first failed socket write and fails the
    session's block. `simpleQuery` sets `failed`, so EndImplicit rolls
    the batch back.
  - `parse()` goes through `splitStatements`.
    - The error-position base comes from the part's offset.
    - Several statements give 42601 "cannot insert multiple commands…".
      `isEmptyQuery` was removed (no callers left).
  - Startup and auth.
    - `Server.allocPID`: positive PIDs that never collide with a live
      backend, across the int32 wrap.
    - `fatalize`: startup-parameter errors go out as FATAL.
    - SSLRequest and GSSENCRequest are allowed once each.
    - SCRAM refuses an authzid; `m=` is checked first.
    - A zero-value `Credentials` gets a random mock key and a lazy map
      (`key()`, `set()`).
  - Wording: `portal "x" does not exist` (34000) and `prepared statement
    "x" does not exist` (26000).
- **NP-31** (`pgwire/values.go`)
  - `timestampTo/FromWire` and `dateTo/FromWire` return errors, using
    Postgres's MIN/END bounds plus bytdb's MaxInt64-microsecond ceiling.
    Out of range is "timestamp out of range" or "date out of range"
    (22008).
  - Text int2/int4 parse at their width. ErrRange gives `value "…" is
    out of range for type smallint|integer|bigint` (22003). Float
    overflow, and float4 past MaxFloat32, give `"…" is out of range for
    type double precision|real`.
  - At Bind: json is validated and kept verbatim, jsonb is canonicalized
    (CanonJSONB), and a text[] literal is validated and canonicalized.
  - `decodeTextArrayBinary` checks the element OID before `ndim == 0`,
    requires an empty array to be exactly 12 bytes and ndim ≥ 0, and
    requires `p == len(raw)`.
  - bytea and uuid parameters are copied (`bytes.Clone`) instead of
    aliasing the Bind body.
- **NP-32** (`sql/describe.go`, `explain.go`, `parser.go`)
  - `dmlScopes`: SET and WHERE see the target under its alias plus the
    FROM/USING tables, and RETURNING sees the target alone. Aliased or
    joined UPDATE/DELETE used to fail Describe with "no such table in
    FROM", and with it every wire Parse of them.
  - `noteInsertQueryParams`: INSERT … SELECT's bare `$n` outputs take
    their target column types.
  - EXPLAIN:
    - `writeNode` takes the alias and the FROM/USING items and prints
      "Update on t x".
    - Joins use `prepareFrom` and `fromNode`.
    - `insertNode` shows the query that feeds INSERT … SELECT.
  - `itemEnd` gains `returning`, `on` and `window`. `INSERT … SELECT 1, 2
    RETURNING id` and `… ON CONFLICT` used to be syntax errors, because
    the keyword became a bare alias.
  - `ORDER BY $1` is lowered to an expression leaf at parse: declared,
    bound, and sorted as a constant key.
- **NP-33** (`stdlib/stdlib.go`, `sql/session.go`, `sessinfo.go`,
  `seqfuncs.go`)
  - New `Session.Reset()`. It is DISCARD ALL with a fast path: it checks
    the SET fields, `db.serial`, the new `sessState.sessLocked` flag and
    `seqSession.used()`. `ResetSession` calls it after any ROLLBACK (Q2).
  - `BeginTx` refuses inside an open block ("there is already a
    transaction in progress").
  - `convert()`:
    - ±infinity timestamps and dates arrive as "infinity" / "-infinity"
      (Q3).
    - An int64 under TFloat becomes a float64.
    - An untyped `bytdb.JSONB` becomes its Postgres text.
  - `CheckNamedValue` passes `time.Time` through, as `sql.NullTime`
    already did.
  - `ParseDSN`:
    - A repeated option is refused.
    - The signature is canonical: numbers re-rendered, default booleans
      omitted, and the compaction setting recorded as the option it
      builds. The `TestParseDSN` row for `concurrent_writes=false` was
      updated.
- **NP-34** (`replicate/s3/s3.go`, `replicate/restore.go`,
  `replicator.go`, `merge.go`)
  - S3 client.
    - `retry` with full-jitter backoff (100ms base, 2s cap). Retried:
      408, 429, 5xx, and network failures when ctx is still alive.
    - Config gains `MaxRetries` (default 3) and `PageTimeout` (default
      30s).
    - `listPage` bounds each page and drains the body (`maxDrain` 64
      KiB). `statusErr` drains too, and marks retryable statuses.
    - `CheckRedirect` returns `ErrUseLastResponse`.
    - `canonicalQueryString` sorts by (key, value).
  - Restore.
    - `partialFile` and `resumeChain`: a retry pass of the same
      generation continues from the written offset.
    - Up to `maxRestoreAttempts` (3) passes.
    - A manifest Get failure is a retryable `chunkGetError`. A manifest
      that has size ≤ 0, or names another generation, is skipped but
      counts as seen.
    - Negative chunk offsets are ignored. The temp file is 0600.
  - `listContext`: one listing gets 20× the operation timeout; per-page
    bounds belong to the store.
  - Replicator.
    - `Run` ships at once.
    - The final flush is `ship(ctx, true)`: no prune, no pending
      deletes, no merge.
    - `runMu` guards Start and Close; Start is idempotent and Close is
      safe concurrently.
    - Delete loops stop on a canceled ctx; a canceled pending delete
      costs no attempt.
    - `Status` gains `ConsecutiveErrors` and `LastProgressTime`.
- **NP-35**
  - `pgwire.ListenUnix` unlinks only on ECONNREFUSED. Any other dial
    error is reported, and the socket is left in place.
  - New `Credentials.Len()`.
  - bytdbd:
    - `-compact-growth-pct` is validated before the switch, and
      `-replicate-interval` must be positive.
    - A SIGHUP reload of an auth file listing no users keeps the
      current users.
    - `failing()` returns a reason. It trips on three consecutive
      errors, or on a progress stall (lag > 0 and no progress for
      max(3 intervals, 5 min)).
    - /healthz and /metrics expose `consecutive_errors` and
      `last_progress_time`.
  - bytdb CLI:
    - `scan.go` handles dollar quotes (`dollarQuoteAt`, following the
      lexer's rules), including unterminated ones, and keeps them
      verbatim in history.
    - `.describe` falls back through the bare DB, so a typo no longer
      aborts an open BEGIN.
    - `.backup` expands `~`.
    - `setOutput` and `endOnce` surface Close errors.
    - `.import` refuses two header fields naming one column.
    - Batch SIGINT takes `execMu` (each input unit runs between
      `enter`/`leave` via `unit`), then `close()` (now `closeOnce`),
      then exits 130.
- **NP-36**
  - SQL layer:
    - `validateRowExpr` refuses window functions (42P20) and
      set-returning functions in CHECK and in USING.
    - `parseArrayLiteral` delegates to `bytdb.ParseTextArray`: quoted
      elements keep their spaces, an unclosed quote is refused, and
      `'{}'` is an empty array.
    - E-strings refuse NUL (`invalid byte sequence … 0x00`, 22021).
    - `timezone()` keeps ±infinity and shifts by integer offset with an
      overflow check. `to_char` returns NULL for infinity, and
      YYYY/YY use calendar years for BC.
    - `chr()` gives Postgres's messages and codes, and refuses
      surrogates.
    - `ascii(U+FFFD)` is 65533.
    - `dupAssign` gives `multiple assignments to same column "n"`
      (42601) whichever form came first. The assertion in
      `update_expr_test.go` was updated.
    - ExWindow is typed from the typed copy, with an empty scope when
      there is no FROM.
    - pg_class reads one view snapshot (`viewColumns`).
    - `exRow` is handled in walkExpr and bindExpr.
  - Engine:
    - `Engine.Compact` calls `checkReentrantWrite`.
    - `bumpCounterAllocTo` drops an empty allocator after a failure.
    - `parseSeqDesc` refuses a future FormatVersion. `ListSequences`
      reports bad descriptors and skips them; `Sequences` lists every
      readable one. The CLI's schema and dump use `ListSequences`.
    - `CreateIndexSpec` refuses the name `t_pkey`, and a
      constraint-backed unique index named like a CHECK/FK constraint.
    - `validTypmod` refuses a negative IntervalTypmod.
    - `ParseDate` strips zone names (`splitZoneName`).
    - `lastForcedGC` starts at `-memForceGCInterval`.

## Decisions / deviations from the plan

1. Q1–Q3 were taken at the plan's recommendations: suspension
   implemented, Reset in ResetSession, ±infinity as text.
2. **Declined (NP-36): `sign('NaN'::float8)` stays 0.** Postgres 17
   returns 0, so bytdb already matched it.
3. **Declined (NP-36): octal escapes above 0377 are still accepted.**
   Postgres keeps the low byte (`E'\500'` = `@`), so only the NUL that
   such an escape can produce is refused.
4. Portal behavior changes:
   - A completed portal is no longer re-run on a second Execute.
   - Portals close at transaction end.
   - A suspended portal materializes its whole result on the first
     Execute. This is documented in README and docs/gotchas.md.
5. Index names stay per table, by bytdb's design. Only the same-table PK
   and constraint collisions are refused, not cross-table ones.
6. `ListSequences` already existed in `embed_api.go`. It was improved in
   place rather than a new API being added. `Sequences` keeps its
   signature.
7. The health stall rule uses a 5-minute floor, so one big chunk on a
   slow uplink does not trip it.

## Release-note material (behavior and API)

- **Portals:** they close at transaction end, a duplicate named portal is
  42P03, and a completed portal is not re-run.
- **Error wording:** `prepared statement "x" does not exist`, `portal "x"
  does not exist`, `multiple assignments to same column "n"`.
- **stdlib:**
  - Pooled connections are reset with DISCARD ALL semantics.
  - BeginTx refuses inside an open block.
  - ±infinity scans as text, and `time.Time` arguments bind natively.
  - The DSN refuses repeated options, and its signature is canonical.
- **Replication:**
  - Run ships at start, and the final flush only ships.
  - Restore resumes, and the restored file is 0600.
  - The S3 client retries.
  - New `Status` fields, plus s3 `MaxRetries` and `PageTimeout`.
- **bytdbd:** `-replicate-interval` must be > 0, an empty auth file on
  SIGHUP is refused, and health and metrics fields were added.
- **New API:** `sql.Session.Reset`, `pgwire.Credentials.Len`. bytdbd uses
  the new `replicate.Status` fields, so a GOWORK=off pgwire build waits on
  the next root release (as it already did).

## Tests added

- `pgwire/np_phase4_wire_test.go`: a raw-TCP frame harness for NP-30 and
  NP-35's ListenUnix.
- `pgwire/np_phase4_values_test.go`: NP-31 and the Phase 4 SQLSTATEs.
- `sql/np_phase4_test.go`: NP-32, NP-33's Reset, and NP-36.
- `stdlib/np_phase4_test.go`.
- `replicate/np34_test.go`.
- `replicate/s3/np34_test.go`.
- `pgwire/cmd/bytdbd/np35_test.go`.
- `pgwire/cmd/bytdb/np35_test.go`.
- `np_phase4_test.go` (engine NP-36).
- `pgwire/rowlimit_test.go` now pins suspension (`TestExecuteRowLimitSuspends`).

## Next

Closed: None. Declined: None. Raised: N-115. Deferred: None.
Promoted: None. Moved: None. Updated: N-112.
Full list: `ai_docs/todo/next-list.md`.

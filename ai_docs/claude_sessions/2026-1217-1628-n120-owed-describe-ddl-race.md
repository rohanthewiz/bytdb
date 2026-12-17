# Session: N-120, the Describe-to-Execute DDL race

- **Session ID:** `a60eb968-c0ad-4adf-8402-0bf55ba637e7`
- **Date:** 2026-12-17
- **Base:** `e976889` (batch 5's session doc). Origin had nothing new.
- **Machine:** Apple M1 Pro. No PG17 was needed.
- **Commits:**
  - `3f6aa89`: N-120, an owed Describe 'P' answered by its portal's
    Execute.
  - then this doc, with the next-list update.

The user asked for "next-list item N-120". The item's gap fix
(`9ee26b2`) was already on main. What remained was the residual design
question: re-describe inside Execute while the RowDescription is still
unflushed, or make DDL wait like Postgres's locks. The request was taken
as the go-ahead, and the first option was chosen. The second would queue
DDL behind long transactions and risk deadlocks with the single writer,
for a low-value item.

## Baseline

The NP-40 stress was rebuilt in the scratchpad
(`n120/client/main.go`): 4 pgx readers of `SELECT * FROM hot WHERE id =
$1` against 30 rounds of create / `ADD COLUMN` on hot / rename / drop.
On `e976889`, exec mode failed 10, 11 and 14 of ~12-13k reads, and
describe-exec mode failed 62 of 9.3k. Every failure was 0A000. No row
ever decoded wrong.

pgx's exec mode sends Parse, Bind, Describe 'P', Execute, Sync, with no
param OIDs and no result format codes (`pgconn.ExecParams`, v5.10.0).

## Design: defer the answer, don't rewrite the buffer

The connection writes through a `bufio.Writer`, which cannot rewind, so
"rewrite the unflushed RowDescription" became "don't write it yet".
Neither Postgres nor pgwire flushes before Sync, Flush or a full buffer,
so the answer can wait for the next message:

```
 Describe 'P' ─► owed ─┬─ Execute (same portal) ─► RowDescription(actual shape), rows
                       └─ any other message     ─► describePortal (Describe's answer), then it
```

- `conn.owedDesc` holds the portal. `run()` answers it before
  dispatching any message unless `executesOwed(body)` matches it to that
  portal's Execute (a name comparison, without allocating). It does this
  before the `inErr` check, because the answer can itself be an error.
- An owed Execute skips `revalidate` and runs with `want` nil. The
  stream's header (`streamHeader`), the cursor's header (`payOwedShape`
  as the `OpenCursor` callback) or the materialized result (before the
  notice) sends the actual shape.
- `sendError` pays the fallback first (`payOwedFallback`, the
  statement's description), so an error still follows a RowDescription
  as before. No other hook was added. A fallback sent before a notice
  could be followed by rows of another shape, and nothing would check
  them.
- Per-column result formats (Bind's count) must fit the new column
  count, or the answer is 0A000 after the fallback.
- `describePortal` was factored out of `describe`. A suspended cursor
  portal now describes the cursor's own shape.

### `prepared.told`

Deferral is correct only if the client holds nothing for the statement
yet, which makes the reply equal to "the DDL committed before Parse".
`told` is set by Describe 'S' and by any Describe 'P' answer. Told
statements are not deferred. Postgres never sends a portal description
that differs from the statement's, because its locks hold Bind to Sync.
So a driver that decodes by its cached Describe 'S' keeps getting 0A000
and re-prepares.

Bind also adopts a new result shape for an untold statement. The first
version adopted parameter inference too, and
`TestBindRefusesChangedParamType` caught it. Postgres fixes parameter
types at Parse, and a client may have binary-encoded by them.
`revalidate` now takes `(adoptResult, adoptParams)`: Describe 'S' passes
(true, true), Bind (!told, false), and the rest (false, false).

## Results

| pgx mode | base | now |
|---|---|---|
| exec | 10-14 per ~12k | 0 in ~52k (4 runs, one at 8 readers x 60 rounds) |
| describe-exec | 55-62 | 63 (the window between its two round trips, as Postgres) |
| cache statement | (not run) | 120 = 30 ADD COLUMNs x 4 readers, as Postgres |
| simple | (not run) | 0 |

There were no mismatched rows in any mode. The wire benchmarks
(DLWirePointRead, NP48ExtendedRaw, NP48PipelinedRaw, 6 runs each against
a base worktree) were flat, p >= 0.18. Those benchmarks send no
Describe 'P', so they measure only the per-message nil check.

## Tests

`pgwire/n120_owed_desc_test.go` drives the handlers (`np49Conn`) so the
DDL lands deterministically between Describe and Execute:
- `TestN120OwedDescribeAdoptsDDL` covers the stream, cursor and
  materialized paths, and checks the RowDescription's names and every
  DataRow's width.
- `TestN120OwedErrorKeepsDescription` checks `T E(22012)` and
  `T E(23505)`.
- `TestN120OwedFormatsMustFit` and `TestN120ToldStatementKeepsRefusal`
  cover the refusals that stay.
- `TestN120UntoldBindAdoptsShape` covers Bind adoption.
- `TestN120OwedAnsweredBeforeOtherMessages` runs over a socket: Flush,
  Sync, Close and another portal's Execute each get the answer first.

With the deferral and the Bind adoption switched off, the adoption tests
fail. The full pgwire suite passes, as do a race run of the protocol
tests, gofmt, vet and staticcheck v0.8.2 (CI's pin, run with `go run`;
the installed one is too old for Go 1.26). `docs/gotchas.md`
(schema-change edges) and `docs/architecture.md` (the wire server)
describe the behaviour.

## Housekeeping

- The first stress server was started by a relative path, so `pkill -f
  <abs path>` missed it, and one "after" run hit the old server
  (address in use). It was stopped by its PID. Later servers were
  started by absolute path.
- A HEAD worktree under the scratchpad, used for the base benchmarks,
  needed its `go.work` pointed at the absolute btypedb path. It has been
  removed.
- The scratchpad keeps the stress client and the benchmark outputs.

## Next

Closed: N-120. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.

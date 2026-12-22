# The `database/sql` Driver

The `bytdb/stdlib` package registers bytdb as a `database/sql` driver named
`bytdb`, so the embedded engine can be reached through the interface the Go
ecosystem already speaks: sqlx, ORMs, migration tools, and any code written
against `*sql.DB`.

It is the in-process counterpart to the [wire server](architecture.md). Both
put bytdb behind `database/sql`; this one does it with no server, no socket,
and no wire encoding, at the cost that the database lives in the calling
process. Everything on this page is verified by `stdlib/stdlib_test.go`.

```go
import (
    "database/sql"
    _ "github.com/rohanthewiz/bytdb/stdlib"
)

db, err := sql.Open("bytdb", "app.bytdb?concurrent_writes=true")
```

## The DSN

A filesystem path, optionally followed by engine options —
`app.bytdb`, `file:app.bytdb`, `/var/lib/app.bytdb?sync=never`. A path is a
real file, created on first open; the special path `:memory:` gives a
private database in a temporary file removed when the `*sql.DB` closes
(each `sql.Open(":memory:")` is a database of its own — handy in tests).

| Option | Effect |
|---|---|
| `sync=never` | Leave WAL fsyncs to the OS: much faster writes, at the risk of losing recently acknowledged transactions to a power loss (not a process crash). Omitted, the engine's `SyncAlways` default stands. |
| `concurrent_writes=true` | Optimistic concurrency instead of the single-writer lock — commits may then fail with `bytdb.ErrTxConflict`, and sequences become gap-tolerant. See [Concurrency & Isolation](concurrency.md). |
| `encryption_key_file=<path>` | **Preferred.** Encrypt the WAL at rest with the 32-byte key in the file (raw bytes, 64 hex characters, or base64 — the forms bytdbd's `-encryption-key-file` takes). See [Encryption & Security](security.md). |
| `encryption_key=<64 hex digits>` | The same key inline. A DSN travels through configuration and logs, so prefer the file form; bytdb itself never repeats the value in an error. |
| `memory_ceiling=<auto\|off\|size>` | `Engine.SetMemoryCeiling`, with GOMEMLIMIT's units (`6GiB`). See [Monitoring memory](https://github.com/rohanthewiz/bytdb/blob/main/README.md#monitoring-memory). |
| `max_result_rows=<n>` | `Engine.SetMaxResultRows` (0 = no cap). |
| `max_txn_writes=<n>` | `Engine.SetMaxTxnWrites` (0 = no cap). |
| `auto_compact=false` | Turn background log compaction off. |
| `compact_min_bytes=<n>`, `compact_growth_pct=<n>` | Tune it: compact once the log is at least n bytes and has grown that many percent since the last compaction (defaults 32 MiB, 100). |

An unrecognized option is an error rather than a silent no-op: a typo in a
durability or encryption setting should not be something you discover from
its consequences. `stdlib.ParseDSN` exposes the parse for tooling.

## One engine per file

`bytdb.Open` locks the database file (see
[Gotchas](gotchas.md#operational-notes)), so one path is one engine — a second
open fails with `bytdb.ErrLocked`, from this process or any other. Every `*sql.DB` on a path shares that engine, and every pooled
connection gets its own bytdb Session — one engine, many sessions, the same
shape the wire server serves:

```mermaid
flowchart LR
    subgraph pool ["*sql.DB (connection pool)"]
        c1[conn 1 → Session]
        c2[conn 2 → Session]
        c3[conn n → Session]
    end
    eng["one *bytdb.Engine<br/>(per file, per process)"]
    file[(app.bytdb)]
    c1 --> eng
    c2 --> eng
    c3 --> eng
    eng --> file
```

Opening the same path twice with *different* options is an error rather than
a silent adoption of whichever option set got there first. Paths are compared
after resolving symlinks, so a link and its target share the engine instead
of the second open failing on the file lock.

Two functions bridge to the rest of the Go API:

- **`stdlib.OpenEngine(e)`** wraps an `*bytdb.Engine` the program already
  holds — the file cannot be opened twice, so a DSN would fail. The caller
  keeps ownership: closing the returned `*sql.DB` leaves the engine open.
- **`stdlib.Engine(ctx, db)`** goes the other way, reaching the engine behind
  a `*sql.DB` for work the SQL dialect does not cover — ordered range scans,
  index scans, the tuple encoding.

## Transactions and conflicts

`BeginTx` maps `database/sql`'s isolation levels onto `BEGIN`'s. The four
Postgres levels pass through (`READ UNCOMMITTED` folding into
`READ COMMITTED`, as on Postgres, and `LevelSnapshot` mapping to
`REPEATABLE READ`); the levels `database/sql` defines beyond those are
refused rather than silently downgraded. `TxOptions.ReadOnly` becomes
`BEGIN READ ONLY`, which takes no writer lock.

Under `concurrent_writes=true`, a losing commit returns
`bytdb.ErrTxConflict` — match it with `errors.Is` or the
`stdlib.IsRetryable` shorthand, and re-run the transaction from the top:

```go
for {
    err := transfer(ctx, db, from, to, amount) // BeginTx ... Commit inside
    if stdlib.IsRetryable(err) {
        continue // lost the race; re-read and re-apply
    }
    return err
}
```

Autocommit statements never surface a conflict — bytdb retries those
internally (up to three times) before giving up, exactly as over the wire.
See [Concurrency & Isolation](concurrency.md) for the full contract.

!!! note "No `LastInsertId`"
    bytdb draws identity values through `RETURNING` rather than a
    last-insert-id, so `Result.LastInsertId` returns an error pointing at
    `INSERT ... RETURNING` — use `QueryRow(...).Scan(&id)`.

## Types across the boundary

The date/time and UUID types ride on `int64` and `[]byte` runtime
representations so they sort in the key encoding; the driver decodes them
back on the way out:

| Column type | Scans as |
|---|---|
| `timestamp` / `timestamptz` | `time.Time` (UTC) |
| `date` | `time.Time` at midnight UTC of the day, as pgx and lib/pq give it (scanned into a `string`, database/sql formats it as RFC 3339) |
| `uuid` | its canonical text form |
| `text[]` | the canonical Postgres array literal |
| `jsonb` | the document as Postgres prints it (`{"a": 1, "bb": 2}`), as pgx and lib/pq deliver it |

`time.Time` arguments are accepted on the way in and formatted as UTC
timestamp literals. Beyond what database/sql's converter takes, `[]string`
binds to `text[]` and `[16]byte` (and named 16-byte arrays, the usual uuid
types) to `uuid`. `ColumnTypeDatabaseTypeName` and `ColumnTypeScanType`
report both sides for the ORMs that ask.

## Scripts

`Exec` with several `;`-separated statements runs them as a script — what
goose, golang-migrate and sql-migrate do with a whole `.sql` file. The
statements run as one unit: one implicit transaction, so a failure rolls
back the writes before it, except that DDL (which cannot join a block)
commits what precedes it and runs on its own. `RowsAffected` reports the
last statement. Quoted semicolons, `$$` bodies and comments never split a
statement. A script cannot take arguments; Postgres refuses the same
request with "cannot insert multiple commands into a prepared statement",
and so does bytdb. `Query` still takes one statement.

## What `database/sql` cannot carry

A statement's Notice (bytdb's warning for a redundant `BEGIN`, say) and its
tag override (a `COMMIT` that actually rolled back) have nowhere to go in
`database/sql`'s interfaces and are dropped. Callers who need them should
use the [`sql` package](features.md#the-go-apis) directly, or reach the
engine through `stdlib.Engine`.

## Choosing an entry point

| You have / need | Use |
|---|---|
| Code, ORMs, or tools written against `*sql.DB`, one process | **`stdlib`** (this driver) |
| A Go program that can speak bytdb's own API | [`bytdb/sql`](features.md#the-go-apis) — richer results, Notices, tag overrides |
| Typed relational operations without SQL, ordered scans | The [Engine API](features.md#the-go-apis) |
| Multiple processes or non-Go clients | The [wire server](security.md) (`pgwire`, `cmd/bytdbd`) |

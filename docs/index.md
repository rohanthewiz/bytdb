# bytdb

**bytdb** is an embedded relational database written in pure Go, layered over the
[btypedb](https://github.com/rohanthewiz/btypedb) ordered key-value store the way
CockroachDB layers SQL over Pebble: tables, rows, and secondary indexes are all
encoded into one ordered keyspace, so relational operations become key scans.

It speaks enough of the PostgreSQL wire protocol and system catalog that `psql`,
`pgx`, `database/sql`, and ORM introspection probes (GORM, SQLAlchemy,
ActiveRecord) work against it unmodified — including SCRAM-SHA-256(-PLUS)
authentication over TLS when you want more than trust auth.

```mermaid
flowchart TB
    app["Your Go application"]
    shell["bytdb shell"]
    pgc["psql · pgx · GORM ·<br/>any Postgres client"]

    drv["stdlib<br/>database/sql driver"]
    wire["pgwire server · bytdbd<br/>Postgres protocol 3.0<br/>SCRAM-SHA-256 · TLS"]

    subgraph SQL ["sql — the Postgres dialect"]
        direction LR
        parse["lexer + parser"] --> plan["planner<br/>predicate pushdown<br/>index choice"] --> exec["executor<br/>joins · windows<br/>CTEs · aggregates"]
        syscat["pg_catalog ·<br/>information_schema<br/>(virtual tables)"] -.-> exec
    end

    subgraph ENG ["bytdb engine — the relational layer"]
        direction LR
        rel["catalog · tables<br/>indexes · constraints<br/>sequences · views"] --> txn["transactions<br/>snapshot reads<br/>single writer or OCC"] --> tup["tuple<br/>order-preserving<br/>key encoding"]
    end

    subgraph KV ["btypedb — one ordered key space"]
        direction LR
        cow["copy-on-write B-tree<br/>in memory<br/>O(1) snapshots"] <--> wal[("WAL file<br/>fsync before ack<br/>optional AES-256-GCM")]
    end

    subgraph REPL ["replication — optional"]
        direction LR
        rep["replicate<br/>async log shipping<br/>point-in-time restore"] --> s3[("S3-compatible<br/>object store")]
    end

    app -->|"database/sql"| drv
    app -->|"bsql.New(e)"| SQL
    app -->|"engine API"| ENG
    shell --> SQL
    pgc -->|"TCP · unix socket"| wire
    drv --> SQL
    wire --> SQL
    SQL --> ENG
    ENG --> KV
    KV -.->|"tails the log"| REPL
```

Every path ends in the same place. The `sql` package turns statements into
engine calls; the engine turns tables, rows, and indexes into ranges of **one
ordered key space**; and btypedb keeps that key space in memory behind a single
write-ahead-log file. Go code can enter at any layer — the
[`database/sql` driver](stdlib.md), the `sql` package directly, or the engine
API for ordered scans SQL doesn't express — while Postgres clients come in over
the wire. [Architecture](architecture.md) walks each layer in depth.

## Why it exists

- **Embedded first.** Point reads run in ~3 µs because there is no network, no
  serialization boundary, and no buffer pool — the working set lives in memory
  as copy-on-write B-trees, durably backed by a write-ahead log.
- **One file, real durability.** Every commit is a CRC-framed, atomically-replayed
  WAL record. Crash recovery is a property the test suite proves with SIGKILL
  and simulated power-loss tests, not a hope.
- **Postgres compatibility where it counts.** SQL with joins (hash joins for
  unindexed equijoins), aggregates, window functions with full frame support,
  CTEs, views, foreign keys with `ON DELETE CASCADE`, transactions and
  savepoints, `$1` placeholders, Postgres-matching error wording and SQLSTATEs,
  and enough of `pg_catalog` for `psql \d` and ORM introspection to work.
- **Two write modes.** The default single writer makes every transaction
  serializable for free; `WithConcurrentWrites()` opts into optimistic
  concurrency — parallel writers over COW snapshots, with Postgres's
  SQLSTATE 40001 conflict-and-retry semantics.
- **Operable.** Asynchronous replication to any S3-compatible store with
  point-in-time restore, streaming online backup, and opt-in WAL encryption at
  rest that flows through to replicas and backups automatically.

## Quick start

### Embedded

```go
import (
    "github.com/rohanthewiz/bytdb"
    bsql "github.com/rohanthewiz/bytdb/sql"
)

e, err := bytdb.Open("app.db")
if err != nil { ... }
defer e.Close()

db := bsql.New(e)
db.Exec(`CREATE TABLE users (id SERIAL PRIMARY KEY, name TEXT NOT NULL, age INT)`)
db.Exec(`INSERT INTO users (name, age) VALUES ($1, $2)`, "ada", 36)

res, err := db.Exec(`SELECT name FROM users WHERE age > $1 ORDER BY name`, 30)
for _, row := range res.Rows {
    fmt.Println(row[0])
}
```

### Through `database/sql`

```go
import (
    "database/sql"
    _ "github.com/rohanthewiz/bytdb/stdlib"
)

db, err := sql.Open("bytdb", "app.bytdb?concurrent_writes=true")
```

Same embedded engine, behind the interface sqlx, ORMs, and migration tools
already speak — no server, no socket. See
[The database/sql Driver](stdlib.md).

### As a server

```sh
go run github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd@latest -db app.db -addr 127.0.0.1:5433
psql "postgres://any@127.0.0.1:5433/any?sslmode=disable"
```

## Documentation map

| Page | What it covers |
|---|---|
| [The Book](book/index.md) | A gentle introduction from the first query to a small finished application, in 25 short chapters with examples |
| [Architecture](architecture.md) | The keyspace, tuple encoding, WAL and recovery, transactions and COW snapshots, indexes, foreign keys, the SQL pipeline, compaction, the wire server |
| [Features & Examples](features.md) | The full SQL surface with verified examples, the Go APIs, TTL and KV-level features |
| [Concurrency & Isolation](concurrency.md) | The two write modes: single-writer default vs `WithConcurrentWrites()` OCC — isolation levels, 40001 conflicts, who retries what |
| [The database/sql Driver](stdlib.md) | The embedded `stdlib` driver: DSN options, engine sharing, transactions and conflict retries, type mapping |
| [Replication & Backup](replication.md) | Litestream-style log shipping to S3, generations, point-in-time restore, online backup |
| [Encryption & Security](security.md) | WAL encryption at rest, SCRAM authentication, TLS, operational hardening |
| [Considerations & Gotchas](gotchas.md) | What is deliberately not supported, concurrency model, durability nuances, sizing |
| [Testing](testing.md) | Test strategy, crash/power-loss/fuzz/property tests, current coverage |
| [Benchmarks](benchmarks.md) | Measured latencies vs in-memory PostgreSQL, DuckDB, and Redis, with methodology |

## Project layout

| Module / package | Role |
|---|---|
| `github.com/rohanthewiz/bytdb` | Relational engine: catalog, DDL, DML, indexes, foreign keys, transactions |
| `bytdb/tuple` | Order-preserving tuple encoding for keys |
| `bytdb/sql` | Lexer, parser, planner, executor, sessions, system catalog |
| `bytdb/stdlib` | `database/sql` driver for the embedded engine (driver name `bytdb`) |
| `bytdb/pgwire` | PostgreSQL wire-protocol server (`cmd/bytdbd`) |
| `bytdb/replicate` | Asynchronous replication to S3-compatible object stores |
| `github.com/rohanthewiz/btypedb` | Storage engine: ordered typed KV, WAL (optionally encrypted), snapshots, TTL, compaction |

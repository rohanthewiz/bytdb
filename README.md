# bytdb

**An embedded, Postgres-compatible SQL database in pure Go.**

bytdb gives your Go application a real relational database that lives
*inside* the process — no server to run, no cgo to build, no socket to
cross. Datasets that fit in memory get in-memory speed; a write-ahead
log with power-loss-tested durability (optionally encrypted at rest)
makes them safe; and the whole thing speaks enough Postgres that psql,
pgx, `database/sql`, and GORM connect and just work.

It occupies the SQLite niche — one file, one process, zero ops — but
speaks the Postgres dialect your tools already know.

## How it fits together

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

Every path ends in the same place. The `sql` package turns statements
into engine calls; the engine turns tables, rows, and indexes into
ranges of **one ordered key space**; and btypedb keeps that key space
in memory behind a single write-ahead-log file. Go code can enter at
any layer — the `database/sql` driver, the `sql` package directly, or
the engine API for ordered scans SQL doesn't express — while Postgres
clients come in over the wire. The [Architecture](#architecture)
section below walks the layers bottom up, and
[docs/architecture.md](docs/architecture.md) goes deeper.

## The niche

bytdb is for **a single Go process that owns a memory-sized relational
dataset** and wants Postgres semantics without operating Postgres.

| if you need…                                              | reach for        |
|-----------------------------------------------------------|------------------|
| embedded SQL, Postgres dialect, pure Go, data fits in RAM | **bytdb**        |
| embedded SQL over data larger than RAM                    | SQLite           |
| embedded analytics over big columnar scans                | DuckDB           |
| an embedded ordered KV store, no SQL                      | btypedb, Bolt, Badger |
| many processes or hosts writing one database, failover    | Postgres         |

It fits best when:

- **The app and the database ship as one binary** — services, CLIs,
  desktop and edge deployments, tests that want a real SQL database
  with no container to start.
- **The workload is OLTP-shaped and read-heavy** — point lookups, index
  scans, and joins inside transactions, where skipping the socket and
  the driver round trip is the win (see the benchmarks below).
- **You want a Postgres exit ramp** — the dialect, SQLSTATE codes,
  catalogs, and wire protocol match, so pgx/GORM code written against
  bytdb moves to a Postgres server (or the reverse, for tests) with
  little change.

It is the wrong tool when the working set outgrows RAM (the whole
keyspace is memory-resident; the file is a log, not a page store), when
several processes must open the same file, or when you need synchronous
replicas and automatic failover — replication here is asynchronous,
litestream-style disaster recovery. See [gotchas](docs/gotchas.md) for
the sizing details.

## Key features

- **Embedded and pure Go** — `go get` it, open a file, query. No cgo,
  no external server, no deployment step.
- **Three front doors** — a `database/sql` driver (`"bytdb"`), a direct
  SQL API, and a Postgres wire-protocol server (`pgwire`) that psql,
  pgx, ORMs, and anything Postgres-speaking can connect to, with
  SCRAM-SHA-256(-PLUS) auth over TLS.
- **Real SQL** — joins (index nested loop and hash), window functions
  with full frame support, CTEs, views, subqueries, upsert
  (`ON CONFLICT`), `RETURNING`, foreign keys with `ON DELETE CASCADE`,
  CHECK/UNIQUE/NOT NULL constraints, SERIAL identity columns,
  sequences, transactions with savepoints, and `EXPLAIN`.
- **Postgres-grade types** — `timestamp[tz]`, `date`, `interval`,
  `numeric`, `money`, `citext`, `bit`/`varbit`, `uuid`, `text[]`, and
  `jsonb` with the everyday operator family
  (`->` `->>` `#>` `#>>` `@>` `<@` `?` `?|` `?&` `||` `-`).
- **Introspectable** — a virtual `pg_catalog` and `information_schema`
  answer the queries ORMs and psql actually send: `\dt`, `\d <table>`,
  `\di`, `\du`, `\l`, `\dp`, `\dx`, `\df`, `\dT`, and GORM's probes render for real.
- **Fast where it counts** — read-heavy transactions beat every embedded
  store we benchmarked (numbers below, harness in the repo).
- **Serializable by default, concurrent when you want it** —
  single-writer serializable out of the box; `WithConcurrentWrites`
  opts into parallel optimistic writers with SQLSTATE 40001 conflicts,
  exactly as Postgres clients expect.
- **Durable and recoverable** — fsync-before-ack WAL, optional
  AES-256-GCM encryption at rest, streaming backups, and
  litestream-style asynchronous replication to any S3-compatible
  object store with point-in-time restore.

## Benchmarks

Head-to-head against other embedded (and near-embedded) stores: same
machine, same date (2026-12-18, Apple M3), durability off everywhere —
so this compares transaction machinery, not disks. SQLite and DuckDB
run through `database/sql` with prepared statements, Redis over
localhost TCP with persistence off; medians of 3, 8 parallel writers.

| engine                              | single-row insert | 400 point reads + insert |
|-------------------------------------|-------------------|--------------------------|
| Badger (LSM, SSI txns)              | 2.5µs             | 123µs                    |
| SQLite, mattn/cgo (WAL, sync OFF)   | 4.6µs             | 769µs                    |
| SQLite, modernc pure-Go             | 5.8µs             | 1,473µs                  |
| **bytdb OCC**                       | 7.8µs             | **26µs**                 |
| **bytdb single-writer**             | 11.5µs            | **81µs**                 |
| BoltDB (NoSync)                     | 26.1µs            | 84µs                     |
| Redis (localhost, no persistence)   | 36.8µs            | 144µs                    |
| DuckDB (file, PK index)             | 54.8µs            | 7,558µs                  |

Badger's batched commit pipeline owns cheap inserts; bytdb takes the
top two places on the read-heavy transaction shape. OCC wins it
outright, and even the default single-writer mode now edges out Bolt's
zero-copy mmap reads and Badger's SSI. OCC runs 25–30× ahead of the
fastest SQLite, whose heavy row is the noisiest in the table
(670–835µs per sample across two passes). (SQLite serializes writers
while paying per-statement driver overhead 400 times under the lock;
Redis's heavy row is one MULTI/EXEC pipeline round trip — atomic, but
not an isolated read-then-write transaction; DuckDB's per-point-lookup
cost is the OLAP niche mismatch, not a defect.)

The harness is committed in this repo — `bench/head2head_test.go`
documents each engine's exact mapping, raw output is at
`bench/head2head-results.txt`, and the table above is its verbatim
output. Validate it on your own hardware:

```sh
./bench/head2head.sh          # starts/stops a throwaway Redis for you
# or directly (Redis rows skip cleanly if no server on :63799):
cd bench && go test -run '^$' -bench 'Insert_|Heavy_' -cpu 8 -count 3
```

The bench module resolves bytdb to the checkout you are sitting in, so
you benchmark exactly the code you cloned; competitor libraries are
pinned at their latest releases in `bench/go.mod`.

And bytdb against itself — what opting into concurrent writes buys
(same machine and date, 8 parallel writers, `SyncNever`, median of 3):

| workload (per txn)                        | single-writer | OCC snapshot isolation | OCC serializable |
|-------------------------------------------|---------------|------------------------|------------------|
| single-row identity insert                | 11.5µs        | 7.7µs (**1.5×**)       | —                |
| 400 reads + identity insert (SQL engine)  | 80µs          | 28µs (**2.8×**)        | 36µs (2.2×)      |
| 2000 reads + 5 writes (btypedb storage)   | 430µs         | 107µs (**4.0×**)¹      | —                |
| 20 reads + 5 writes (btypedb storage)     | 16.7µs        | 23.4µs (0.7×)          | —                |

¹ This row writes 5 *random* keys per transaction over a 100k keyspace,
so real conflicts and retries occur and the OCC ratio is
conflict-dependent run to run (all three samples landed 105–107µs
here; conflict-heavier sessions have measured as low as ~2×). The
other rows write fresh keys and are stable within a few percent.

Against the previous run (2026-12-03, same machine), both modes got
faster — read-heavy transactions by 20–25% — and the ratios dip a
little only because single-writer gained the most. The 2026-12-03 code,
re-measured alongside, reproduced its old numbers within 2%, so the
gain is the code's, not the machine's.

Long transactions are where OCC pays: read work that used to sit under
the writer lock overlaps instead. Short transactions bound the win,
and OCC's per-commit overhead can make it *slower* on light workloads,
as the last row shows. Details and the full concurrency contract:
[docs/concurrency.md](docs/concurrency.md).

## Show me the code

### `database/sql` — the interface Go already speaks

```go
import (
    "database/sql"
    "time"

    _ "github.com/rohanthewiz/bytdb/stdlib"
)

db, err := sql.Open("bytdb", "app.bytdb")
defer db.Close()

_, err = db.Exec(`CREATE TABLE users (id serial PRIMARY KEY, name text, joined timestamp)`)
_, err = db.Exec(`INSERT INTO users (name, joined) VALUES ($1, $2)`, "ada", time.Now())

var name string
var joined time.Time
err = db.QueryRow(`SELECT name, joined FROM users WHERE id = $1`, 1).Scan(&name, &joined)
```

sqlx, ORMs, migration tools, and anything written against `*sql.DB`
work unchanged — with no server, no socket, and no wire encoding.

### SQL, straight from Go

```go
import (
    "github.com/rohanthewiz/bytdb"
    bsql "github.com/rohanthewiz/bytdb/sql"
)

e, err := bytdb.Open("app.db")
defer e.Close()
db := bsql.New(e)

_, err = db.Exec(`CREATE TABLE users (id int PRIMARY KEY, name text, age int, city text)`)
_, err = db.Exec(`CREATE INDEX by_city ON users (city)`)
_, err = db.Exec(`INSERT INTO users VALUES (1, 'ada', 36, 'london'), (2, 'grace', 45, 'nyc')`)

res, err := db.Exec(`SELECT name, age FROM users WHERE city = 'london' ORDER BY age DESC LIMIT 10`)
for _, row := range res.Rows {
    fmt.Println(row[0], row[1]) // values typed per res.Types
}

// Parameters and prepared statements
res, err = db.Exec(`SELECT name FROM users WHERE city = $1 AND age > $2`, "london", 30)

st, err := db.Prepare(`INSERT INTO users VALUES ($1, $2, $3, $4)`)
_, err = st.Exec(3, "alan", 41, "london") // re-executable; safe for concurrent use
```

The dialect covers the queries real applications write:

```sql
-- Upsert with RETURNING
INSERT INTO users (id, name, city) VALUES (2, 'grace', 'sf')
ON CONFLICT (id) DO UPDATE SET city = excluded.city
RETURNING id, city;

-- Aggregates over expressions, HAVING, ordinals
SELECT age / 10 AS decade, count(*) AS n, max(age)
FROM users WHERE age > 18
GROUP BY age / 10 HAVING count(*) >= 2
ORDER BY n DESC, decade LIMIT 3;

-- Window functions with frames, composing with GROUP BY
SELECT city, sum(age) AS total,
       rank() OVER (ORDER BY sum(age) DESC) AS rnk
FROM users GROUP BY city;

-- CTEs, joins, jsonb
WITH londoners AS (SELECT * FROM users WHERE city = 'london')
SELECT u.name, o.doc ->> 'status'
FROM londoners u JOIN orders o ON o.user_id = u.id
WHERE o.doc @> '{"paid": true}';
```

### Serve it over the Postgres wire

```go
import (
    "github.com/rohanthewiz/bytdb/pgwire"
    bsql "github.com/rohanthewiz/bytdb/sql"
)

err := pgwire.NewServer(bsql.New(e)).ListenAndServe("127.0.0.1:5433")
```

or as a standalone server:

```sh
go run github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd@latest -db app.db -addr 127.0.0.1:5433
psql "postgres://any@127.0.0.1:5433/any?sslmode=disable"
```

Installing with `@latest` or `@vX.Y.Z` needs a pgwire release newer
than v0.22.0, because those older releases carry a `replace` directive in
their `go.mod`, which the Go toolchain refuses for `@version` installs.
From a checkout, drop the `@latest` and the command works with any version.

psql's `\dt`, `\d <table>`, `\di`, `\du`, `\l`, `\dp`, `\dx`, `\df`, and `\dT` render for real;
pgx works in both simple and extended protocol modes, text and binary
formats, nested transactions included.

### Or just open it in the shell

`bytdb` is an interactive shell in the style of the DuckDB and sqlite3
CLIs. It provides line editing, history, tab completion, Ctrl-C to cancel
a query, and output as duckbox, CSV, JSON, Markdown, INSERT statements,
and more. Dot commands are available, and so are the psql meta-commands
you already know. It also adds `.dump` for a replayable SQL snapshot and
`.import` for loading CSV files.

```sh
go install github.com/rohanthewiz/bytdb/pgwire/cmd/bytdb@latest
bytdb app.db                                      # interactive
bytdb -csv app.db -c "SELECT * FROM users" > users.csv
bytdb app.db .dump > backup.sql && bytdb copy.db < backup.sql
```

See [docs/cli.md](docs/cli.md) for the full reference.

### The engine API — ordered scans SQL doesn't express

```go
e, err := bytdb.Open("app.db")
defer e.Close()

_, err = e.CreateTable("events", []bytdb.Column{
    {Name: "org", Type: bytdb.TString}, {Name: "seq", Type: bytdb.TInt}, {Name: "note", Type: bytdb.TString},
}, "org", "seq") // composite primary key

err = e.Insert("events", "acme", 1, "signup")
err = e.Insert("events", "acme", 10, "upgrade")

row, ok, err := e.Get("events", "acme", 1)

// Ordered range scan: all of acme's events, seq order, via one key range.
for row, err := range e.ScanRange("events", []any{"acme"}, []any{"acmf"}) {
    if err != nil { break }
    fmt.Println(row.Col("seq"), row.Col("note"))
}

// Secondary index: backfilled from existing rows, then maintained by
// every write in the same atomic commit.
_, err = e.CreateIndex("events", "by-note", false, "note")
for row, err := range e.ScanIndex("events", "by-note", []any{"s"}, []any{"t"}) {
    // notes in ["s", "t"), note order
}

// Row update by primary key: named columns, indexes maintained.
updated, err := e.Update("events", []any{"acme", 1}, map[string]any{"note": "signup+trial"})

// Transactions: serializable, atomic, own writes visible inside.
err = e.WriteTxn(func(tx *bytdb.Txn) error {
    if err := tx.Insert("events", "acme", 11, "invite"); err != nil {
        return err
    }
    _, err := tx.Update("events", []any{"acme", 10}, map[string]any{"note": "upgraded"})
    return err // nil commits both; error rolls both back
})
```

Values bind the way Go code holds them: named types (`type OrgID string`),
pointers (nil is NULL), `driver.Valuer`s (`sql.NullString`, uuid
libraries), unsigned and narrow integers, 16-byte arrays for `uuid`,
`[]string` for `text[]`, `time.Time` for `timestamp` and `date`
(`bytdb.NormalizeValue` is the rule, in SQL parameters too). Rows read
back with typed getters, and a few one-shots save a transaction:

```go
n, _ := row.Int("seq")             // ok is false for NULL, a missing column, another type
at, _ := row.Time("created_at")    // timestamp or date column, as UTC
m := row.Map()                     // column name -> value
e.UpdateRow("events", map[string]any{"note": "x"}, "acme", 1) // key last, like Get/Delete
n, err := e.Count("events")        // walks keys, decodes no row
ok, err = e.Exists("events", "acme", 1)
e.Truncate("events", false);  e.NextVal("order_ids");  e.SetVal("order_ids", 100, true)
desc, err := e.LookupTable("events") // ErrNoSuchTable when absent; a closed engine is its own error
```

`Table`, `View`, `Sequence` and the `Tables`/`Views`/`Sequences` lists
return nothing both for an absent object and for a failed read;
`LookupTable`, `LookupView`, `LookupSequence`, `TableNames`, `ListViews`
and `ListSequences` tell the two apart. `DB.ExecScript` (and
`Session.ExecScript`) runs a `;`-separated script — a migration file —
as one unit, the way a multi-statement simple Query does.

### Encrypt it, replicate it

```go
// AES-256-GCM at rest: one option, zero query-time cost.
key := loadKey() // 32 bytes from env / file / your KMS
e, err := bytdb.Open("app.db", bytdb.WithEncryptionKey(key))

// Litestream-style async replication to any S3-compatible store.
store, _ := s3.New(s3.Config{
    Endpoint: "https://us-east-1.linodeobjects.com", Region: "us-east-1",
    Bucket: "db-replicas",
    AccessKey: os.Getenv("S3_ACCESS_KEY"), SecretKey: os.Getenv("S3_SECRET_KEY"),
})
r := replicate.New(e, store, replicate.Options{
    Interval: 5 * time.Second, // the data-loss window
    Prefix:   "sites/stjohns",
})
r.Start()
defer r.Close()

// Disaster recovery, elsewhere:
info, _ := replicate.Restore(ctx, store, "sites/stjohns", "site.db")
```

Encrypted logs flow through to replicas and backups automatically —
what lands in the bucket is ciphertext.

## What's supported

The SQL surface at a glance:

```sql
CREATE TABLE [IF NOT EXISTS] t (id serial PRIMARY KEY, -- or PRIMARY KEY (a, b)
                c type [NOT NULL] [UNIQUE] [DEFAULT lit]
                       [REFERENCES p [(col)] [ON DELETE CASCADE]], ...,
                [UNIQUE (cols)] [[CONSTRAINT name] CHECK (expr)]
                [[CONSTRAINT name] FOREIGN KEY (cols) REFERENCES p [(cols)]])
DROP TABLE [IF EXISTS] t [, ...] [CASCADE]  -- CASCADE drops referencing FKs and views
ALTER TABLE t ADD COLUMN [IF NOT EXISTS] c type | DROP COLUMN c [CASCADE]
ALTER TABLE t ADD [CONSTRAINT name] CHECK (expr) | FOREIGN KEY ...
ALTER TABLE t DROP CONSTRAINT [IF EXISTS] name [CASCADE]
ALTER TABLE t RENAME TO t2 | RENAME [COLUMN] c TO c2
ALTER TABLE t ALTER [COLUMN] c SET DEFAULT expr | DROP DEFAULT
ALTER TABLE t ALTER [COLUMN] c SET NOT NULL | DROP NOT NULL
ALTER TABLE t ALTER [COLUMN] c RESTART [[WITH] n]               -- identity counter
ALTER TABLE t ALTER [COLUMN] c [SET DATA] TYPE type [USING expr]  -- rewrites the table
ALTER TABLE t ALTER [COLUMN] c SET STORAGE mode | SET STATISTICS n -- accepted, no-op
ALTER TABLE t DROP CONSTRAINT t_pkey, ADD PRIMARY KEY (a [, ...])  -- re-keys the table
ALTER TABLE t OWNER TO role         -- accepted, no-op (bytdb has no roles)
CREATE [UNIQUE] INDEX [IF NOT EXISTS] idx ON t (c [ASC|DESC], ...)
DROP INDEX [IF EXISTS] idx [ON t] [CASCADE]
CREATE SEQUENCE [IF NOT EXISTS] s [options] | ALTER SEQUENCE | DROP SEQUENCE
CREATE [OR REPLACE] VIEW v AS SELECT ... | DROP VIEW [IF EXISTS] v [CASCADE]
INSERT INTO t [AS x] [(cols)] VALUES (...), (...) | DEFAULT VALUES
       [ON CONFLICT [(cols)] DO NOTHING | DO UPDATE SET ... [WHERE ...]]
       [RETURNING items]
[WITH name [(cols)] AS (SELECT ...), ...]
SELECT * | items FROM tables [WHERE ...] [GROUP BY ...] [HAVING ...]
       [ORDER BY item [DESC], ...] [LIMIT n] [OFFSET n]
UPDATE t SET c = v, ... [WHERE ...] [RETURNING items]
DELETE FROM t [WHERE ...] [RETURNING items]
TRUNCATE [TABLE] t [, ...] [RESTART IDENTITY | CONTINUE IDENTITY]
VACUUM [FULL] [VERBOSE] [ANALYZE] [t, ...] | VACUUM (options) [t, ...]
SET [SESSION|LOCAL] name {=|TO} value | RESET name | SHOW name | SHOW ALL
EXPLAIN statement
BEGIN | START TRANSACTION ... COMMIT | END | ROLLBACK | ABORT
SAVEPOINT name | RELEASE [SAVEPOINT] name | ROLLBACK TO [SAVEPOINT] name
```

Plus, throughout the expression language: CASE, IN, `BETWEEN`,
`LIKE`/`ILIKE`, regex matches (`~`, `!~`, ...), `::` casts, arithmetic
and `||`, `op ANY(...)`/`op ALL(...)`, correlated scalar subqueries,
EXISTS, `IN (SELECT ...)`, UNION [ALL], derived tables, and window
functions (ranking, value, and aggregate — DISTINCT included — with
explicit ROWS/RANGE/GROUPS frames, RANGE offsets on the sort key, and
frame EXCLUDE).

Types: int, float, exact `numeric`/`decimal(p,s)`, string/text, bool,
bytes, `timestamp`, `timestamptz`, `date`, `interval`, `money`,
`citext`, `bit(n)`/`varbit(n)`, `uuid`, `text[]`, and `jsonb` — the
date/time and UUID types stored so they order chronologically in keys
and indexes, `numeric` with Postgres's rounding, division scales and
`1.0 = 1.00` equality (decimal literals are numeric, so `0.1 + 0.2` is
`0.3`), `interval` with its calendar arithmetic (`'1 mon' = '30 days'`
as values, Jan 31 + 1 mon = Feb 29 on a timestamp), `citext` comparing
and keying without regard to case, `jsonb` in a canonical rendering so
plain `=` is document equality, with numbers compared by value
(`'1.0'::jsonb = '1'::jsonb`, as in Postgres).

The full feature inventory — every constraint, function, and
statement, with its exact semantics — lives in
[docs/features.md](docs/features.md); the milestone-by-milestone
build history is preserved in the session logs under
[ai_docs/claude_sessions](ai_docs/claude_sessions).

## Architecture

bytdb is a relational layer over
[btypedb](https://github.com/rohanthewiz/btypedb), built the way
CockroachDB layers SQL over Pebble: tables, rows, and secondary
indexes are all encoded into **one ordered key space**, so relational
operations become key scans against an ordered store that already
provides atomic batches, O(1) copy-on-write snapshot reads, range
deletes, and power-loss-tested durability.

The layers, bottom up:

- **`tuple`** — an order-preserving binary encoding for composite keys:
  for any two tuples, `bytes.Compare` on their encodings equals
  element-wise semantic comparison. NULL, bool, int64, float64, string,
  and []byte elements; property-tested (random tuples, encode → byte
  order ≡ semantic order).
- **table layer** — a persistent catalog (descriptors stored as rows of
  a system table), `CreateTable`/`DropTable`, `Insert` with type
  coercion and PK uniqueness, `Get`/`Delete` by primary key, and
  `Scan`/`ScanRange` in primary-key order with partial-prefix bounds on
  composite keys.
- **secondary indexes** — `CreateIndex` (with atomic backfill over
  existing rows), `DropIndex`, unique indexes, per-column DESC key
  ordering (byte-inverted encoding), and `ScanIndex` with range
  bounds; every insert and delete maintains all indexes in the same
  atomic commit as the row.
- **row updates and transactions** — `Update` sets columns by name
  (primary-key changes move the row), with every affected index entry
  moved and uniqueness re-checked before anything is written;
  `WriteTxn`/`ReadTxn` run multi-statement work on a serializable
  snapshot of data and catalog, with own-write visibility.
- **schema changes without rewrites** — row values are sparse
  (column ID, value) pairs with NULLs omitted, so `AddColumn` and
  `DropColumn` touch only the descriptor: old rows read added columns
  as NULL, dropped-column data is skipped on decode, and a re-added
  name gets a fresh ID so stale data can never resurface.
- **SQL frontend** — the `sql` package parses, plans, and executes the
  dialect over the engine: a hand-rolled lexer and recursive-descent
  parser (zero new dependencies), a planner that pushes WHERE
  predicates down to point gets and bounded key scans, and an executor
  over engine transactions.
- **Postgres wire protocol** — the `pgwire` module (its own go.mod, so
  the core library keeps zero serving dependencies) serves a database
  to psql, pgx, and `database/sql`: simple and extended query
  protocols, text and binary formats, inferred parameter types, and
  structured errors with SQLSTATE codes and error positions.
- **`database/sql` driver** — the `stdlib` package (stdlib-only, so it
  stays in the core module) registers bytdb as the driver `"bytdb"`,
  reaching an embedded database in process: one engine per file, one
  bytdb Session per pooled connection, isolation levels mapped onto
  `BEGIN`, and the date/time and UUID types decoded back out of their
  integer and byte representations.
- **system catalog** — virtual `pg_catalog` and `information_schema`
  tables synthesized from the engine catalog, so clients and ORMs
  introspect with the queries they already send (GORM's `HasTable`,
  the pg_attribute/pg_type join, `SELECT version()`, and psql's
  backslash commands verbatim), all read-only and flowing through the
  ordinary join and aggregate machinery.

### How it maps onto the key space

Everything lives in a single `btypedb.DB[string, []byte]`:

```
tuple(tableID, 1, pk cols...)             → tuple(colID, val, ...)  table rows (primary index)
tuple(tableID, idxID, indexed..., pk...)  → ()                      secondary index entry
tuple(tableID, idxID, indexed...)         → tuple(pk cols...)       unique index entry
tuple(1, 1, tableName)                    → JSON descriptor         catalog
tuple(0)                                  → next table ID           ID sequence
```

Row values tag every non-NULL, non-key column with its stable column
ID rather than relying on position — the CRDB value-encoding idea that
makes `ALTER TABLE` metadata-only.

A unique index enforces uniqueness by key collision — the primary key
moves into the value. Rows with NULL in an indexed column fall back to
the pk-suffixed form even in a unique index, so NULLs never conflict
(SQL semantics); the two entry forms are distinguished by tuple arity
on decode.

The `tuple` encoding is what makes this work: integers are
sign-flipped big-endian so negatives sort first, floats get the
standard order-preserving bit transform, strings escape embedded zero
bytes with an ordered terminator so `"a" < "a\x00" < "ab"`, and a
tuple that is a prefix of another sorts first. Because a composite
key's encoding is ordered per-column, a partial tuple is a valid scan
bound — `ScanRange(t, []any{"acme"}, []any{"beta"})` is one contiguous
key range.

Type tags are persistent format; they are never renumbered.

What btypedb supplies underneath (the same contract CockroachDB asks
of Pebble): ordered iteration with pivots, atomic multi-key commits
(row + future index writes, all-or-nothing in the WAL), snapshot
isolation via O(1) COW snapshots, savepoints as O(1) COW marks within
a transaction, `DeleteRange` for `DROP TABLE`, and fsync-before-ack
durability with group commit.

## The SQL dialect, in detail

The dialect is deliberately small and Postgres-flavored — `'string'`
literals, `"quoted"` identifiers (unquoted ones fold to lowercase),
`--` and `/* */` comments (block comments nest, as in Postgres), and
Postgres type names as aliases
(`bigint`/`int8` → int, `double precision`/`real` → float, `text`/
`varchar(n)` → string, `boolean` → bool, `bytea` → bytes). Beyond
those, `timestamp[tz]`, `date`, and `uuid` store UTC instants (int64
micros / days) and 16-byte values that order chronologically in keys
and indexes and present natively over the wire; `text[]` is a
one-dimensional string array riding on canonical Postgres
array-literal text (OID 1009 both wire formats, with real
`array_to_string`/`array_length`, `||`, `array_append`/`array_remove`/
`array_position`/`cardinality` and friends, and `= ANY(col)`); and `jsonb`
(`json` is an alias) stores documents in a canonical rendering —
compact, keys sorted, one spelling per document — so plain `=` is
document equality, with the operator family `->` `->>` `#>` `#>>`
`@>` `<@` `?` `?|` `?&` `||` `-` and `::jsonb` casts (OID 3802,
binary format included). A `varchar(n)` limit is enforced on every
write with Postgres's wording (22001). As in
Postgres, a quoted literal is untyped until context types it:
`WHERE id = '2'` against an int column compares as the integer 2 (and
errors if the text doesn't parse as one), which is what quote-happy
clients like pgx's simple protocol produce.

`serial` (also `bigserial`/`smallserial`) is Postgres-style sugar for
an int identity column — `GENERATED BY DEFAULT AS IDENTITY` spelled
out — with a durable counter per column: omitting the column (or
inserting NULL) draws the next value, and an explicit value inserts
as given and bumps the counter past itself, so later draws never
collide (MySQL's semantics, deliberately: it removes Postgres's
duplicate-key-after-restore footgun). `lastval()` and
`currval('t_col_seq')` read back the session's draws, though
`RETURNING id` is the one-round-trip way to learn a generated key.
Column `DEFAULT`s are constant literals — plus exactly the clock
functions: `DEFAULT now()` (all `CURRENT_TIMESTAMP`-family spellings
normalize to it) and `DEFAULT current_date` on timestamp/date
columns, evaluated once per INSERT statement so a multi-row insert
stamps every row with the same instant. Defaults apply when a column
list omits the column, by the `DEFAULT` keyword in VALUES, and by
`DEFAULT VALUES`; general expression defaults stay rejected — a
default is a stored constant or a clock marker, never an expression
tree. `ON CONFLICT` follows
Postgres: the conflict target names the primary key's or a
unique index's columns (`DO NOTHING` may omit it to absorb any
uniqueness collision), and in `DO UPDATE SET` table-qualified names
read the existing row while `excluded.col` reads the proposed one,
with an optional `WHERE` to leave non-matching pairs alone. As an
extension, a bare name there reads the existing row too
(`SET hits = hits + 1`), where Postgres calls it ambiguous.

`FROM` names one table or a left-deep chain of joins — `a [AS] x
[INNER] JOIN b ON x.id = b.a_id`, `LEFT [OUTER] JOIN`, `CROSS JOIN`
(a comma is a cross join), any of whose operands may be a join in
parentheses (`a LEFT JOIN (b JOIN c ON ...) ON ...`) — with qualified
column references and `t.*`. A FROM item may also be a derived table (`(SELECT ...) alias`),
a `WITH` CTE (non-recursive; materialized once, visible everywhere in
the statement), or a persistent view (`CREATE [OR REPLACE] VIEW`
stores the SELECT's text and any statement naming it materializes it
at that moment). Joins run as nested loops, but equality conjuncts
re-bind per outer row, so an inner table joined on its primary key or
an indexed column is a point get or bounded scan per row, not a full
scan; when no index can serve an equijoin — including every join
against a CTE, derived table, or view — the step becomes a hash join
instead, so unindexed equijoins are linear, not quadratic.

Foreign keys are declared column-level (`REFERENCES parent [(col)]`)
or table-level (`FOREIGN KEY (cols) REFERENCES parent [(cols)]`), and
may be added later by `ALTER TABLE ADD` (existing rows validated in
the transaction that publishes the constraint). The referenced
columns must be the parent's primary key or a unique index's columns.
Semantics are MATCH SIMPLE: a child INSERT/UPDATE requires the
referenced parent row to exist (any NULL FK column satisfies the
constraint), and a parent DELETE/UPDATE is refused while child rows
reference the old key — checked at end of statement, so deleting a
parent together with its children in one statement is legal. `ON
DELETE CASCADE` is the one supported referential action: the parent
DELETE removes referencing rows transitively instead of refusing
(cascaded rows do not count toward RowsAffected or RETURNING, and a
NO ACTION constraint further down still blocks the whole statement).
Violations carry Postgres's wording and SQLSTATE 23503.

Aggregates are `COUNT(*)`, `COUNT(x)`, `SUM(x)`, `AVG(x)`, `MIN(x)`,
`MAX(x)` — over a column, any per-row expression (`SUM(a * b)`), or
`DISTINCT x` (`COUNT(DISTINCT city)`: each distinct non-NULL value
counts once per group) — with SQL semantics throughout: aggregates
ignore NULLs (`COUNT(*)` counts rows), NULL group values form one
group, an ungrouped aggregate query returns exactly one row even over
zero rows, and `HAVING` filters groups. A `GROUP BY` key is a column,
an expression, or an integer ordinal naming a select-list position
(`GROUP BY 1`), and select items, `HAVING`, and `ORDER BY` take
expressions over the grouped data — group keys, aggregate results,
and anything built from them.

WHERE and HAVING are boolean expressions: predicates — `column op
literal` (`=`, `!=`, `<>`, `<`, `<=`, `>`, `>=`, either operand
order) or `column IS [NOT] NULL` — combined with `AND`, `OR`, and
`NOT` (standard precedence, parentheses group), evaluated with SQL
three-valued logic, so `NOT v = 1` still excludes NULL rows. The
planner pushes filters down: equality on every primary-key column
becomes a point `Get`; an equality prefix (plus at most one range
column) of the primary key or of a secondary index becomes a bounded
ordered scan with early termination — using only predicates that are
top-level `AND` conjuncts (anything under `OR`/`NOT` stays
filter-only); everything else falls back to a filtered full scan. The
whole condition is also re-checked row by row, so pushdown only
narrows what is visited — correctness never depends on it. ORDER BY
that matches a scan's key order skips the sort (and, under a LIMIT,
stops early), including fully-reversed matches run as backward scans.

For introspection there is a virtual system catalog:
`pg_catalog.pg_namespace`, `pg_class` (sequences and views included),
`pg_attribute` (view columns included), `pg_attrdef`, `pg_type`, `pg_index`, `pg_sequence`,
`pg_constraint` (primary keys, unique constraints, checks, and foreign keys, with
`conkey`/`confkey` and `confdeltype`),
`pg_am`, `pg_database`, `pg_tablespace`, `pg_roles`, and `pg_stat_activity` with real
rows, a set of always-empty tables psql probes (`pg_policy`, `pg_extension`,
`pg_depend`, `pg_proc`, `pg_operator`, `pg_cast`, the `pg_publication` family, ...), plus `information_schema.tables` (views as `VIEW`),
`columns` (views included), `sequences`, `table_constraints`, and `key_column_usage`
(primary keys, unique indexes, foreign keys, and checks), all synthesized from the engine catalog
on the fly and queryable like any tables — WHERE, joins, and
aggregates included — but read-only. Table names may be
schema-qualified (`public.t` is `t`; bare `pg_class` resolves because
pg_catalog is on the search path). `SELECT` works without FROM
(`SELECT 1`), a small whitelist of zero-argument functions folds to
constants (`version()`, `current_schema()`, `current_database()`,
...), the introspection functions psql calls evaluate for real
(`format_type`, `pg_get_indexdef`, `pg_get_userbyid`,
`pg_table_is_visible`, ...), and `ORDER BY 1, 2` addresses
select-list positions. That covers real client probes verbatim:

```sql
SELECT count(*) FROM information_schema.tables
WHERE table_schema = CURRENT_SCHEMA() AND table_name = $1
  AND table_type = 'BASE TABLE'            -- GORM HasTable

SELECT a.attname, t.typname, a.attnotnull
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
WHERE c.relname = $1 ORDER BY a.attnum     -- column introspection
```

Each statement is atomic: a multi-row INSERT, an UPDATE, or a DELETE
runs in one engine transaction and rolls back entirely on error. For
multi-statement transactions, `DB.NewSession()` executes `BEGIN ...
COMMIT | ROLLBACK` blocks with Postgres semantics: the block is one
engine transaction, an error fails the block until `ROLLBACK`
(`COMMIT` then rolls back and says so in its command tag), and
redundant control statements warn without failing. `SAVEPOINT` marks
a point inside the block — an O(1) copy-on-write snapshot of the
transaction's state — that `ROLLBACK TO` rewinds to, clearing the
failed state, so a block recovers from an error instead of losing
everything; `RELEASE` drops the mark and keeps the work. `READ ONLY`
is honored, and isolation levels do what the engine's mode implies: in
the default single-writer mode every transaction is serializable, so
requesting a level is a no-op; under `WithConcurrentWrites` blocks run
at snapshot isolation, and `BEGIN ISOLATION LEVEL SERIALIZABLE` (or
`SET TRANSACTION` as the block's first statement, or the session
default) opts a block up to serializable. In the default mode a
writable block holds the engine's writer lock from `BEGIN` to its end
(other sessions' writes wait; reads never do); under concurrent
writes blocks commit optimistically instead, and a losing commit
surfaces as SQLSTATE 40001 (see
[Concurrent writes](#concurrent-writes)). DDL cannot run inside a
block since every schema change is its own transaction.

Errors are [serr](https://github.com/rohanthewiz/serr) structured
errors: `%v` prints just the message, `bytdb.ErrText(err)` renders it
with the structured attributes for user-facing surfaces — `wrong
number of parameters (want: 1, got: 0)` — and a serr-aware logger
gets the full context including code locations. Messages use Postgres's
wording and name what went wrong (`relation "users" does not exist`,
`duplicate key value violates unique constraint "users_pkey"`,
`syntax error at or near "insrt"`). Branch on the condition with
`errors.Is` against the sentinels rather than on the text:

| Sentinel | Raised by | SQLSTATE |
|---|---|---|
| `bytdb.ErrNoSuchTable` | an unknown table, view or relation | 42P01 |
| `bytdb.ErrNoSuchColumn` | an unknown column | 42703 |
| `bytdb.ErrUniqueViolation` | a duplicate primary key or unique-index value | 23505 |
| `bytdb.ErrDuplicateKey` | the primary-key case of the above (matches both) | 23505 |
| `bytdb.ErrNotNull` | NULL into a NOT NULL or key column | 23502 |
| `bytdb.ErrForeignKey` | a foreign-key violation, either direction | 23503 |
| `bytdb.ErrCheck` | a CHECK violation | 23514 |
| `bytdb.ErrRelationExists` | CREATE TABLE / VIEW / SEQUENCE / INDEX or a table RENAME onto a taken name (`relation "t" already exists`) | 42P07 |

```go
if _, err := db.Exec(`insert into users values (1, 'ada')`); errors.Is(err, bytdb.ErrUniqueViolation) {
    // already there
}
```

`bytdb.Kind(msg, sentinels...)` builds an error of your own that the same
`errors.Is` checks recognize.

## The `database/sql` driver, in detail

**DSN.** A filesystem path, optionally followed by engine options —
`app.bytdb`, `file:app.bytdb`, `/var/lib/app.bytdb?sync=never`. The
options are `sync=never` (leave WAL fsyncs to the OS),
`concurrent_writes=true` (OCC instead of the single-writer lock),
`encryption_key_file=<path>` (preferred) or `encryption_key=<64 hex
digits>`, the engine limits `memory_ceiling`, `max_result_rows` and
`max_txn_writes`, and compaction's `auto_compact`, `compact_min_bytes` and
`compact_growth_pct` ([the full table](docs/stdlib.md#the-dsn)). An
unrecognized option is an error rather than a silent no-op: a typo in a
durability or encryption setting should not be something you discover
from its consequences. A path is a real file, created on first open; the
path `:memory:` is a private temporary database removed on Close.

**One engine per file.** btypedb takes the database file for itself, so
every `*sql.DB` on a path shares one engine and each pooled connection
gets its own Session — one engine, many sessions, the same shape
pgwire serves. Opening the same path twice with different options is an
error rather than a silent adoption of whichever set got there first.
A program that already holds an `*bytdb.Engine` should use
`stdlib.OpenEngine(e)` instead of a DSN, since the file cannot be
opened twice; `stdlib.Engine(ctx, db)` goes the other way, reaching the
engine behind a `*sql.DB` for the ordered range and index scans SQL
does not express.

**Transactions.** `BeginTx` maps `database/sql`'s isolation levels onto
`BEGIN`'s — the four Postgres levels pass through (READ UNCOMMITTED
folding into READ COMMITTED), and the levels `database/sql` defines
beyond those are refused rather than silently downgraded. Under
`WithConcurrentWrites` a losing commit returns `bytdb.ErrTxConflict`,
matched with `errors.Is` or `stdlib.IsRetryable`, and retried from the
top; autocommit statements are retried inside bytdb and never surface
one.

**Types.** The date/time and UUID types ride on `int64` and `[]byte`
runtime representations so they sort in the key encoding, so the driver
decodes them back on the way out: a `timestamp` scans into a
`time.Time`, a `date` into a `time.Time` at midnight UTC (as pgx and
lib/pq give it), a `uuid` into its text form, `text[]` and `jsonb` into
their canonical literals. `[]string` and `[16]byte` arguments bind to
`text[]` and `uuid`. `ColumnTypeDatabaseTypeName` and
`ColumnTypeScanType` report both sides for the ORMs that ask.

**Scripts.** `Exec` with several `;`-separated statements — a migration
runner handing over a whole `.sql` file — runs them as one unit
(`Session.ExecScript`): one implicit transaction, a failure rolling back
the writes before it, DDL committing what precedes it. `RowsAffected` is
the last statement's. A script with arguments is refused, as Postgres
refuses it ("cannot insert multiple commands into a prepared statement").

## The wire protocol, in detail

The embedded API maps directly onto the protocol: `Prepare` is Parse,
`Stmt.Describe` answers Describe — parameter types are inferred from
the column each `$n` compares against or inserts into, and the result
shape (`Result`'s columns + types) is computed from the catalog
without executing — and `Stmt.Exec` is Bind/Execute. Both the simple
(`Q`, multi-statement) and extended protocols work, in text and
binary formats for all column types. Errors cross the wire
structurally from serr fields: the parser's byte offset becomes the
error Position (psql's `LINE 1: ... ^` caret), structured attributes
become DETAIL, and stable message texts map to SQLSTATE codes
(syntax_error, undefined_table, unique_violation, ...).

Auth is trust by default (user/database accepted and ignored); with a
credentials registry set, SCRAM-SHA-256 runs for real — RFC 5802 with
channel binding (SCRAM-SHA-256-PLUS) over TLS. `bytdbd` adds
`-max-conns` (a connection cap), `-sync always|never` (WAL fsync
policy), query logging, `-metrics-addr` (a Prometheus `/metrics`
endpoint), and `-memory-ceiling` / `-max-result-rows` / `-max-txn-writes`
(OOM guards). The last three are covered under Monitoring memory. Transaction blocks work as in Postgres:
each connection is a `sql.Session`, `ReadyForQuery` reports the real
status (idle / in transaction / failed), redundant `BEGIN`/`COMMIT`
raise `NoticeResponse` warnings (IF [NOT] EXISTS skips arrive at
Postgres's NOTICE severity, VACUUM VERBOSE's report at INFO), and a
dropped connection rolls back
its open block. Savepoints work over the wire too — pgx's nested
transactions ride on them. Out-of-band cancellation works, and so does
portal suspension: an `Execute` with a row limit pages through a
result (JDBC's `setFetchSize`, asyncpg and psycopg cursors), though the
result is computed whole on the first `Execute`, and portals close when
their transaction ends. COPY is not implemented. The end-to-end tests drive a real pgx v5
client — including pgx's statement cache and its simple protocol
mode, which renders every argument as a quoted literal and so
exercises the dialect's untyped-literal coercion.

## Concurrent writes

The default engine admits one writer at a time (SQLite-style), which
makes every transaction serializable for free. Opening with
`WithConcurrentWrites()` switches to optimistic concurrency: writers
build transactions in parallel against O(1) COW snapshots and
validate at commit, so a transaction fails — `bytdb.ErrTxConflict`
embedded, SQLSTATE **40001** on the wire — only when a committed
neighbor actually touched a key it depends on. Transactions then run
at snapshot isolation; `BEGIN ISOLATION LEVEL SERIALIZABLE` (or a
`SET TRANSACTION` / session default) opts a block up to full
serializability by also tracking reads. Autocommit statements absorb
up to three silent retries before a 40001 reaches the client;
explicit blocks are never replayed by the server — the client
retries, exactly as with Postgres. Identity draws and `nextval`
become non-transactional in this mode (gaps on rollback, as in
Postgres) so parallel inserts into one table don't collide on the
counter key, and DDL always makes progress — it never returns 40001.

Hot single rows are the worst case for optimism: if a counter row
thrashes even through the built-in retries, restructure the write
rather than spinning on 40001. The full contract — who retries what,
isolation-level semantics, sequence gaps, DDL — is in
[docs/concurrency.md](docs/concurrency.md).

## Replication

The storage log is append-only between compactions, which makes
incremental replication byte-range shipping — no page shadowing, no
checkpoint racing. The `replicate` package polls the engine's log
cursor (`Engine.LogState` / `Engine.ReadLogRange`) and uploads
whatever appended since its watermark as immutable chunk objects:

```
<prefix>/gen/<generation-id>/<start>-<end>.wlog   one shipped byte range
<prefix>/gen/<generation-id>/manifest.json        completeness marker
```

A compaction rewrites the file, so it (and each process start) rolls a
new *generation* shipped from offset zero; older generations are
pruned once enough newer ones exist. The first time a generation is
shipped in full it gets a `manifest.json` certifying its
complete size, so `replicate.Restore` can pick the newest *complete*
generation — a freshly rolled generation that has only shipped its
first chunk is never chosen over a complete older one (no silent
roll-backward), and a certified generation later missing chunks is
detected rather than restored as a fragment. Because every record is
CRC-framed with batch atomicity, restore just concatenates the chosen
generation's chunks and the result opens exactly like a crash-recovered
local file — a torn or missing tail chunk costs seconds of data, never
validity.

This is recovery, not high availability: a restored node comes up from
object-store state; it does not fail over live. `Replicator.ShipNow`
forces a synchronous ship (after a critical transaction, say), and
`Status()` feeds health endpoints. The `Storage` interface is four
methods, so any store with atomic PUT and ordered listing can stand in
for S3; the bundled S3 client is a dependency-free SigV4
implementation with bounded dial, TLS-handshake, and response-header
timeouts, so a black-holed endpoint fails a ship in seconds and the
next tick retries rather than wedging the replicator. Supply your own
`Config.HTTPClient` to override. Streaming `Engine.BackupTo(io.Writer)`
covers direct-to-bucket snapshots.

More in [docs/replication.md](docs/replication.md).

## Encryption at rest

The write-ahead log can be encrypted with a 32-byte key you supply.
Open with `WithEncryptionKey` and the on-disk log becomes AES-256-GCM
ciphertext, while rows stay plaintext in memory — the in-memory B-tree
orders by the decoded key, so queries, ordering, and range scans pay no
crypto cost.

Each record's value is sealed as `nonce ‖ AES-256-GCM(value)` with a
fresh random nonce and the op and key bound as additional data; the
`op|klen|vlen|…|crc32` framing stays outside the ciphertext, so
torn-tail detection and crash recovery run before any key is needed and
the CRC still catches bit-rot. Encrypted logs carry a v2 header whose
16-byte prefix is byte-identical to the plaintext header (so an older,
encryption-unaware binary rejects the file cleanly) plus a key-check
value that makes a wrong key fail fast, before any record is read.

**Value-only scope.** Column *values* are encrypted; the tuple-encoded
primary key stays cleartext on disk. It is aimed at databases whose PKs
are surrogate IDs/UUIDs — primary-key column values are not protected.
This protects data at rest (a stolen disk, backup, or object-store
copy), not a running process's memory.

Because replication and backup ship raw log bytes, `replicate` chunks
and `Backup`/`BackupTo` output are ciphertext automatically, and a
follower or a `Restore` target needs the **same key** to `Open` and
serve. Lose the key and the data — and every backup — is unrecoverable.

Reopening enforces the key, before any row is read: a wrong key returns
`btypedb.ErrWrongKey`, a missing key `btypedb.ErrKeyRequired`, and a key
on a plaintext database `btypedb.ErrNotEncrypted`. There is no in-place
conversion or online key rotation yet — migrate (or rotate) by copying
rows into a fresh database opened with the new option.

`bytdbd` takes the key out-of-band, never on the command line (which
would leak through `ps`): `-encryption-key-file <path>` or
`-encryption-key-env <NAME>`, holding 32 raw bytes, 64 hex characters,
or base64 of 32 bytes.

More in [docs/security.md](docs/security.md).

## Monitoring memory

bytdb holds every row on the Go heap, so "is the database running low
on RAM" means "is this process's heap approaching what the host can
give it". `Engine.Stats()` answers that in one call: store size (keys,
tables, log bytes) next to the runtime's live heap, GC goal, memory
limit, GC cycle count and GC CPU time. It reads `runtime/metrics`, not
`runtime.ReadMemStats`, so it does not stop the world and is cheap
enough to poll from a health check.

```go
s := e.Stats()
if s.HeapFraction() > 0.8 { // heap_live / GOMEMLIMIT; 0 when no limit is set
    log.Printf("bytdb near memory limit: %d of %d bytes, %d keys", s.HeapLive, s.MemLimit, s.Keys)
}
```

Set `GOMEMLIMIT` to roughly 80% of what the process may use and watch
two things: `HeapFraction` climbing past 0.8, and `GCCPUSeconds`
rising fast while `HeapLive` stays flat — the collector thrashing to
hold the limit, which is the last warning before an OOM kill.
Reachable memory (rows, and every write of an open transaction) cannot
be freed by any amount of GC, which is why large single-transaction
rewrites should be batched (see the ADD COLUMN note in the SQL
section).

Three guards turn "about to be OOM-killed" into ordinary statement errors:

- **Memory ceiling.** Once the heap the last GC found reachable
  (`Stats.HeapMarked`) passes the ceiling (`Stats.MemCeiling`), inserts,
  updates, index builds, table rewrites and large result
  materializations fail with `bytdb.ErrOutOfMemory` (SQLSTATE 53200 over
  the wire). DELETE, DROP and TRUNCATE are never refused, since they are
  how you get back under it. By default the ceiling is 90% of
  `GOMEMLIMIT` and stays inactive while no `GOMEMLIMIT` is set. Change it
  with `Engine.SetMemoryCeiling(bytes)`: `0` means automatic, a negative
  value turns the guard off. `Engine.CheckMemory()` exposes the same
  check to your own memory-hungry code.
- **Result row cap.** No query may hold more than
  `DefaultMaxResultRows` (10M) rows in memory at once. That covers its
  result and each intermediate row set: view and CTE materializations,
  subquery value sets, hash-join build tables, GROUP BY groups, window
  inputs and RETURNING lists. A query over the cap fails with SQLSTATE
  54000. Streaming aggregates (`COUNT(*)` over any number of rows) and
  LIMITs the scan can stop at are unaffected, and an unindexed
  `ORDER BY … LIMIT n` keeps only its best `n` (plus `OFFSET`) rows. Change
  the cap with `Engine.SetMaxResultRows(n)`; `0` or less disables it.
  `bytdbd` defaults to 1M instead: it materializes each client's whole
  result before sending it, so there the cap is a per-connection memory
  bound.
- **Transaction write cap.** No transaction may stage more than
  `DefaultMaxTxnWrites` (10M) row inserts and updates before it commits.
  At roughly 350 B to 1 KB of heap per staged row, that is 3.5 to 10 GB.
  The write past the cap fails with `bytdb.ErrTxnTooLarge` (SQLSTATE
  54000). A SQL UPDATE or multi-row INSERT that cannot fit is refused
  before it writes anything. The count spans a whole `BEGIN … COMMIT`
  block, and `ROLLBACK TO SAVEPOINT` gives back the writes it discards.
  DELETE (about 30 B staged per row) and TRUNCATE are exempt. The remedy
  is to commit in batches, for example one `UPDATE … WHERE id >= $1 AND
  id < $2` per key range. Change the cap with `Engine.SetMaxTxnWrites(n)`;
  `0` or less disables it. Unlike the ceiling, it works without
  `GOMEMLIMIT`, so on a small host without one, lower it to fit.

Opening has its own check, since the whole database is loaded before any
of these can apply. If loading takes the live heap past `GOMEMLIMIT`,
`bytdb.Open` fails with `bytdb.ErrOutOfMemory` and leaves the file
unchanged; the message says how much of the file was loaded, and the way
in is a higher `GOMEMLIMIT`. A database between the ceiling (90%) and the
limit still opens, so that you can delete from it. Without a `GOMEMLIMIT`
there is no check.

`bytdbd` exposes the three guards as `-memory-ceiling auto|off|6GiB`,
`-max-result-rows N` and `-max-txn-writes N`. A sound production setup: `GOMEMLIMIT` at about
80% of the container limit, the ceiling left on `auto`, and an alert on
`bytdb_heap_marked_bytes / bytdb_mem_ceiling_bytes` above 0.8.

The log figures say when compaction is worth running. `LogBaseBytes` is
the log's size right after the last compaction (or at open), so
`LogBytes - LogBaseBytes` is the growth btypedb's auto-compaction
measures. On an update- or delete-heavy workload that growth is mostly
garbage a `VACUUM` (or `Engine.Compact`) would drop, and `VACUUM VERBOSE`
reports what it actually reclaimed.

`bytdb.MetricsHandler(e, nil)` serves the same figures over HTTP in
the Prometheus text format (JSON with `Accept: application/json`), and
`bytdbd -metrics-addr 127.0.0.1:9090` exposes it at `/metrics` with an
added `bytdb_pgwire_connections` gauge. The endpoint is unauthenticated,
so bind it to a private address.

## Design notes

- **One writer at a time** (btypedb's default) means serializable
  isolation comes free, SQLite-style. The concurrent-writer need did
  appear, and it's the opt-in OCC mode above — validate-at-commit
  over COW snapshots rather than MVCC version chains, so the storage
  format and the single-writer default are untouched.
- **btypedb's comparator indexes are not used** — SQL indexes are
  key ranges, which makes them persistent and replayed from the WAL
  like all other data.
- Columns are typed, so cross-type key ordering never arises within a
  column; the tuple encoding still defines it (by type tag) so that
  corrupt or mixed data fails loudly rather than undefined-ly.

## Documentation

New to bytdb? Start with [the book](docs/book/index.md), a gentle introduction
in 25 short chapters, full of small examples.

The `docs/` site goes deeper on everything here:
[architecture](docs/architecture.md) ·
[features](docs/features.md) ·
[the shell](docs/cli.md) ·
[benchmarks](docs/benchmarks.md) ·
[concurrency](docs/concurrency.md) ·
[replication](docs/replication.md) ·
[security](docs/security.md) ·
[testing](docs/testing.md) ·
[gotchas](docs/gotchas.md)

## License

MIT — see [LICENSE](LICENSE).

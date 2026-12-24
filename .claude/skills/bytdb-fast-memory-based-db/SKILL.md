---
name: bytdb-fast-memory-based-db
description: Use bytdb as a fast, embedded, in-process SQL database for Go apps — datasets that fit in memory, durable via WAL (optionally encrypted at rest), queryable through Go APIs, a database/sql driver, or the Postgres wire protocol.
---

# bytdb: fast memory-based embedded database

bytdb is a relational layer over the ordered key-value store
[btypedb](https://github.com/rohanthewiz/btypedb) — the SQLite niche,
not the CockroachDB niche: embedded and in-process, for datasets that
fit in memory, with WAL-backed, fsync-before-ack durability. Reach for
it when a Go app needs fast local SQL without an external server, or a
Postgres-compatible endpoint without running Postgres.

```bash
go get github.com/rohanthewiz/bytdb        # engine + sql + stdlib driver (zero serving deps)
go get github.com/rohanthewiz/bytdb/pgwire # only if serving the wire protocol
```

## Four ways in

**1. Engine API** — typed rows, primary keys, ordered scans, no SQL:

```go
e, err := bytdb.Open("app.db") // one file; WAL durability
defer e.Close()

_, err = e.CreateTable("events", []bytdb.Column{
    {Name: "org", Type: bytdb.TString},
    {Name: "seq", Type: bytdb.TInt},
    {Name: "note", Type: bytdb.TString},
}, "org", "seq") // composite primary key

err = e.Insert("events", "acme", 1, "signup")
row, ok, err := e.Get("events", "acme", 1)
for row, err := range e.ScanRange("events", []any{"acme"}, []any{"acmf"}) {
    _ = row.Col("note") // ordered by key, one contiguous range
}
```

**2. SQL API** — the usual way. `db.Exec` runs any supported
statement; `$1` params bind trailing arguments; `Prepare` for hot
paths:

```go
import bsql "github.com/rohanthewiz/bytdb/sql"

db := bsql.New(e)
_, err = db.Exec(`CREATE TABLE users (id serial PRIMARY KEY, name text,
                  joined timestamptz DEFAULT now(), tags text[], meta jsonb)`)
res, err := db.Exec(`INSERT INTO users (name, meta) VALUES ($1, $2)
                     RETURNING id`, "ada", `{"role":"admin"}`)
id := res.Rows[0][0].(int64)

res, err = db.Exec(`SELECT name FROM users WHERE meta->>'role' = $1`, "admin")
```

**3. database/sql driver** — the stdlib interface, in-process (no
server, no socket, no wire encoding), so sqlx, ORMs, and anything
written against `*sql.DB` works:

```go
import (
    "database/sql"
    _ "github.com/rohanthewiz/bytdb/stdlib"
)

db, err := sql.Open("bytdb", "app.db") // DSN = path [+ options], e.g.
                                       // "app.db?concurrent_writes=true"
```

One path is one engine per process: every `*sql.DB` on it shares the
engine, and each pooled connection gets its own session. A program
already holding a `*bytdb.Engine` should use `stdlib.OpenEngine(e)` —
the file cannot be opened twice. `stdlib.IsRetryable(err)` spots
commit conflicts under concurrent writes. `Tx.Commit` on a block that
already failed returns `stdlib.ErrCommitRolledBack` (the block rolled
back, Postgres-style — nothing was written); match with `errors.Is`.

**4. Postgres wire protocol** — psql, pgx, GORM, `database/sql`
connect as if to Postgres:

```go
err := pgwire.NewServer(bsql.New(e)).ListenAndServe("127.0.0.1:5433")
```

or standalone: `go run github.com/rohanthewiz/bytdb/pgwire/cmd/bytdbd@latest
-db app.db -addr 127.0.0.1:5433` (from a checkout, drop `@latest`;
`@version` runs need a pgwire release newer than v0.22.0) and connect with
`postgres://any@127.0.0.1:5433/any?sslmode=disable`.

## What the SQL dialect covers

Postgres-flavored and deliberately small.

Full DDL: tables, ASC/DESC indexes, sequences, views, `ALTER ...
ADD/DROP COLUMN / RENAME / constraints`, `ALTER COLUMN SET|DROP
DEFAULT`, `ALTER COLUMN SET|DROP NOT NULL`, `ALTER COLUMN [SET DATA] TYPE t
[USING expr]`, `ADD COLUMN` of an identity/`SERIAL` column (existing
rows numbered 1..n), primary-key replacement via `DROP CONSTRAINT
t_pkey, ADD PRIMARY KEY (...)`, `IF NOT EXISTS` on CREATE
TABLE/INDEX/SEQUENCE and ADD COLUMN, and `IF EXISTS` on DROP
TABLE/INDEX/SEQUENCE/VIEW/CONSTRAINT (views take `CREATE OR REPLACE`
instead). `ALTER TABLE ... OWNER TO` and `ALTER COLUMN SET
STORAGE|STATISTICS` are accepted as no-ops — bytdb has no roles,
TOAST, or planner statistics, so pg_dump/goose migration DDL runs
unmodified, even inside transaction blocks.

Then: INSERT with `ON CONFLICT` upsert and RETURNING,
SELECT/UPDATE/DELETE with a planner that pushes WHERE conjuncts to
point gets and bounded index scans, joins (nested-loop with index
rebinding; hash join when no index serves an equijoin), aggregates +
GROUP BY/HAVING, window functions with full frame support, WITH CTEs,
derived tables, UNION, `SELECT DISTINCT`, `LIKE`/`ILIKE`, `BETWEEN`,
`ANY`/`ALL`, regex operators,
CASE, casts, correlated subqueries, EXISTS, EXPLAIN, transaction blocks
with savepoints, TRUNCATE, VACUUM (on-demand compaction; VERBOSE reports bytes reclaimed), SET/SHOW.
Also the everyday forms: `CAST`, typed literals, `IS [NOT] DISTINCT
FROM`, row comparisons, dollar quoting, `NULLS FIRST/LAST`, `FETCH FIRST`,
`FOR UPDATE` (a no-op single-writer; serializable reads under concurrent
writes), `JOIN ... USING`, `INTERSECT`/`EXCEPT`, `VALUES` as a query,
`INSERT ... SELECT`, `UPDATE ... FROM`, `DELETE ... USING`, `SET col =
DEFAULT`; a scalar function library (math, text, date/time incl.
`date_trunc`/`to_char`/`AT TIME ZONE`, jsonb) with unknown functions
refused at prepare (42883); aggregates `string_agg`, `array_agg`,
`bool_and/or`, `FILTER (WHERE ...)`, `ORDER BY` inside the call; and the
session surface tools send — advisory locks (`pg_advisory_lock` and
friends), `DISCARD ALL`, `DEALLOCATE`, `current_setting`/`set_config`,
`pg_backend_pid`, dotted `SET app.x`, `pg_tables`/`pg_indexes`/
`pg_settings`/information_schema views, `regclass` names. Uncorrelated subqueries evaluate
once per statement (Postgres InitPlan semantics), so
`WHERE x >= (SELECT min(x) FROM t)` costs one inner scan, not one per
outer row. `$n` placeholders bind in
WHERE/ON/HAVING, INSERT/UPDATE values, `BETWEEN` bounds, and
`LIMIT`/`OFFSET` counts.

Types: `int`, `float`, `numeric`/`decimal(p,s)` (exact, typmod
enforced), `text`/`varchar(n)` (length enforced), `bool`,
`bytea`, `timestamptz` and `timestamp` (without time zone: its own
type since N-124, OID 1114, no zone in its text; Go:
`bytdb.TTimestamp`/`bytdb.TTimestampNTZ`), `date`, `interval` (with field qualifiers
and `(p)`), `money`, `citext`, `bit(n)`/`varbit(n)`, `uuid`, `text[]`, `jsonb` — jsonb with `-> ->> #>
#>> @> <@ ? ?| ?& || -` and document equality that compares numbers by value (`'1.0'::jsonb = '1'::jsonb`).

Constraints: PRIMARY KEY, NOT NULL, CHECK, UNIQUE, and foreign keys
(MATCH SIMPLE; NO ACTION/RESTRICT or `ON DELETE CASCADE` — cascades
are transitive and still blocked by a NO ACTION constraint
downstream). Errors carry Postgres wording and SQLSTATEs; branch with
`errors.Is` on `bytdb.ErrNoSuchTable`, `ErrNoSuchColumn`,
`ErrUniqueViolation` (`ErrDuplicateKey` for the primary key),
`ErrNotNull`, `ErrForeignKey`, `ErrCheck`, `ErrRelationExists` (a
duplicate table/view/sequence/index name, 42P07) rather than on text.

`DEFAULT` takes constants (pg_dump's `(0)` and `'x'::text` spellings
too) plus `now()`/`current_date` (evaluated once per INSERT statement)
and `gen_random_uuid()` (a fresh uuid per row). `serial` draws from a
durable per-column counter; read generated keys back with `RETURNING
id`, and `setval(pg_get_serial_sequence('t','id'), n)` moves it.

## Concurrent writes (opt-in)

The default engine is single-writer: serializable by construction,
writes queue behind the writer lock, reads never block. Opting in
lets write transactions run concurrently:

```go
e, err := bytdb.Open("app.db", bytdb.WithConcurrentWrites())
```

Writes then use optimistic concurrency control at snapshot isolation:
each transaction runs against its own snapshot and validates at
commit — first committer wins, and a losing COMMIT fails with
`bytdb.ErrTxConflict` (SQLSTATE 40001 over the wire, with Postgres's
retry hint) for the client to retry from BEGIN. Autocommit statements
are retried internally (3 attempts) and rarely surface conflicts.
`BEGIN ISOLATION LEVEL SERIALIZABLE`, `SET TRANSACTION`, or
`default_transaction_isolation` opts a transaction up to full
SERIALIZABLE via read-set validation. Two side effects of the mode:
sequence/identity draws become non-transactional and gap-tolerant
(Postgres semantics — in the default mode they are transactional and
gapless-on-rollback), and DDL escalates to a brief exclusive stall
instead of validating, so it always makes progress and never returns
40001.

## Backup and replication

`e.Backup(path)` writes a consistent point-in-time copy without
blocking anyone (restore = open the copy); `e.BackupTo(w)` streams the
same thing to any `io.Writer` — pipe it straight into an object-store
upload for snapshot backups.

For continuous recovery, the `replicate` package ships the storage log
to any S3-compatible object store (Linode Object Storage, IDrive e2,
MinIO, AWS) litestream-style, with a stdlib-only S3 client included:

```go
import (
    "github.com/rohanthewiz/bytdb/replicate"
    "github.com/rohanthewiz/bytdb/replicate/s3"
)

store, err := s3.New(s3.Config{
    Endpoint: "https://us-east-1.linodeobjects.com", Region: "us-east-1",
    Bucket: "db-replicas", AccessKey: key, SecretKey: secret,
})
r := replicate.New(e, store, replicate.Options{
    Interval: 5 * time.Second, // the data-loss window
    Prefix:   "sites/mysite",  // many databases can share one bucket
})
r.Start()
defer r.Close() // final flush — close before e.Close()

// Cold start / disaster recovery, before bytdb.Open:
info, err := replicate.Restore(ctx, store, "sites/mysite", "app.db")
```

`r.ShipNow(ctx)` forces a synchronous ship after a critical write;
`r.Status()` feeds health endpoints. This is recovery, not live
failover: a restored node comes up from object-store state with at
most one Interval of loss. The `Storage` interface is four methods
(Put/Get/List/Delete), so a fake or another store slots in easily.

## Encryption at rest

Encrypt the write-ahead log with a 32-byte key you supply — the file on
disk (and therefore every replica chunk and backup) is AES-256-GCM
ciphertext, while rows stay plaintext in memory, so queries, ordering,
and scans pay no crypto cost:

```go
key := loadKey() // 32 bytes from env / file / KMS — bytdb never sources or persists it
e, err := bytdb.Open("app.db", bytdb.WithEncryptionKey(key))
```

Value-only scope: each row's column values are sealed, but the
primary-key bytes stay cleartext on disk — aimed at databases whose PKs
are surrogate IDs/UUIDs, not sensitive natural keys. Because replication
and backup ship raw log bytes, `replicate` chunks and `Backup`/`BackupTo`
output become ciphertext automatically; a follower or a `Restore` target
needs the *same* key to `Open` and serve — **lose the key and the data,
and every backup, is unrecoverable**.

Reopening enforces the key, all before any row is read: wrong key →
`btypedb.ErrWrongKey`, missing key → `btypedb.ErrKeyRequired`, a key on a
plaintext db → `btypedb.ErrNotEncrypted`. There is no in-place conversion
or online key rotation yet — migrate (or rotate) by copying rows into a
fresh db opened with the new option.

`bytdbd` takes the key out-of-band, never on argv:
`-encryption-key-file <path>` or `-encryption-key-env <NAME>` (32 raw
bytes, 64 hex chars, or base64 of 32).

## Gotchas

- **One writer at a time — by default**: a writable transaction block
  holds the writer lock from BEGIN to COMMIT — keep blocks short.
  Reads never block. Under `WithConcurrentWrites` blocks don't queue,
  but a long block risks losing commit validation (40001) instead —
  keep them short either way, and be ready to retry from BEGIN.
- **DDL cannot run inside a transaction block**; every schema change
  is its own transaction. TRUNCATE is DML and does roll back.
- **ALTER TABLE ADD COLUMN is O(1) without a DEFAULT** — nothing is
  rewritten and existing rows read the new column as NULL. A non-NULL
  `DEFAULT` backfills every row in the same transaction that publishes
  the descriptor, which is O(rows) but makes `NOT NULL DEFAULT x`
  legal on a non-empty table. `NOT NULL` *without* a default still
  requires an empty table (existing rows would read NULL).
- **On a large table, don't use the one-shot `ADD COLUMN ... NOT NULL
  DEFAULT x`.** It is atomic, so every rewritten row stays live in
  memory until the commit — roughly +0.7-1 KB of transient heap *per
  row* for a ~60-byte row, which `GOMEMLIMIT` cannot cap. Prefer:

  ```sql
  ALTER TABLE t ADD COLUMN c int;               -- O(1), rows read NULL
  ALTER TABLE t ALTER COLUMN c SET DEFAULT 1;   -- O(1), future inserts covered
  UPDATE t SET c = 1 WHERE c IS NULL AND id >= $lo AND id < $hi;  -- in batches
  ALTER TABLE t ALTER COLUMN c SET NOT NULL;    -- read-only validating scan
  ```

  `SET NOT NULL`'s scan materializes no rows and rewrites nothing, so
  it is affordable on a table too large to rewrite in one transaction.
  The engine **refuses** a one-shot backfill over 1M rows
  (`DefaultBackfillLimit`) rather than OOM-killing mid-migration;
  `Engine.SetBackfillLimit(n)` raises it, `0` disables it.
- **A DEFAULT that backfills must be something the engine can evaluate**
  — a constant, `now()`, `current_date`, or `gen_random_uuid()` (a
  fresh uuid per existing row). Anything else (a general expression)
  *fails the ALTER* rather than leaving old rows NULL while new inserts
  get a value.
- **`ALTER COLUMN TYPE` and the primary-key replacement rewrite the
  whole table** (rows, keys, every index) in one transaction, under the
  same 1M-row `DefaultBackfillLimit`. Without `USING` only Postgres's
  automatic casts apply (int↔float, date↔timestamp,
  timestamp↔timestamptz, anything→text,
  varchar length); text→int and friends need `USING c::int`. A column
  in a foreign key (either side) is refused — drop the constraint
  first. A lone `ADD PRIMARY KEY` errors: every table already has one.
- `ALTER COLUMN SET DEFAULT` never touches existing rows, as in
  Postgres; only `ADD COLUMN ... DEFAULT` backfills.
- `ON UPDATE CASCADE` and `SET NULL/DEFAULT` FK actions are rejected
  at parse — only `ON DELETE CASCADE` exists. Index the child FK
  columns or cascade probes are full scans per deleted parent key.
- **INSERT VALUES entries are full expressions** (`nextval('s')`
  works) but column references don't resolve there.
- `now()` is statement-frozen, not transaction-frozen as in Postgres.
- **Correlated subqueries run per outer row**, but a correlated
  conjunct of the form `inner_col op outer_ref` (`=`, `<`, `<=`, `>`,
  `>=`, at the WHERE's top AND level) pushes into the inner scan's
  index like a join predicate — an indexed `WHERE t.x = outer.y` is a
  point lookup per outer row, not a full scan. Shapes that can't push
  (the conjunct under OR/NOT, function-wrapped columns, correlated ON
  clauses) still full-scan per outer row — rewrite those as a JOIN
  when the outer side is big. Uncorrelated subqueries are cheap
  (evaluated once, see above).
- Sequence/identity allocation is **transactional in the default mode**
  (a rollback reuses the value) and gap-tolerant Postgres-style under
  `WithConcurrentWrites` (a rollback burns it).
- Errors are [serr](https://github.com/rohanthewiz/serr) structured
  errors: log with `logger.LogErr(err, "context")`, render user-facing
  text with `bytdb.ErrText(err)`.
- `numeric` / `decimal(p,s)` is exact (Go value `bytdb.Decimal`,
  `Row.Decimal`; the `database/sql` driver returns its text, "19.99";
  decimal literals like `1.5` are numeric, as in Postgres), with
  Postgres 14+'s `NaN`/`Infinity`.
- `interval` is Postgres's (Go value `bytdb.Interval`: months, days,
  µs; `Row.Interval`; inserts also take a `time.Duration`; the
  `database/sql` driver returns its text, "1 day 02:00:00"). It compares
  by span (`'1 mon' = '30 days'`), `timestamp ± interval` follows the
  calendar, and `timestamp - timestamp` is an interval (it was a bigint
  of microseconds before N-053).
- `money` is int64 cents with `$1,234.56` text (en_US). SQL assigns an
  integer as whole units (`5` is `$5.00`), as Postgres does; the Go API
  (`Insert`, `Row`) uses cents, and the `database/sql` driver returns
  the text.
- `citext` compares, orders, groups and keys ignoring case and reads
  back as written (Go value `bytdb.CIText`; `Row.String` returns it);
  citext against `text` is case-sensitive, as in Postgres.
- `jsonb` values are `bytdb.JSONB` in the Go API (a named string type
  holding the stored compact text; `Row.String` returns it,
  `bytdb.FormatJSONB` gives Postgres's printed form). They compare,
  group and key with numbers by value, so `{"a":1.0}` and `{"a":1}` are
  one primary-key value, while each reads back as written. Since N-099;
  before, they were plain strings compared by spelling.
- `timestamp` and `timestamptz` are two types since N-124 (the Go API
  has `TTimestampNTZ` beside `TTimestamp`). A `time.Time` written to a
  `timestamp` column stores its UTC clock, and reads back as a UTC
  `time.Time`. Timestamps are computed in UTC whatever `SET time zone`
  says. A `ts timestamp` column created before N-124 is still
  timestamptz; `ALTER TABLE … ALTER COLUMN ts TYPE timestamp` converts it.
- Not implemented: RIGHT/FULL joins, triggers, arrays
  beyond `text[]`, jsonb indexing, COPY, live HA/failover (replication
  is async recovery, see above). Datasets must fit in RAM.
- **Watching RAM:** `e.Stats()` returns keys, tables, log bytes and
  the runtime's live heap / GOMEMLIMIT / GC figures without stopping
  the world; `Stats.HeapFraction() > 0.8` is the practical low-memory
  alarm (0 when no limit is set — set `GOMEMLIMIT` to ~80% of the
  process budget). `Open` fails with `bytdb.ErrOutOfMemory`, file
  unchanged, when loading goes past `GOMEMLIMIT`. `bytdb.MetricsHandler(e, nil)` serves the same as
  Prometheus text (JSON on `Accept: application/json`), and `bytdbd
  -metrics-addr 127.0.0.1:9090` exposes it at `/metrics` plus a
  `bytdb_pgwire_connections` gauge. Unauthenticated: bind privately.

## Verifying changes

When developing bytdb itself, use the `verify` skill: it serves a
scratch db over the wire protocol and drives it with a pgx client.

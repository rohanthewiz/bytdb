# Concurrency & Isolation

bytdb has two write modes, chosen once at `Open`:

- **Default (single writer).** Writable transactions run one at a time behind a
  writer lock. Isolation is trivially **SERIALIZABLE**, conflicts cannot
  happen, and sequence draws roll back with their transaction. Reads never
  block: they run on immutable snapshots in every mode.
- **Concurrent writes** (`bytdb.WithConcurrentWrites()`). Write transactions
  run concurrently under **optimistic concurrency control**: each executes
  against its own snapshot and validates at commit — first committer wins,
  the loser's commit fails with a retryable conflict. Isolation is **snapshot
  isolation** (Postgres `REPEATABLE READ` in spirit), with per-transaction
  opt-up to SERIALIZABLE.

```mermaid
flowchart LR
    subgraph txn [one write transaction]
        b[Begin<br/>private snapshot] --> w[reads + staged writes]
    end
    w --> v{validate at commit:<br/>did anyone commit<br/>my keys/ranges?}
    v -->|no overlap| p[publish atomically<br/>+ WAL append]
    v -->|overlap| c[ErrTxConflict<br/>SQLSTATE 40001<br/>re-run from the top]
```

```go
e, _ := bytdb.Open("app.db", bytdb.WithConcurrentWrites())
```

In the default mode a writer may have to wait for the lock, behind another
open transaction. That wait honors a context: `Engine.WriteTxnCtx`,
`WriteTxnSerializableCtx`, `BeginCtx` and `BeginSerializableCtx` give up when
their context ends, and a write that gave up never runs. The SQL layer passes
each statement's context, so `statement_timeout`, a wire `CancelRequest` and a
`database/sql` context all bound the wait. (Engine DDL and the one-shot write
methods still wait without a context.)

```go
ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
defer cancel()
err := e.WriteTxnCtx(ctx, func(tx *bytdb.Txn) error { return tx.Insert("t", 2) })
// errors.Is(err, context.DeadlineExceeded) when another block held the lock
```

**Reads in a hot loop: one `ReadTxn` is still the cheapest.** Reads never
block. A one-shot `Engine.Get` opens its own snapshot, but read-only snapshots
are shared: every read begun since the last commit reuses the same one, so
opening and releasing it is a reference-count update with no lock and no copy
(btypedb v0.11.0). One-shot Gets therefore scale with cores: about 0.5 µs per
call on one goroutine and about 0.2 µs per call across 8. Inside a `ReadTxn`,
`Txn.Get` resolves the table once for the whole loop instead of per call, and
costs about 0.26 µs on one goroutine and 0.07 µs per call across 8. The trade
is staleness: the whole loop reads one snapshot.

```go
err := e.ReadTxn(func(tx *bytdb.Txn) error {
    for _, id := range ids {
        row, ok, err := tx.Get("users", id)
        // ...
    }
    return nil
})
```

## What conflicts, and who retries

A conflict means: between your `Begin` and your `Commit`, another transaction
committed a key (or a range overlapping a range you deleted or — if
serializable — read) that you touched. It surfaces as `bytdb.ErrTxConflict`
embedded, and as SQLSTATE **40001** (`serialization_failure`) over the wire,
with Postgres's message and hint:

```
ERROR:  could not serialize access due to concurrent update
HINT:  The transaction might succeed if retried.
```

Who retries is a contract, not an accident:

| Statement shape | Retried by |
|---|---|
| Autocommit statement (no `BEGIN`) | The server, up to 3 times, silently — the statement is fully replayable because no intermediate result ever reached the client. Only then does 40001 surface. |
| `BEGIN … COMMIT` block | **Never retried server-side.** The client saw the block's reads, so only the client can decide to re-run it. 40001 surfaces at the losing statement — in practice, `COMMIT`. |
| Embedded `Engine` one-shot writes and `WriteTxn` | The caller. Wrap in a loop on `errors.Is(err, bytdb.ErrTxConflict)`; the closure re-runs from a fresh snapshot. |
| DDL | Nobody needs to: schema changes serialize internally and always make progress (see below). |

A client-side retry loop over the wire is the standard Postgres shape:

```go
for {
    err := runMyTransaction(conn) // BEGIN … COMMIT
    var pge *pgconn.PgError
    if errors.As(err, &pge) && pge.Code == "40001" {
        continue // re-run from the top
    }
    return err
}
```

## Opting up to SERIALIZABLE

Snapshot isolation admits **write skew** and **phantoms**: two transactions
each read what the other writes, write disjoint keys, and both commit — a
result no serial order could produce. Opting a transaction up to SERIALIZABLE
adds its *reads* (point gets, scan ranges, index probes) to commit validation,
so it commits only if it could have run alone. The cost is a higher conflict
rate, which is why it is per-transaction, as in Postgres.

A uniqueness probe that *fails* counts as a read too. An insert or update
that hits a duplicate key or a unique index writes nothing and leaves the
transaction committable, so "that key is taken" is information the
transaction may act on; it is validated at commit like any other read. A
probe that passes is not added: the key is then written, and write-write
validation already covers it, so bulk loads do not grow a read set.

Embedded:

```go
err := e.WriteTxnSerializable(func(tx *bytdb.Txn) error {
    // reads here are validated at commit
    return tx.Update("accounts", []any{id}, map[string]any{"bal": newBal})
})
// or, for externally driven boundaries: e.BeginSerializable()
```

SQL — any of the Postgres spellings:

```sql
BEGIN ISOLATION LEVEL SERIALIZABLE;

BEGIN;
SET TRANSACTION ISOLATION LEVEL SERIALIZABLE;  -- before the block's first query

SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL SERIALIZABLE;
SET default_transaction_isolation = 'serializable';  -- session default
```

Semantics to know:

- `SET TRANSACTION` must precede the block's first query (Postgres's own
  rule, SQLSTATE 25001 otherwise): the upgrade works by tracking reads from
  that point on, so reads already taken would escape validation.
- The guarantee spans the transactions that ask for it. A snapshot-isolation
  transaction racing a serializable one can still write-skew — exactly as in
  Postgres.
- With the session default set to serializable, **autocommit statements run
  serializable too** — two overlapping single statements can write-skew just
  like two blocks.
- Read-only serializable transactions always commit.
- Weaker levels (`READ COMMITTED`, `REPEATABLE READ`) are accepted and get
  the engine's default, which is at least as strong as what was asked for.
- `SHOW transaction_isolation` reports reality: `repeatable read` under
  concurrent writes by default, `serializable` in the single-writer mode or
  inside an opted-up transaction.

## `SELECT ... FOR UPDATE` / `FOR SHARE`

The row-locking clauses parse in every form Postgres has (`FOR UPDATE |
NO KEY UPDATE | SHARE | KEY SHARE`, `OF t`, `NOWAIT`, `SKIP LOCKED`), and what
they do depends on the write mode, because bytdb has no row locks:

- **Single-writer (default):** a no-op. The block holding the writer lock is
  the only writer, so nothing can change a row it read before it commits —
  the guarantee `FOR UPDATE` exists to give is already there.
- **Concurrent writes:** the rows the block reads with `FOR UPDATE` become
  serializable reads — validated at commit like an opted-up transaction's.
  A concurrent writer of those rows makes the block's `COMMIT` fail with
  40001 instead of both proceeding on stale data; re-run the block. Reads
  without the clause stay snapshot reads.

As in Postgres, a locking clause is refused (SQLSTATE 0A000) on a query whose
rows are not table rows: one with an aggregate, `GROUP BY`, `HAVING`,
`DISTINCT`, a set operation (`UNION`/`INTERSECT`/`EXCEPT`), a window
function or a set-returning function in the select list. The rule reaches
the derived tables, `LATERAL` subqueries and views in the block's `FROM`
(only those `OF` names, when it has an `OF` list), so
`SELECT * FROM (SELECT count(*) FROM t) s FOR UPDATE` is refused too; `WITH`
queries and subqueries in expressions are not reached. A view whose body
locks such a view is accepted at `CREATE VIEW` and refused when read, as in
Postgres.

`NOWAIT` and `SKIP LOCKED` change nothing: there is no lock to wait for or
skip. A worker queue that relies on `SKIP LOCKED` to hand different rows to
different workers needs another way to claim rows under concurrent writes
(an `UPDATE ... WHERE claimed_by IS NULL ... RETURNING`, whose conflicts
retry).

## Sequences and identity under concurrent writes

`WithConcurrentWrites` also switches sequence and identity allocation to
Postgres semantics: draws are **non-transactional and gap-tolerant**. Values
drawn by an aborted or retried transaction are burned, and `setval` takes
effect immediately rather than at commit. Without this trade, every concurrent
insert into one table would collide on its counter key and OCC would buy
nothing. In the default mode allocation stays transactional and
gapless-on-rollback.

## DDL

Schema changes never run inside a transaction block in either mode. Under
concurrent writes, a DDL statement first tries optimistically (its commit
requires that *no* other commit landed — an index backfill depends on every
row of its snapshot, which per-key validation cannot express), then escalates
to a brief exclusive stall that cannot lose. Two consequences:

- DDL always makes progress, even under sustained write load, and never
  returns 40001.
- Every transaction in flight across a DDL commit conflicts and retries —
  autocommit statements absorb that silently; blocks see 40001 once.

## Choosing a mode

Stay with the default when writes are occasional or naturally serial: it is
simpler, gapless, and already serializable. Reach for `WithConcurrentWrites`
when independent writers contend — the benchmarks (re-run 2026-12-03, Apple
M3, 8 writers) measure ~2.4–3.0× on a heavy SQL transaction of 400 reads
plus an identity insert (snapshot isolation 35µs/txn, serializable 44µs,
single-writer 107µs), ~4× at the storage layer for read-dominated
transactions with contended random writes (conflict-dependent run to run
as retries land), and ~1.5× on single-row autocommit inserts (8.0µs vs
12.0µs) — while OCC's per-commit overhead can lose to the writer lock
outright on light lock-free workloads (btypedb's 20-read bench: 24.9µs vs
17.5µs). The
cross-database comparison in the README's Concurrent writes section is
reproducible with `bench/head2head.sh`. Hot single rows are the worst
case for optimism:
if a counter row thrashes even through the built-in retries, restructure the
write (accumulate deltas, shard the counter) rather than spinning on 40001.

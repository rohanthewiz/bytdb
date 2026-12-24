<!-- Generated from book/src/17-many-writers.md, which is the file to edit; then: cd book && go test -update -->

# 17. Many writers

The one-writer rule of the last chapter is simple and, for most programs, fast
enough. This chapter is about the other mode. Skip it until you need it.

## When the queue hurts

Suppose each of your transactions reads a few hundred rows, thinks a little, and
writes one. The reading is most of the work, and it could overlap, but in the
default mode each writer holds the lock from beginning to end.

Opening the database with **concurrent writes** changes that:

```go
db, err := sql.Open("bytdb", "shed.db?concurrent_writes=true")
```

or, with the engine:

```go
e, err := bytdb.Open("shed.db", bytdb.WithConcurrentWrites())
```

Now writing transactions run side by side. Each works on its own snapshot. At
`COMMIT`, bytdb checks whether anybody has committed a change to the same rows in
the meantime. If not, the transaction goes through. If so, it fails, and you try
again.

```mermaid
flowchart LR
    B["BEGIN<br/>take a snapshot"] --> W["read and write<br/>privately"] --> C{"has anyone committed<br/>a change to my rows?"}
    C -->|no| OK[committed]
    C -->|yes| NO["conflict:<br/>start again"]
    NO --> B
```

This is called **optimistic** concurrency. It assumes that collisions are rare,
and pays only when one happens.

## A conflict

Two people change the same tool at the same time:

```go
db, err := sql.Open("bytdb", "shed.db?concurrent_writes=true")
check(err)
defer db.Close()

a, err := db.Begin()
check(err)
b, err := db.Begin() // the default mode allows only one at a time
check(err)

_, err = a.Exec(`UPDATE tools SET fee = fee + 1 WHERE id = 1`)
check(err)
_, err = b.Exec(`UPDATE tools SET fee = fee + 2 WHERE id = 1`)
check(err)

fmt.Println("a:", a.Commit())
fmt.Println("b:", b.Commit())
```

```text
a: <nil>
b: btypedb: transaction conflicts with a concurrent commit; retry the transaction
```

The first to commit wins. `b` changed nothing and must be run again from the
start, because what it read is out of date.

## Trying again

So in this mode, every writing transaction needs a loop around it.
`stdlib.IsRetryable` tells a conflict from any other error:

```go
// addFee raises one tool's fee, retrying if somebody else got there first.
func addFee(db *sql.DB, id int, by float64) error {
	for {
		err := tryAddFee(db, id, by)
		if stdlib.IsRetryable(err) {
			continue
		}
		return err
	}
}

func tryAddFee(db *sql.DB, id int, by float64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE tools SET fee = fee + $1 WHERE id = $2`, by, id); err != nil {
		return err
	}
	return tx.Commit()
}

db, err := sql.Open("bytdb", "shed.db?concurrent_writes=true")
check(err)
defer db.Close()

var wg sync.WaitGroup
for range 10 {
	wg.Go(func() { check(addFee(db, 2, 1)) })
}
wg.Wait()

var fee string
check(db.QueryRow(`SELECT fee FROM tools WHERE id = 2`).Scan(&fee))
fmt.Println("1.50 plus ten:", fee)
```

```text
1.50 plus ten: 11.50
```

Not one of the ten was lost. Whatever is inside the loop may run more than once,
so do not send email from there.

Single statements outside a transaction do not need a loop. bytdb retries those
itself, up to three times.

## A subtler problem

The shed has a rule: a tool can be out only once at a time. The obvious code checks
first and then lends. Watch two members ask for the hammer together:

```go
db, err := sql.Open("bytdb", "shed.db?concurrent_writes=true")
check(err)
defer db.Close()

lend := func(tx *sql.Tx, member int) {
	var out int
	check(tx.QueryRow(`SELECT count(*) FROM loans
	                   WHERE tool_id = 1 AND returned IS NULL`).Scan(&out))
	if out == 0 {
		_, err := tx.Exec(`INSERT INTO loans (tool_id, member_id, lent)
		                   VALUES (1, $1, '2026-06-01')`, member)
		check(err)
	}
}

a, err := db.Begin()
check(err)
b, err := db.Begin()
check(err)
lend(a, 1)
lend(b, 2)
fmt.Println(a.Commit(), b.Commit())

var out int
check(db.QueryRow(`SELECT count(*) FROM loans WHERE tool_id = 1 AND returned IS NULL`).Scan(&out))
fmt.Println("times the hammer is out:", out)
```

```text
<nil> <nil>
times the hammer is out: 2
```

Both succeeded, and one hammer is in two places. Neither transaction changed a row
that the other had *changed*, so there was no conflict to see. But each had *read*
something that the other made untrue. This is called **write skew**.

The guarantee you get by default in this mode is **snapshot isolation**, and it
permits this.

## Asking for more

Ask for a serializable transaction, and bytdb also checks what you read:

```go
db, err := sql.Open("bytdb", "shed.db?concurrent_writes=true")
check(err)
defer db.Close()

strict := &sql.TxOptions{Isolation: sql.LevelSerializable}
a, err := db.BeginTx(context.Background(), strict)
check(err)
b, err := db.BeginTx(context.Background(), strict)
check(err)
lend(a, 1) // as before, but for the ladder
lend(b, 2)
fmt.Println("a:", a.Commit())
fmt.Println("b:", b.Commit())
```

```text
a: <nil>
b: btypedb: transaction conflicts with a concurrent commit; retry the transaction
```

Now the second borrower gets a conflict, tries again, sees that the ladder is out,
and is told so.

In SQL the same thing is spelt `BEGIN ISOLATION LEVEL SERIALIZABLE`. Every
transaction that takes part in the rule must ask for it. The price is more
retries, so use it where a decision depends on what was read.

`SELECT … FOR UPDATE` is another way to ask. From that query on, bytdb checks what
the transaction reads, and that includes the search itself: had the first query
been `SELECT id FROM loans WHERE … FOR UPDATE`, the second borrower would have been
stopped as well. (It cannot be combined with `count(*)`, since there would be no
rows to speak of.)

## Other differences

- **Ids may have gaps.** A `serial` number drawn by a transaction that fails is
  not used again. In the default mode it is given back.
- **Hot rows suffer.** If every transaction updates the same row, such as one
  global counter, they all collide, and this mode can be slower than the default.
  Insert a row per event and add them up when you need the total.
- **Changes to tables** still work, but transactions in flight at that moment have
  to be retried.

## Which mode?

| | Default | Concurrent writes |
|---|---|---|
| Writers | one at a time | side by side |
| Isolation | serializable | snapshot, or serializable if you ask |
| Conflicts | never | yes, so you need retry loops |
| Best for | most programs; short writes | longer transactions that mostly read |

In the project's own benchmark, with eight writers each reading 400 rows and
inserting one, concurrent writes were about 2.8 times as fast. For very short
transactions the gain shrinks, and can turn into a small loss. Measure with your
own work before you change.

!!! info "Sidebar: what OCC means for speed"

    In the README, the reference docs and bytdb's source, this mode is called
    **OCC**, short for *optimistic concurrency control*. Whether it is faster
    comes down to which work has to wait.

    In the default mode a writer holds the lock for its whole transaction.
    Everything it does there, from reading rows to parsing and planning its SQL,
    happens while the other writers wait. Under OCC all of that overlaps. Only
    the check at `COMMIT` is left, and it costs a little every time, whether
    anyone collided or not.

    So the more work a transaction does before it commits, the more it gains. In the
    project's benchmark, with eight writers and syncing to disk turned off so that
    only the transactions were compared:

    | each transaction | default | OCC | OCC is |
    |---|---|---|---|
    | inserts one row | 11.5 µs | 7.7 µs | 1.5 times as fast |
    | reads 400 rows, inserts one | 80 µs | 28 µs | 2.8 times as fast |
    | reads 2,000 rows, writes 5 | 430 µs | 107 µs | 2 to 4 times as fast |
    | reads 20 rows, writes 5 | 16.7 µs | 23.4 µs | slower |

    The last two rows were measured on the storage layer under the SQL, where no
    parsing or planning overlaps. With only 20 reads, the check at `COMMIT` costs
    more than the overlap saves.

    Collisions cost more again, because the losing transaction runs again from
    the start. The 2,000-read row writes random rows, so some of its
    transactions collide, and its gain depends on how many do. When writers
    touch different rows, collisions are rare. When they all touch one row they
    happen all the time, so a hot row is the worst case for this mode.

## Summary

- `concurrent_writes=true` lets writers overlap and checks for conflicts at
  `COMMIT`.
- Wrap each transaction in a retry loop, and keep side effects out of it.
- Decisions based on what you read need `SERIALIZABLE`.
- Start with the default. Change when you have measured a reason.

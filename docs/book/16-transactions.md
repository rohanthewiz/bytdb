<!-- Generated from book/src/16-transactions.md, which is the file to edit; then: cd book && go test -update -->

# 16. Transactions

One statement is always all or nothing. A **transaction** gives you the same
promise for several.

## The problem

Ben hands the drill back, and Esi takes it straight away. That is two changes:
close one loan and open another. If the program stops in between, the shed's
records are wrong. A transaction ties the two together:

```sql
BEGIN;
UPDATE loans SET returned = '2026-05-20' WHERE id = 10;
INSERT INTO loans (tool_id, member_id, lent) VALUES (3, 5, '2026-05-20');
COMMIT;
```

```text
BEGIN
UPDATE 1
INSERT 0 1
COMMIT
```

After `BEGIN`, changes are private to you. `COMMIT` makes them all permanent and
visible at once. If the power fails before the `COMMIT`, none of them happened.

`ROLLBACK` throws them away on purpose:

```sql
BEGIN;
DELETE FROM loans;
SELECT count(*) AS inside FROM loans;
ROLLBACK;
SELECT count(*) AS after FROM loans;
```

```text
BEGIN
DELETE 11
┌────────┐
│ inside │
├────────┤
│      0 │
└────────┘
ROLLBACK
┌───────┐
│ after │
├───────┤
│    11 │
└───────┘
```

It is a comfortable way to try something risky at the prompt. The shell reminds
you that a transaction is open by adding a star to the prompt, `bytdb*>`.

## When something fails

If a statement inside a transaction fails, the whole transaction is spoiled.
bytdb refuses everything until you end it:

```sql
BEGIN;
INSERT INTO members (name, joined) VALUES ('Femi', '2026-05-20');
INSERT INTO loans (tool_id, member_id, lent) VALUES (99, 1, '2026-05-20');
SELECT count(*) FROM members;
COMMIT;
SELECT count(*) FROM members WHERE name = 'Femi';
```

```text
BEGIN
INSERT 0 1
Error: insert or update on table "loans" violates foreign key constraint "loans_tool_id_fkey" (detail: Key (tool_id)=(99) is not present in table "tools"., table: loans, constraint: loans_tool_id_fkey)
Error: current transaction is aborted, commands ignored until end of transaction block
ROLLBACK
┌───────┐
│ count │
├───────┤
│     0 │
└───────┘
```

Read the replies carefully. The second insert failed. The `SELECT` was refused.
Then we said `COMMIT`, and the reply was `ROLLBACK`: a failed transaction cannot
be committed, so bytdb undid it and told you. Femi is not there.

## Savepoints: undoing part of the way

Sometimes one step is allowed to fail. Mark the spot before it with `SAVEPOINT`,
and you can come back to it:

```sql
BEGIN;
INSERT INTO members (name, joined) VALUES ('Femi', '2026-05-20');
SAVEPOINT before_loan;
INSERT INTO loans (tool_id, member_id, lent) VALUES (99, 1, '2026-05-20');
ROLLBACK TO before_loan;
INSERT INTO loans (tool_id, member_id, lent) VALUES (5, 1, '2026-05-20');
COMMIT;
SELECT name FROM members WHERE name = 'Femi';
```

```text
BEGIN
INSERT 0 1
SAVEPOINT
Error: insert or update on table "loans" violates foreign key constraint "loans_tool_id_fkey" (detail: Key (tool_id)=(99) is not present in table "tools"., table: loans, constraint: loans_tool_id_fkey)
ROLLBACK
INSERT 0 1
COMMIT
┌──────┐
│ name │
├──────┤
│ Femi │
└──────┘
```

Only the work after the savepoint was undone. Savepoints are cheap in bytdb, so
use them freely.

## Transactions in Go

The shape is always the same: begin, do the work, commit, and roll back if
anything goes wrong. It is worth writing once:

```go
// inTx runs fn in a transaction. It commits if fn returns nil,
// and rolls back if fn returns an error or panics.
func inTx(db *sql.DB, fn func(tx *sql.Tx) error) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() // has no effect once Commit has succeeded
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

err = inTx(db, func(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE loans SET returned = '2026-05-21' WHERE id = 9`); err != nil {
		return err
	}
	_, err := tx.Exec(`INSERT INTO loans (tool_id, member_id, lent) VALUES (77, 1, '2026-05-21')`)
	return err
})
fmt.Println("failed as expected:", errors.Is(err, bytdb.ErrForeignKey))

var open bool
check(db.QueryRow(`SELECT returned IS NULL FROM loans WHERE id = 9`).Scan(&open))
fmt.Println("loan 9 still open:", open)
```

```text
failed as expected: true
loan 9 still open: true
```

The insert failed, so the update was undone too.

## One writer at a time

By default, bytdb runs one writing transaction at a time. A second one waits until
the first has finished. Readers never wait, and never make anyone else wait.

```mermaid
sequenceDiagram
    participant A as writer A
    participant D as bytdb
    participant B as writer B
    participant R as a reader
    A->>D: BEGIN, UPDATE …
    B->>D: BEGIN, UPDATE …
    Note over B,D: B waits
    R->>D: SELECT …
    D-->>R: rows as they were before A
    A->>D: COMMIT
    D-->>B: B's turn
```

This makes life simple. While you are writing, nobody else is, so what you read in
your transaction cannot change under you. In the language of databases, every
transaction is **serializable**: the result is as if they had run one after
another.

It also means that a slow transaction holds up every other writer. So:

- **Keep writing transactions short.** Do not wait for a person or a web request
  in the middle of one.
- **Use the transaction you have.** If you begin a transaction and then write
  through `db`, that write would wait for your transaction, and your transaction
  for the write.

bytdb notices that second mistake when it happens in one goroutine, and refuses
instead of hanging:

```go
tx, err := db.Begin()
check(err)
defer tx.Rollback()
_, err = tx.Exec(`UPDATE tools SET fee = 2 WHERE id = 1`)
check(err)

_, err = db.Exec(`UPDATE tools SET fee = 3 WHERE id = 2`) // should be tx.Exec
fmt.Println(err)
```

```text
engine write inside the goroutine's own open write transaction would deadlock
```

A write from *another* goroutine is a real second writer, and it waits its turn.
Give it a context, and it waits only so long:

```go
tx, err := db.Begin()
check(err)
defer tx.Rollback()
_, err = tx.Exec(`UPDATE tools SET fee = 2 WHERE id = 1`)
check(err)

done := make(chan error)
go func() {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := db.ExecContext(ctx, `UPDATE tools SET fee = 3 WHERE id = 2`)
	done <- err
}()
fmt.Println("gave up waiting:", errors.Is(<-done, context.DeadlineExceeded))
```

```text
gave up waiting: true
```

A write that gave up has changed nothing.

If your program has many independent writers and the queue becomes a problem,
chapter 17 describes another mode.

## What a reader sees

A reading transaction sees the database as it was when the transaction began, for
as long as it lasts:

```go
read, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
check(err)
defer read.Rollback()

count := func() (n int) {
	check(read.QueryRow(`SELECT count(*) FROM members`).Scan(&n))
	return n
}
before := count()
_, err = db.Exec(`INSERT INTO members (name, joined) VALUES ('Gus', '2026-05-22')`)
check(err)
fmt.Println(before, count())
```

```text
6 6
```

Somebody joined between the two counts, and the reader did not notice. That is
what you want in a report made of several queries, because all of its numbers
belong to the same moment.

Mark such transactions `ReadOnly`, or write `BEGIN READ ONLY` in SQL. Then they
never wait in the writers' queue.

## Changes to tables stand alone

`CREATE`, `ALTER` and `DROP` cannot be used inside a transaction:

```sql
BEGIN;
CREATE TABLE extra (id int PRIMARY KEY);
ROLLBACK;
```

```text
BEGIN
Error: CREATE TABLE cannot run inside a transaction block (hint: bytdb DDL is not transactional)
ROLLBACK
```

Each is a transaction of its own, so it still happens completely or not at all.
Postgres does allow them. If you have scripts written for Postgres that depend on
it, chapter 19 has advice.

## Summary

- `BEGIN`, work, `COMMIT`. Everything happens, or nothing does.
- A failed statement spoils the transaction, unless you return to a `SAVEPOINT`.
- One writer at a time, any number of readers, and no surprises.
- Keep writing transactions short, and send everything through `tx`.

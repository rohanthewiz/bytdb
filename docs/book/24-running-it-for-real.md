<!-- Generated from book/src/24-running-it-for-real.md, which is the file to edit; then: cd book && go test -update -->

# 24. Running it for real

bytdb needs little care. There is one resource to watch, memory, and this chapter is
mostly about that.

## How much memory?

Every row and every index entry lives in memory. As a first guess, allow 300 MB for
each million small rows, and more for long text or many indexes. A better way is to
measure with your own data:

```go
before := e.Stats()
db := bsql.New(e)
_, err = db.Exec(`CREATE TABLE history (id serial PRIMARY KEY, tool_id int, member_id int, lent date)`)
check(err)
_, err = db.Exec(`INSERT INTO history (tool_id, member_id, lent)
	SELECT n % 8 + 1, n % 5 + 1, date '2020-01-01' + n % 2000 FROM generate_series(1, 200000) n`)
check(err)
runtime.GC() // so that only live data is counted
after := e.Stats()

perRow := (after.HeapMarked - before.HeapMarked) / 200000
fmt.Println("between 100 and 400 bytes per row:", perRow > 100 && perRow < 400)
```

```text
between 100 and 400 bytes per row: true
```

A row takes more room in memory than its few values suggest, because the key, the
value and the tree around them all count.

Multiply by the rows you expect in two years. If the answer is close to the memory
you have, bytdb is not the right home for that data.

## Setting a limit

Go lets you tell a program how much memory it may use, through the environment
variable `GOMEMLIMIT`. Set it to about 80 % of what the machine or container gives
you:

```sh
GOMEMLIMIT=3200MiB ./shed
```

bytdb takes notice. When its data reaches 90 % of that limit, it refuses anything
that would make the data grow, with the error `bytdb.ErrOutOfMemory`. Reading and
deleting go on working. That is much better than the alternative, in which the
operating system kills the program.

Here is that refusal, with an absurdly low ceiling set by hand:

```go
e, err := stdlib.Engine(context.Background(), db)
check(err)
e.SetMemoryCeiling(1024) // one kilobyte
runtime.GC()             // the ceiling is compared at each collection

_, err = db.Exec(`INSERT INTO members (name, joined) VALUES ('Femi', '2026-05-20')`)
fmt.Println(errors.Is(err, bytdb.ErrOutOfMemory))

_, err = db.Exec(`DELETE FROM loans WHERE id = 1`)
fmt.Println(err)
```

```text
true
<nil>
```

The limit counts when a database is opened, too. One that needs more than `GOMEMLIMIT`
is refused with the same error, and its file is left as it was. Give the program a
higher limit and it opens.

## Two more limits

Single statements can use a lot of memory too:

| Limit | Default | Error |
|---|---|---|
| Rows that one query may hold in memory | 10 million (1 million in `bytdbd`) | `54000` |
| Row changes in one transaction | 10 million | `54000` |

You can lower them when you open the database:

```go
db, err := sql.Open("bytdb", "shed.db?max_result_rows=5")
check(err)
defer db.Close()
rows, err := db.Query(`SELECT * FROM tools ORDER BY fee`)
fmt.Println(err)
```

```text
query would hold more rows in memory than the result row limit allows; narrow it with WHERE, add a LIMIT, or paginate — or raise the limit (Engine.SetMaxResultRows; bytdbd -max-result-rows)
```

If you hit the second one, split the work into batches, as in chapter 19.

## What to watch

`Stats` gives the figures that matter, and is cheap enough to call often:

```go
s := e.Stats()
fmt.Println("tables:", s.Tables)
fmt.Println("keys:", s.Keys) // rows and index entries
fmt.Println("log:", s.LogBytes/1_000_000, "MB")
fmt.Println("share of GOMEMLIMIT:", s.HeapFraction()) // 0 when no limit is set
```

```text
tables: 4
keys: 200036
log: 18 MB
share of GOMEMLIMIT: 0
```

Watch `HeapFraction`, and ask for help when it passes 0.7. Watch `LogBytes` too,
since it decides how long the next start takes.

If you use Prometheus, one line publishes all of it:

```go
http.Handle("/metrics", bytdb.MetricsHandler(e, nil))
```

`bytdbd` does the same with `-metrics-addr 127.0.0.1:9090`, and answers health checks
at `/healthz`. It has no password, so keep that address private.

## Compaction

Chapter 21 showed how the log grows with every change and is rewritten from time to
time. That happens by itself. After deleting a great deal, you can ask for it:

```sql
DELETE FROM loans WHERE lent < '2026-04-01';
VACUUM;
```

```text
DELETE 3
VACUUM
```

In Go it is `e.Compact()`. Readers and writers carry on meanwhile.

## Starting and stopping

- **Close the database when you stop.** A crash loses nothing that was committed,
  but `Close` also lets waiting work finish. With `sync=never` it matters more.
- **Starting takes time in proportion to the log.** A small database opens at once.
  For one of several gigabytes, measure it, and tell whatever supervises the program
  to be patient.
- **Only one process can have the file.** When you deploy a new version, the old one
  must have stopped first. `bytdb.ErrLocked` means that it has not.

A program that stops politely when asked looks like this:

```go
db, err := sql.Open("bytdb", "shed.db")
check(err)

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

// … start the work …

<-ctx.Done() // wait for Ctrl-C or a stop request
// … finish the work …
check(db.Close())
```

## A short checklist

Before you go live:

- `GOMEMLIMIT` is set, and the data will fit for a good while.
- Commits are durable (`sync` is not `never`), or you have decided that they need
  not be.
- A backup or replica goes to another machine, and you have restored one.
- Something warns you when memory passes 70 %.
- If it listens on a network: passwords and TLS.
- Large tables have the indexes that your queries need.

## Summary

- Memory is the resource to plan for. Measure with your own rows.
- Set `GOMEMLIMIT`, and bytdb refuses growth before the system runs out.
- `Stats` and `MetricsHandler` tell you how things are.
- Close politely, back up elsewhere, and practise the restore.

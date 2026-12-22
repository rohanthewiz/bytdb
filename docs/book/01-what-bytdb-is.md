<!-- Generated from book/src/01-what-bytdb-is.md, which is the file to edit; then: cd book && go test -update -->

# 1. What bytdb is

bytdb is a database that lives inside your program.

Most SQL databases are servers. You install one, start it, open a network
connection to it, and send it questions. bytdb is a Go library. Your program
opens a file, and from then on it has tables, indexes, joins and transactions,
all running in its own process.

Here is the whole idea in one small program:

```go
package main

import (
	"fmt"
	"log"

	"github.com/rohanthewiz/bytdb"
	bsql "github.com/rohanthewiz/bytdb/sql"
)

func main() {
	e, err := bytdb.Open("hello.db") // creates the file if it is not there
	if err != nil {
		log.Fatal(err)
	}
	defer e.Close()
	db := bsql.New(e)

	script := `
		CREATE TABLE greetings (id serial PRIMARY KEY, words text);
		INSERT INTO greetings (words) VALUES ('hello'), ('good morning');`
	if _, err := db.ExecScript(script); err != nil {
		log.Fatal(err)
	}

	res, err := db.Exec(`SELECT id, words FROM greetings ORDER BY id`)
	if err != nil {
		log.Fatal(err)
	}
	for _, row := range res.Rows {
		fmt.Println(row[0], row[1])
	}
}
```

```text
1 hello
2 good morning
```

There was no server to start and no password to configure. When the program
ends, the data is in `hello.db`, and it will be there next time.

## Three facts to hold on to

Almost everything else in this book follows from three facts.

**1. The data lives in memory, and the file is a log.** Every row is held in
RAM, in sorted trees. That is why reads are fast. The file on disk is a record
of every change, in order. When you open the database, bytdb replays that
record to rebuild the trees.

```mermaid
flowchart LR
    prog["your program"] -->|reads| mem["sorted trees<br/>in memory"]
    prog -->|writes| log[("app.db<br/>a log of changes")]
    log -->|"replayed at open"| mem
```

**2. One process owns the file.** While your program has the database open,
nothing else can open it. Other programs can still use the data, but they do it
by talking to the process that owns the file. Chapter 22 shows how.

**3. It speaks PostgreSQL.** The SQL dialect, the error messages, the error
codes and the network protocol all follow PostgreSQL 17. If you know Postgres,
you know most of bytdb already. If you learn SQL from this book, what you learn
carries over to Postgres.

## Is it right for your job?

bytdb fits when a single Go program owns a set of data that fits in memory:
a web service with its own store, a command-line tool, a desktop application,
or a test that wants a real SQL database without starting a container.

It is the wrong choice in some cases, and it is better to know that on page
one:

| You need | Use instead |
|---|---|
| more data than fits in RAM | SQLite, or Postgres |
| large analytical scans over columns | DuckDB |
| several machines writing one database, with failover | Postgres |
| only keys and values, no SQL | btypedb (the layer under bytdb), Bolt, Badger |

"Fits in memory" is easier than it sounds. A small row with one index costs
roughly 280 bytes of memory, so a million of them take about 0.3 GB. Chapter 24
shows how to measure your own.

## The four ways in

You can reach the same data through four doors:

| Door | Good for | Chapter |
|---|---|---|
| the `bytdb` shell | exploring, one-off fixes, scripts | 2 |
| `database/sql` | Go code, ORMs and migration tools that expect the standard interface | 6 |
| the `sql` package | Go code that wants typed results without the middle layer | 7 |
| the engine API | rows and ordered scans with no SQL at all | 20 |

There is a fifth, for programs that are not written in Go or not on the same
machine: a server that speaks the Postgres protocol. That is chapter 22.

We begin with the shell, because it is the quickest way to try things.

## Summary

- bytdb is a SQL database in a Go library. It has no server and needs no cgo.
- Data is held in memory. The file is a log that makes it durable.
- One process owns a database file at a time.
- The dialect is PostgreSQL's.

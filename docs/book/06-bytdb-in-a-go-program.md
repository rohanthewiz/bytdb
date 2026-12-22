<!-- Generated from book/src/06-bytdb-in-a-go-program.md, which is the file to edit; then: cd book && go test -update -->

# 6. bytdb in a Go program

Go's standard library has an interface to SQL databases called `database/sql`.
bytdb comes with a driver for it, so everything you may know about
`database/sql` applies, and so do the libraries built on it. This is the way to
start unless you have a reason not to.

## A complete program

Make a new module and fetch bytdb:

```sh
mkdir shed && cd shed
go mod init shed
go get github.com/rohanthewiz/bytdb
```

Then, in `main.go`:

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/rohanthewiz/bytdb/stdlib" // registers the "bytdb" driver
)

func main() {
	db, err := sql.Open("bytdb", "first.db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS tools (
		id   serial PRIMARY KEY,
		name text NOT NULL,
		fee  numeric(6,2) NOT NULL)`)
	if err != nil {
		log.Fatal(err)
	}

	_, err = db.Exec(`INSERT INTO tools (name, fee) VALUES ($1, $2)`, "Hammer", "1.00")
	if err != nil {
		log.Fatal(err)
	}

	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tools`).Scan(&n); err != nil {
		log.Fatal(err)
	}
	fmt.Println("tools in the shed:", n)
}
```

```text
tools in the shed: 1
```

Run it twice and the count goes to 2, because the file is still there.

The import with the underscore looks odd if you have not met it. It loads the
package only for its side effect, which is to register the driver under the name
`"bytdb"`.

## Shorter examples

Checking every error makes for long listings. The rest of this chapter assumes
that `db` is open on a copy of the tool shed, and uses this small helper:

```go
func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
```

It suits a book. In a real program, return your errors.

## Three methods

| Method | Use it for |
|---|---|
| `Exec` | statements that return no rows |
| `QueryRow` | a query that returns one row |
| `Query` | a query that returns many |

Reading many rows takes a loop:

```go
rows, err := db.Query(`SELECT name, fee FROM tools WHERE category = $1 ORDER BY name`, "power")
check(err)
defer rows.Close()

for rows.Next() {
	var name, fee string
	check(rows.Scan(&name, &fee))
	fmt.Println(name, fee)
}
check(rows.Err()) // did the loop end because of an error?
```

```text
Circular saw 7.25
Drill 5.50
Tile cutter 8.00
```

`Scan` copies the columns into your variables, in order. A `numeric` arrives as
text, `"5.50"`, so that no digits are lost. Scan into a `float64` if you want
one and can live with the rounding.

## Always use parameters

`$1` and `$2` are placeholders. Their values travel separately from the SQL, so
bytdb never mistakes one for part of the statement:

```go
name := `Robert'); DROP TABLE members;--`

_, err = db.Exec(`INSERT INTO members (name, joined) VALUES ($1, $2)`, name, "2026-05-01")
check(err)

var got string
check(db.QueryRow(`SELECT name FROM members WHERE name = $1`, name).Scan(&got))
fmt.Println(got)
```

```text
Robert'); DROP TABLE members;--
```

The strange name went in as a strange name, and `members` is still there. Never
build SQL by gluing strings together. Placeholders are safer, and also faster,
because bytdb remembers how it parsed a statement and can skip that step when it
sees the same text again.

## No rows is an error, and a normal one

`QueryRow` reports an empty result through `sql.ErrNoRows`:

```go
var fee string
err = db.QueryRow(`SELECT fee FROM tools WHERE name = $1`, "Chainsaw").Scan(&fee)

switch {
case errors.Is(err, sql.ErrNoRows):
	fmt.Println("we do not have one of those")
case err != nil:
	log.Fatal(err)
default:
	fmt.Println("fee:", fee)
}
```

```text
we do not have one of those
```

## Learning the new id

Some databases offer `LastInsertId`. bytdb asks you to use `RETURNING` instead,
as Postgres drivers do:

```go
var id int64
err = db.QueryRow(
	`INSERT INTO tools (name, category, fee) VALUES ($1, $2, $3) RETURNING id`,
	"Sander", "power", 4.75,
).Scan(&id)
check(err)
fmt.Println("new tool:", id)
```

```text
new tool: 9
```

It is an insert, but it returns a row, so we call `QueryRow`.

## NULLs in Go

A Go `string` cannot be `NULL`. Scan a column that may be null into `sql.Null`:

```go
rows, err := db.Query(`SELECT name, email FROM members ORDER BY id LIMIT 4`)
check(err)
defer rows.Close()

for rows.Next() {
	var name string
	var email sql.Null[string]
	check(rows.Scan(&name, &email))
	if email.Valid {
		fmt.Println(name, email.V)
	} else {
		fmt.Println(name, "has no email")
	}
}
check(rows.Err())
```

```text
Ada ada@example.com
Ben ben@example.com
Chloe chloe@example.com
Dev has no email
```

To write a `NULL`, pass `nil`, or a `sql.Null` whose `Valid` is false.

## Dates and times

`date`, `timestamp` and `timestamptz` all scan into a `time.Time`, in UTC:

```go
var lent time.Time
check(db.QueryRow(`SELECT lent FROM loans WHERE id = 1`).Scan(&lent))
fmt.Println(lent.Format("Monday 2 January 2006"))

var n int
since := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
check(db.QueryRow(`SELECT count(*) FROM loans WHERE lent >= $1`, since).Scan(&n))
fmt.Println("loans since then:", n)
```

```text
Monday 2 March 2026
loans since then: 3
```

## Which error was it?

When the database refuses something, you often want to know why, so you can tell
the user something helpful. bytdb exports a value for each common reason. Test
for them with `errors.Is`:

```go
_, err = db.Exec(`INSERT INTO members (name, email, joined)
                  VALUES ('Another Ada', 'ada@example.com', '2026-05-01')`)

if errors.Is(err, bytdb.ErrUniqueViolation) {
	fmt.Println("that email address is taken")
} else {
	check(err)
}
```

```text
that email address is taken
```

| Value | Meaning |
|---|---|
| `bytdb.ErrUniqueViolation` | a duplicate in a primary key or unique column |
| `bytdb.ErrNotNull` | a `NULL` where none is allowed |
| `bytdb.ErrForeignKey` | a reference to a row that is not there |
| `bytdb.ErrCheck` | a `CHECK` rule was broken |
| `bytdb.ErrNoSuchTable`, `bytdb.ErrNoSuchColumn` | a name that does not exist |

Do not match on the message text. The values are there so that you need not.

## Transactions

`Begin` starts a group of statements that succeed or fail together:

```go
tx, err := db.Begin()
check(err)
defer tx.Rollback() // does nothing if we have already committed

_, err = tx.Exec(`UPDATE loans SET returned = '2026-05-20' WHERE id = 9`)
check(err)
_, err = tx.Exec(`INSERT INTO loans (tool_id, member_id, lent) VALUES (4, 5, '2026-05-20')`)
check(err)

check(tx.Commit())
fmt.Println("saw returned and lent again")
```

```text
saw returned and lent again
```

Until `Commit`, nobody else can see either change. Inside a transaction, send
every statement through `tx`. A write sent through `db` is not part of the
transaction, and bytdb refuses it, because the two would wait for each other for
ever. Chapter 16 says more.

## Opening options

Options follow the path, in the style of a URL:

| Example | Effect |
|---|---|
| `app.db` | the defaults: safe, one writer at a time |
| `app.db?sync=never` | does not wait for the disk after each commit (chapter 23) |
| `app.db?concurrent_writes=true` | lets write transactions overlap (chapter 17) |
| `app.db?encryption_key_file=app.key` | encrypts the file (chapter 23) |
| `:memory:` | a temporary database, gone when you close it |

A misspelt option is an error, not something quietly ignored:

```go
_, err := stdlib.ParseDSN("app.db?synch=never")
fmt.Println(bytdb.ErrText(err))
```

```text
unknown bytdb DSN option (option: synch, known: sync, concurrent_writes, encryption_key, encryption_key_file, memory_ceiling, max_result_rows, max_txn_writes, auto_compact, compact_min_bytes, compact_growth_pct)
```

`bytdb.ErrText` prints an error with its details. Printing the error itself gives
only the message.

## Testing with a real database

`:memory:` makes tests pleasant. Every `sql.Open` on it is a new, empty database,
so tests cannot disturb one another:

```go
func TestAddTool(t *testing.T) {
	db, err := sql.Open("bytdb", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// create the schema, call your code, look at the tables
}
```

There is nothing to install, no container to wait for, and no mock to keep in
step with the real thing.

## Summary

- Import `bytdb/stdlib` for its side effect and `sql.Open("bytdb", path)`.
- Pass values as `$1`, `$2`. Never paste them into the SQL.
- `RETURNING` with `QueryRow` gives you new ids.
- `errors.Is` with bytdb's values tells you which rule was broken.
- `:memory:` gives each test its own database.

<!-- Generated from book/src/07-the-sql-package.md, which is the file to edit; then: cd book && go test -update -->

# 7. The sql package

`database/sql` has to suit every database there is, so it hides what makes each
one particular. bytdb's own `sql` package is smaller and more direct. Use it
when your program is happy to depend on bytdb by name.

To keep it apart from the standard library's package, most people import it as
`bsql`:

```go
import (
	"github.com/rohanthewiz/bytdb"
	bsql "github.com/rohanthewiz/bytdb/sql"
)
```

## Opening

There are two steps. The **engine** owns the file. The **DB** adds SQL on top:

```go
e, err := bytdb.Open("shed.db")
check(err)
defer e.Close()

db := bsql.New(e)
```

The rest of the chapter assumes these two variables.

## One method for everything

`Exec` runs any statement and returns a `*Result`:

```go
res, err := db.Exec(`SELECT id, name, fee FROM tools WHERE category = $1 ORDER BY id`, "hand")
check(err)

fmt.Println("columns:", res.Cols)
fmt.Println("types:  ", res.Types)
for _, row := range res.Rows {
	fmt.Println(row[0], row[1], row[2])
}
```

```text
columns: [id name fee]
types:   [int string numeric]
1 Hammer 1.00
2 Spirit level 1.50
```

There is no `rows.Next` and nothing to close. The rows are simply a slice.

For a statement that writes, look at `RowsAffected`:

```go
res, err := db.Exec(`UPDATE tools SET fee = fee + 1 WHERE category = 'garden'`)
check(err)
fmt.Println("changed:", res.RowsAffected)
```

```text
changed: 2
```

## What the values are

Each value in a row is an `any` that holds one particular Go type:

| SQL type | Go type in `res.Rows` |
|---|---|
| `int`, `bigint`, `serial` | `int64` |
| `float` | `float64` |
| `numeric` | `bytdb.Decimal` |
| `text`, `varchar` | `string` |
| `bool` | `bool` |
| `bytea`, `uuid` | `[]byte` |
| `date` | `int64`, days since 1970-01-01 |
| `timestamp`, `timestamptz` | `int64`, microseconds since 1970-01-01 UTC |
| `interval` | `bytdb.Interval` |
| `jsonb` | `bytdb.JSONB` |
| `NULL` | `nil` |

So a type assertion gets you the value:

```go
res, err := db.Exec(`SELECT id, name, fee FROM tools WHERE id = 3`)
check(err)

row := res.Rows[0]
id := row[0].(int64)
name := row[1].(string)
fee := row[2].(bytdb.Decimal)
fmt.Println(id+1, name, fee.String())
```

```text
4 Drill 5.50
```

Dates and times are plain integers, because that is how bytdb stores them, and it
is what makes them sort quickly. Helpers turn them into text:

```go
res, err := db.Exec(`SELECT lent FROM loans WHERE id = 1`)
check(err)

days := res.Rows[0][0].(int64)
fmt.Println(days, "is", bytdb.FormatDate(days))
```

```text
20514 is 2026-03-02
```

If you would rather have a `time.Time`, use `database/sql`, or the engine API's
`Row.Time` (chapter 20).

## Preparing a statement

If you run the same statement many times, prepare it once:

```go
st, err := db.Prepare(`INSERT INTO tools (name, category, fee) VALUES ($1, $2, $3) RETURNING id`)
check(err)

for _, name := range []string{"Rake", "Spade", "Hoe"} {
	res, err := st.Exec(name, "garden", 2)
	check(err)
	fmt.Println(name, "is number", res.Rows[0][0])
}
```

```text
Rake is number 9
Spade is number 10
Hoe is number 11
```

A prepared statement may be used from several goroutines at once.

`Prepare` catches mistakes of grammar, but it does not look at your tables.
`Describe` does. It checks every name and tells you the shape of the result, all
without running anything:

```go
st, err := db.Prepare(`SELECT name, fee FROM tools WHERE id = $1`)
check(err)
info, err := st.Describe()
check(err)
fmt.Println(info.Cols, info.Types)

st, err = db.Prepare(`SELECT nme FROM tools`)
check(err)
_, err = st.Describe()
fmt.Println(err)
```

```text
[name fee] [string numeric]
column "nme" does not exist
```

## Running a script

`Exec` takes one statement. `ExecScript` takes many, separated by semicolons. It
is meant for schema files and migrations:

```go
results, err := db.ExecScript(`
	CREATE TABLE sheds (id serial PRIMARY KEY, street text NOT NULL);
	INSERT INTO sheds (street) VALUES ('Mill Lane'), ('Quay Street');
	SELECT count(*) FROM sheds;`)
check(err)
fmt.Println(len(results), "statements;", results[2].Rows[0][0], "sheds")
```

```text
3 statements; 2 sheds
```

## Sessions

Each `db.Exec` stands alone. Some things only make sense across several
statements: a transaction, or a setting made with `SET`. For those, open a
session:

```go
s := db.NewSession()
defer s.Close() // rolls back anything left open

for _, q := range []string{
	`BEGIN`,
	`UPDATE tools SET fee = 0`,
	`ROLLBACK`,
} {
	_, err := s.Exec(q)
	check(err)
}

res, err := s.Exec(`SELECT max(fee) FROM tools`)
check(err)
fmt.Println("highest fee is still", res.Rows[0][0])
```

```text
highest fee is still 8.00
```

A session is like one connection to a server. Use it from one goroutine at a
time, and open as many as you like.

## Giving up in time

`ExecCtx` takes a context. If the context ends, so does the statement:

```go
ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
defer cancel()

// Counting every combination of three numbers up to 2000 would take a while.
_, err = db.ExecCtx(ctx, `SELECT count(*) FROM generate_series(1,2000) a,
                          generate_series(1,2000) b, generate_series(1,2000) c`)
fmt.Println(errors.Is(err, context.DeadlineExceeded))
```

```text
true
```

This is worth doing in any program that serves requests.

## Which one should I use?

| Choose | When |
|---|---|
| `database/sql` | you use an ORM, `sqlx` or a migration tool; or you may move to another database |
| `bytdb/sql` | you want results as plain slices with exact types; or you run scripts and sessions directly |

Both can be used on the same file in the same program. `stdlib.OpenEngine(e)`
gives you a `*sql.DB` over an engine you already hold:

```go
std := stdlib.OpenEngine(e)
defer std.Close()

var n int
check(std.QueryRow(`SELECT count(*) FROM tools`).Scan(&n))
fmt.Println(n, "tools, counted through database/sql")
```

```text
11 tools, counted through database/sql
```

## Summary

- `bytdb.Open` gives an engine. `bsql.New` puts SQL on it.
- `Exec` returns a `Result` with `Cols`, `Types`, `Rows` and `RowsAffected`.
- `Prepare` for repeated statements, `ExecScript` for files, `NewSession` for
  transactions.
- `ExecCtx` stops a statement when its context ends.

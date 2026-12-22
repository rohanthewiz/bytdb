<!-- Generated from book/src/20-the-engine-api.md, which is the file to edit; then: cd book && go test -update -->

# 20. The engine API

SQL is not the only way in. Under it lies a Go API that works with tables and rows
directly. There is no query text to parse and no plan to make, so it is the
quickest path to a row.

You will not need it often. It suits a hot spot that fetches one row by key, or a
small program that would rather not use SQL at all.

## Opening

```go
e, err := bytdb.Open("shed.db")
check(err)
defer e.Close()
```

`e` is the **engine**. It is the same engine that `database/sql` and the `sql`
package use, over the same file. In a program that already uses `database/sql`, you
can borrow the engine underneath:

```go
e, err := stdlib.Engine(context.Background(), db)
check(err)
fmt.Println(e.Tables())
```

```text
[loans members tools]
```

The examples below start from an `e` that is open.

## Reading one row

Name the table and give the primary key:

```go
row, found, err := e.Get("tools", 3)
check(err)
fmt.Println(found, row.Col("name"), row.Col("fee"))

_, found, err = e.Get("tools", 99)
check(err)
fmt.Println(found)
```

```text
true Drill 5.50
false
```

A missing row is not an error. `found` tells you.

`Col` returns an `any`. For a value with a proper Go type, use the method for that
type. Each returns a second value, which is false when the column is `NULL`:

```go
loan, _, err := e.Get("loans", 9)
check(err)

tool, _ := loan.Int("tool_id")
lent, _ := loan.Time("lent")
_, back := loan.Time("returned")
fmt.Println(tool, lent.Format(time.DateOnly), "returned:", back)
```

```text
4 2026-05-09 returned: false
```

## Writing

```go
check(e.Insert("members", nil, "Femi", "femi@example.com", "2026-05-20"))

row, err := e.InsertReturning("members", nil, "Gus", nil, "2026-05-21")
check(err)
id, _ := row.Int("id")
fmt.Println("Gus is number", id)

changed, err := e.UpdateRow("members", map[string]any{"email": "gus@example.com"}, id)
check(err)
gone, err := e.Delete("members", id)
check(err)
fmt.Println(changed, gone)
```

```text
Gus is number 7
true true
```

Give `Insert` one value for every column, in the order they were declared. `nil`
means `NULL`, and for a `serial` column it means "the next number".

The engine checks types, `NOT NULL`, primary keys and unique indexes. The other
rules live in the SQL layer, so **the engine API skips `DEFAULT`, `CHECK` and
foreign keys**:

```go
fmt.Println(e.Insert("loans", nil, 99, 1, "2026-05-20", nil)) // there is no tool 99
fmt.Println(e.Insert("members", 1, "Imposter", nil, "2026-05-20"))
```

```text
<nil>
duplicate key value violates unique constraint "members_pkey"
```

The first line ought to worry you. For tables that rely on those rules, read with
the engine API if you like, but write with SQL.

## Going through many rows

The scans are Go iterators, so you use them with `range`:

```go
for row, err := range e.Scan("tools") {
	check(err)
	fmt.Println(row.Col("id"), row.Col("name"))
	if row.Col("id") == int64(3) {
		break // stopping early is fine
	}
}
```

```text
1 Hammer
2 Spirit level
3 Drill
```

Rows arrive in primary-key order. `ScanRange` takes a start, which is included,
and an end, which is not. `nil` leaves a side open:

```go
for row, err := range e.ScanRange("tools", []any{4}, []any{7}) {
	check(err)
	fmt.Print(row.Col("name"), "; ")
}
fmt.Println()

for row, err := range e.ScanRangeRev("tools", nil, nil, false) {
	check(err)
	fmt.Println("the last one is", row.Col("name"))
	break
}
```

```text
Circular saw; Tile cutter; Wheelbarrow;
the last one is Ladder
```

With an index, you can go through rows in another order:

```go
_, err = e.CreateIndex("tools", "tools_cat", false, "category", "name")
check(err)

for row, err := range e.ScanIndex("tools", "tools_cat", []any{"garden"}, []any{"hand"}) {
	check(err)
	fmt.Println(row.Col("category"), row.Col("name"))
}
```

```text
garden Hedge trimmer
garden Wheelbarrow
```

You choose the index yourself here. The SQL layer would have done it for you.

A scan reads from a snapshot taken when it starts. Changes made while it runs do
not disturb it.

## Transactions

`WriteTxn` runs your function in a transaction. It commits if you return `nil` and
rolls back if you return an error:

```go
err = e.WriteTxn(func(tx *bytdb.Txn) error {
	loan, found, err := tx.Get("loans", 9)
	if err != nil {
		return err
	}
	if !found || loan.Col("returned") != nil {
		return errors.New("nothing to return")
	}
	_, err = tx.UpdateRow("loans", map[string]any{"returned": "2026-05-23"}, 9)
	return err
})
check(err)

n, err := e.Count("loans")
check(err)
fmt.Println("loans:", n)
```

```text
loans: 11
```

Inside, use `tx` and not `e`. `ReadTxn` is the same for reading, and gives several
reads one consistent view. Everything chapters 16 and 17 said about transactions
holds here too.

## Creating a table

```go
_, err = e.CreateTable("visits", []bytdb.Column{
	{Name: "page", Type: bytdb.TString},
	{Name: "day", Type: bytdb.TDate},
	{Name: "hits", Type: bytdb.TInt, NotNull: true},
}, "page", "day") // the primary key
check(err)

check(e.Insert("visits", "/tools", "2026-05-20", 41))
row, _, err := e.Get("visits", "/tools", "2026-05-20")
check(err)
fmt.Println(row.Map())
```

```text
map[day:20593 hits:41 page:/tools]
```

It is an ordinary table, and SQL sees it like any other:

```sql
SELECT * FROM visits;
```

```text
┌────────┬────────────┬──────┐
│  page  │    day     │ hits │
├────────┼────────────┼──────┤
│ /tools │ 2026-05-20 │   41 │
└────────┴────────────┴──────┘
```

`Map` shows what the engine really stores: a date is a number of days since 1970.
That is why `Row.Time` exists.

## How much faster?

A benchmark answers better than a promise. This one compares the three ways of
reading one tool:

```go
func BenchmarkEngine(b *testing.B) {
	for b.Loop() {
		e.Get("tools", 3)
	}
}
```

On the laptop used to write this book:

| | One read |
|---|---|
| engine API, `e.Get` | about 0.5 µs |
| `sql` package, prepared | about 3 µs |
| `database/sql`, prepared | about 3 µs |

The difference is the work of handling a query. It is a few millionths of a second
each time, so it matters only in code that does this a great deal.

## Which one to use

| | Use it when |
|---|---|
| `database/sql` | by default. It is standard, and other libraries understand it |
| the `sql` package (chapter 7) | you want bytdb's own types and sessions, without the driver |
| the engine API | you fetch by key in a hot path, or stream a whole table |

They can be mixed freely in one program.

## Summary

- `Get`, `Insert`, `UpdateRow` and `Delete` work by primary key.
- `Scan`, `ScanRange` and `ScanIndex` are iterators in key order.
- `WriteTxn` and `ReadTxn` wrap a function in a transaction.
- Defaults, checks and foreign keys are not applied. Prefer SQL for writing.

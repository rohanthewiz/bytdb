<!-- Generated from book/src/21-how-it-works.md, which is the file to edit; then: cd book && go test -update -->

# 21. How it works

You can use bytdb without this chapter. But a little knowledge of the inside
explains many things that you have met: why keys come in order, why reads never
wait, and why the data must fit in memory.

## The layers

```mermaid
flowchart TB
    A["your program"] --> D["database/sql driver"] --> S["SQL layer<br/>parse, plan, run"]
    P["psql, pgx, other clients"] --> W["wire server"] --> S
    A --> E
    S --> E["engine<br/>tables, rows, indexes"]
    E --> K["btypedb<br/>ordered keys and values"]
    K --> M[("memory<br/>B-tree")]
    K --> L[("disk<br/>log file")]
```

At the bottom is a **key-value store**, called btypedb. All it knows is sorted keys
and their values. Everything else, including tables, is built from that one idea.

## Rows are keys and values

Each table has a number. A row is stored under a key made of the table's number, a
1 (meaning "the rows themselves"), and the primary key. The value holds the other
columns.

| Key | Value |
|---|---|
| `(103, 1, 1)` | `name: Hammer, category: hand, fee: 1.00` |
| `(103, 1, 2)` | `name: Spirit level, category: hand, fee: 1.50` |
| `(103, 1, 3)` | `name: Drill, category: power, fee: 5.50` |

(The table numbers here are only examples.) Because keys are sorted, all rows of a
table are neighbours, in primary-key order. To read tool 3, bytdb looks up one key.
To read the whole table, it starts at `(103, 1)` and walks until the table number
changes.

An index is more keys. An index on `category` has a number too, say 2, and holds no
values at all, because the key says everything:

| Key |
|---|
| `(103, 2, "access", 8)` |
| `(103, 2, "garden", 6)` |
| `(103, 2, "garden", 7)` |
| `(103, 2, "hand", 1)` |

To find the garden tools, go to `(103, 2, "garden")` and read on. Each entry ends
with a primary key, which leads to the row. Now the rules of chapter 18 look
natural: this list is of no help if you know the id but not the category.

## Keys that sort as bytes

The store compares keys as plain bytes. So numbers and strings must be written in a
way that keeps their order. The `tuple` package does that, and you can try it:

```go
for _, t := range [][]any{{-1}, {2}, {10}, {"a"}, {"ab"}, {"b", 1}} {
	key, err := tuple.Encode(t...)
	check(err)
	fmt.Printf("%-8s % x\n", fmt.Sprint(t), key)
}
```

```text
[-1]     04 7f ff ff ff ff ff ff ff
[2]      04 80 00 00 00 00 00 00 02
[10]     04 80 00 00 00 00 00 00 0a
[a]      07 61 00 01
[ab]     07 61 62 00 01
[b 1]    07 62 00 01 04 80 00 00 00 00 00 00 01
```

Read down the column of bytes. They are in ascending order, just like the values.
Notice that 10 comes after 2, which would not be so if numbers were stored as text.

## Changing without disturbing

The sorted keys are kept in a **B-tree**, a wide, shallow tree. When a transaction
changes something, bytdb does not alter the tree. It copies the few nodes on the
way to the change, and shares all the others:

```mermaid
flowchart TB
    O["old root"] --> A["node A"]
    O --> B["node B"]
    N["new root"] --> A
    N --> B2["node B, copied<br/>and changed"]
```

This is **copy on write**. A reader that started earlier holds the old root and
sees the old data, complete and unchanging. A writer builds a new root. Committing
means swapping one root for the other.

That one trick gives you several things that you have seen:

- readers never wait, and never make a writer wait;
- `ROLLBACK` is instant, since the new root is simply dropped;
- a savepoint costs almost nothing, since it is just a remembered root;
- a backup can be taken while the database is in use.

## The log

Memory forgets when the power goes. So before a commit is confirmed, its changes
are added to the end of the file. That file is a **write-ahead log**: a diary of
every change, in order.

```mermaid
sequenceDiagram
    participant P as program
    participant M as memory
    participant F as log file
    P->>M: INSERT …
    P->>M: COMMIT
    M->>F: append the changes
    F-->>M: safely on disk
    M-->>P: done
```

Opening the database means reading the diary from the start and rebuilding the
tree. That is why a large database takes a moment to open, and why it has to fit in
memory.

You can watch the log grow. Updating one row a thousand times adds a thousand
entries, although the data stays the same size:

```go
fmt.Println("log:", e.Stats().LogBytes/1024, "KB")
for i := range 1000 {
	_, err := e.UpdateRow("tools", map[string]any{"category": fmt.Sprint("c", i)}, 1)
	check(err)
}
fmt.Println("log:", e.Stats().LogBytes/1024, "KB")

check(e.Compact())
fmt.Println("log:", e.Stats().LogBytes/1024, "KB")
```

```text
log: 5 KB
log: 96 KB
log: 4 KB
```

`Compact` writes a fresh log with only the current data. bytdb does it by itself
once the log is at least 32 MB and has doubled in size, so you rarely need to.

## What happens in a crash

Suppose the power fails while a commit is being written. The last entry in the file
is cut short. Let us imitate that by cutting off the last five bytes:

```go
e, err := bytdb.Open("shed.db")
check(err)
check(e.Insert("members", nil, "Femi", nil, "2026-05-20"))
check(e.Insert("members", nil, "Gus", nil, "2026-05-21"))
check(e.Close())

info, err := os.Stat("shed.db")
check(err)
check(os.Truncate("shed.db", info.Size()-5)) // the crash

e, err = bytdb.Open("shed.db")
check(err)
defer e.Close()
for row, err := range e.Scan("members") {
	check(err)
	fmt.Print(row.Col("name"), " ")
}
fmt.Println()
```

```text
Ada Ben Chloe Dev Esi Femi
```

Gus is gone and everyone else is there. Every entry carries a checksum, so bytdb can
tell that the last one is incomplete, and drops it whole. You never get half a
transaction.

In a real crash, no one would have been told that Gus was saved, because the
confirmation comes only after the disk has the data.

Damage in the *middle* of the file is another matter. That is not a crash but a
faulty disk, and bytdb refuses to open such a file instead of guessing. You would
restore a backup, which is a subject of chapter 23.

## Summary

- Tables, rows and indexes are all sorted keys in one key-value store.
- Copy on write gives each reader a steady snapshot, and makes undoing cheap.
- Each commit is appended to a log before it is confirmed.
- Opening replays the log. A commit cut short by a crash is dropped whole.

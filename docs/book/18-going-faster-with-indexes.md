<!-- Generated from book/src/18-going-faster-with-indexes.md, which is the file to edit; then: cd book && go test -update -->

# 18. Going faster with indexes

With ten loans, every query is instant. Let us make a hundred thousand and see
what changes.

```sql
CREATE TABLE history (
    id        serial PRIMARY KEY,
    tool_id   int  NOT NULL,
    member_id int  NOT NULL,
    lent      date NOT NULL,
    note      text
);
INSERT INTO history (tool_id, member_id, lent, note)
SELECT 1 + n % 400, 1 + n * 7 % 2500, date '2020-01-01' + n % 2000, 'loan ' || n
FROM generate_series(1, 100000) AS n;
```

```text
CREATE TABLE
INSERT 0 100000
```

## What bytdb does with a query

Rows are stored in order of primary key. Finding a row by its key is therefore
immediate, like opening a dictionary at the right page. Finding rows by anything
else means reading them all.

Put `EXPLAIN` in front of a query to see which will happen. The query itself does
not run:

```sql
EXPLAIN SELECT * FROM history WHERE id = 500;
EXPLAIN SELECT * FROM history WHERE member_id = 42;
```

```text
┌──────────────────────┐
│      QUERY PLAN      │
├──────────────────────┤
│ Point Get on history │
│   Key: (id = 500)    │
└──────────────────────┘
┌────────────────────────────┐
│         QUERY PLAN         │
├────────────────────────────┤
│ Seq Scan on history        │
│   Filter: (member_id = 42) │
└────────────────────────────┘
```

`Point Get` goes straight to one row. `Seq Scan` (sequential scan) walks the whole
table and tests each row against the filter.

## Adding an index

An **index** is a second copy of some columns, kept in a different order, with a
pointer back to each row:

```sql
CREATE INDEX history_member ON history (member_id);
EXPLAIN SELECT * FROM history WHERE member_id = 42;
```

```text
CREATE INDEX
┌────────────────────────────────────────────┐
│                 QUERY PLAN                 │
├────────────────────────────────────────────┤
│ Index Scan using history_member on history │
│   Index Cond: (member_id = 42)             │
└────────────────────────────────────────────┘
```

Now bytdb reads only the entries for member 42 and fetches their rows. On the
laptop used to write this book, the query went from about 15 ms to well under
1 ms. You can time your own with `.timer on`.

You did not have to change the query. bytdb chooses the index by itself, and keeps
it up to date with every insert, update and delete.

That upkeep is the price. Each index makes writes a little slower and takes
memory. Add one because a query needs it, not in case one might.

## Ranges and sorting

Because an index is in order, it is good for ranges as well as single values:

```sql
CREATE INDEX history_lent ON history (lent);
EXPLAIN SELECT * FROM history WHERE lent BETWEEN '2025-01-01' AND '2025-01-07';
```

```text
CREATE INDEX
┌───────────────────────────────────────────────────────────────────────────────┐
│                                  QUERY PLAN                                   │
├───────────────────────────────────────────────────────────────────────────────┤
│ Index Scan using history_lent on history                                      │
│   Index Cond: ((lent >= '2025-01-01'::date) AND (lent <= '2025-01-07'::date)) │
└───────────────────────────────────────────────────────────────────────────────┘
```

It can also save a sort. Here bytdb reads the index backwards and stops after five
rows:

```sql
EXPLAIN SELECT id, lent FROM history ORDER BY lent DESC LIMIT 5;
EXPLAIN SELECT id, note FROM history ORDER BY note LIMIT 5;
```

```text
┌──────────────────────────────────────────────────────────────┐
│                          QUERY PLAN                          │
├──────────────────────────────────────────────────────────────┤
│ Limit                                                        │
│   ->  Index Only Scan Backward using history_lent on history │
└──────────────────────────────────────────────────────────────┘
┌─────────────────────────────────┐
│           QUERY PLAN            │
├─────────────────────────────────┤
│ Limit                           │
│   ->  Sort                      │
│         Sort Key: note          │
│         ->  Seq Scan on history │
└─────────────────────────────────┘
```

The first plan has no `Sort` step. The second has no index to use, so it reads
everything and sorts.

## Indexes on several columns

An index can cover more than one column. The order of the columns matters, just as
it did for composite keys in chapter 9:

```sql
CREATE INDEX history_tool_lent ON history (tool_id, lent);
EXPLAIN SELECT * FROM history WHERE tool_id = 7 AND lent >= '2025-01-01';
EXPLAIN SELECT * FROM history WHERE tool_id = 7 ORDER BY lent DESC LIMIT 3;
```

```text
CREATE INDEX
┌────────────────────────────────────────────────────────────────┐
│                           QUERY PLAN                           │
├────────────────────────────────────────────────────────────────┤
│ Index Scan using history_tool_lent on history                  │
│   Index Cond: ((tool_id = 7) AND (lent >= '2025-01-01'::date)) │
└────────────────────────────────────────────────────────────────┘
┌──────────────────────────────────────────────────────────────┐
│                          QUERY PLAN                          │
├──────────────────────────────────────────────────────────────┤
│ Limit                                                        │
│   ->  Index Scan Backward using history_tool_lent on history │
│         Index Cond: (tool_id = 7)                            │
└──────────────────────────────────────────────────────────────┘
```

One index serves both: it goes to tool 7, where the entries are already sorted by
date. Put the columns you compare with `=` first, and the one you use for a range
or for sorting last.

The same index is of no use for a query about `lent` alone, since it is sorted by
tool first.

## Answering from the index alone

If a query needs only columns that are in the index, bytdb does not visit the rows
at all:

```sql
EXPLAIN SELECT count(*) FROM history WHERE tool_id = 7;
EXPLAIN SELECT lent FROM history WHERE tool_id = 7;
```

```text
┌──────────────────────────────────────────────────────────┐
│                        QUERY PLAN                        │
├──────────────────────────────────────────────────────────┤
│ Aggregate                                                │
│   ->  Index Only Scan using history_tool_lent on history │
│         Index Cond: (tool_id = 7)                        │
└──────────────────────────────────────────────────────────┘
┌────────────────────────────────────────────────────┐
│                     QUERY PLAN                     │
├────────────────────────────────────────────────────┤
│ Index Only Scan using history_tool_lent on history │
│   Index Cond: (tool_id = 7)                        │
└────────────────────────────────────────────────────┘
```

`Index Only Scan` is as fast as it gets. The primary key counts too, because every
index entry contains it.

## When an index is not used

An index on a column helps only when the query compares *that column* with a value.
Wrap the column in a function or a sum, and the order is lost:

```sql
EXPLAIN SELECT * FROM history WHERE member_id + 0 = 42;
EXPLAIN SELECT * FROM history WHERE extract(year FROM lent) = 2025;
```

```text
┌──────────────────────────────────┐
│            QUERY PLAN            │
├──────────────────────────────────┤
│ Seq Scan on history              │
│   Filter: ((member_id + 0) = 42) │
└──────────────────────────────────┘
┌────────────────────────────────────────────┐
│                 QUERY PLAN                 │
├────────────────────────────────────────────┤
│ Seq Scan on history                        │
│   Filter: (EXTRACT(year FROM lent) = 2025) │
└────────────────────────────────────────────┘
```

Turn the condition around so that the column stands alone. The second query can be
written as a range:

```sql
EXPLAIN SELECT * FROM history WHERE lent >= '2025-01-01' AND lent < '2026-01-01';
```

```text
┌──────────────────────────────────────────────────────────────────────────────┐
│                                  QUERY PLAN                                  │
├──────────────────────────────────────────────────────────────────────────────┤
│ Index Scan using history_lent on history                                     │
│   Index Cond: ((lent >= '2025-01-01'::date) AND (lent < '2026-01-01'::date)) │
└──────────────────────────────────────────────────────────────────────────────┘
```

Some other rules of thumb:

| Condition | Can use an index on the column? |
|---|---|
| `c = 5`, `c IN (5, 6, 7)` | yes |
| `c > 5`, `c BETWEEN 5 AND 9` | yes |
| `c LIKE 'abc%'` | yes, using the fixed beginning |
| `c LIKE '%abc'`, `c ILIKE 'abc%'` | no |
| `c = 5 OR d = 6` | no |
| `lower(c) = 'x'` | no (use a `citext` column) |

bytdb does not keep statistics about your data, so it takes an index whenever one
fits, even if the condition matches nearly every row. In that rare case the index
is slower than reading the table, and writing `member_id + 0 > 1` is a way to
decline it.

## Indexes and joins

A join looks up rows in the second table for each row of the first. If the joining
column has an index, each lookup is quick:

```sql
EXPLAIN SELECT m.name, h.lent
FROM members m JOIN history h ON h.member_id = m.id
WHERE m.id = 3;
```

```text
┌────────────────────────────────────────────────────┐
│                     QUERY PLAN                     │
├────────────────────────────────────────────────────┤
│ Nested Loop                                        │
│   ->  Point Get on members m                       │
│         Key: (m.id = 3)                            │
│   ->  Index Scan using history_member on history h │
│         Index Cond: (h.member_id = m.id)           │
└────────────────────────────────────────────────────┘
```

Without a suitable index, bytdb builds a temporary hash table instead, which is
good for large joins:

```sql
EXPLAIN SELECT h.id, t.id
FROM history h JOIN history t ON t.note = h.note;
```

```text
┌────────────────────────────────┐
│           QUERY PLAN           │
├────────────────────────────────┤
│ Hash Join                      │
│   Hash Cond: (t.note = h.note) │
│   ->  Seq Scan on history h    │
│   ->  Seq Scan on history t    │
└────────────────────────────────┘
```

Remember foreign keys here. When you delete a parent row, bytdb must look for its
children, so index the referring columns:

```sql
CREATE INDEX loans_tool ON loans (tool_id);
CREATE INDEX loans_member ON loans (member_id);
```

```text
CREATE INDEX
CREATE INDEX
```

Primary keys and `UNIQUE` columns already have an index. You never need to add one.

## Unique indexes

`CREATE UNIQUE INDEX` makes an index that also forbids duplicates. It does the same
job as a `UNIQUE` constraint, and can be added when you like:

```sql
CREATE UNIQUE INDEX tools_name ON tools (name);
INSERT INTO tools (name, category, fee) VALUES ('Drill', 'power', 5);
```

```text
CREATE INDEX
Error: duplicate key value violates unique constraint "tools_name" (detail: Key (name)=(Drill) already exists., table: tools, constraint: tools_name, op: insert, table: tools)
```

## Housekeeping

```sql
.indexes history
DROP INDEX history_lent;
```

```text
┌────────────┬────────────────────────────┬────────┬───────────────┐
│ table_name │         index_name         │ unique │    columns    │
├────────────┼────────────────────────────┼────────┼───────────────┤
│ history    │ history_pkey (primary key) │ true   │ id            │
│ history    │ history_member             │ false  │ member_id     │
│ history    │ history_lent               │ false  │ lent          │
│ history    │ history_tool_lent          │ false  │ tool_id, lent │
└────────────┴────────────────────────────┴────────┴───────────────┘
DROP INDEX
```

## Try it yourself

This query runs on every page of a member's account:

```sql
SELECT id, tool_id, lent FROM history WHERE member_id = $1 ORDER BY lent DESC LIMIT 10;
```

Which index would let it run with no sort and without visiting any row?

<details markdown="1">
<summary>Answer</summary>

Equality first, then the sort column, and then `tool_id`, so that the index holds
everything the query asks for. (`id` is there already, as the primary key.)

```sql
CREATE INDEX history_page ON history (member_id, lent, tool_id);
EXPLAIN SELECT id, tool_id, lent FROM history WHERE member_id = 9 ORDER BY lent DESC LIMIT 10;
```

```text
CREATE INDEX
┌──────────────────────────────────────────────────────────────┐
│                          QUERY PLAN                          │
├──────────────────────────────────────────────────────────────┤
│ Limit                                                        │
│   ->  Index Only Scan Backward using history_page on history │
│         Index Cond: (member_id = 9)                          │
└──────────────────────────────────────────────────────────────┘
```

</details>

## Summary

- `EXPLAIN` shows the plan. `Seq Scan` on a large table is a hint.
- Columns compared with `=` go first in an index, then the range or sort column.
- Keep the column bare in the condition, or the index cannot help.
- Index your foreign keys. Do not index everything.

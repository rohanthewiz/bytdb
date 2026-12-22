<!-- Generated from book/src/05-changing-data.md, which is the file to edit; then: cd book && go test -update -->

# 5. Changing data

You have seen `INSERT`. This chapter adds `UPDATE`, `DELETE`, and two features
that save a lot of code: `RETURNING` and `ON CONFLICT`.

## UPDATE

The hammer has gone up in price:

```sql
UPDATE tools SET fee = 1.25 WHERE name = 'Hammer';
SELECT name, fee FROM tools WHERE name = 'Hammer';
```

```text
UPDATE 1
┌────────┬──────┐
│  name  │ fee  │
├────────┼──────┤
│ Hammer │ 1.25 │
└────────┴──────┘
```

`UPDATE 1` says one row changed. The new value can be worked out from the old
one, and you can set several columns at once:

```sql
UPDATE tools SET fee = fee * 1.10, name = upper(name) WHERE category = 'garden';
SELECT name, fee FROM tools WHERE category = 'garden';
```

```text
UPDATE 2
┌───────────────┬──────┐
│     name      │ fee  │
├───────────────┼──────┤
│ WHEELBARROW   │ 3.30 │
│ HEDGE TRIMMER │ 6.60 │
└───────────────┴──────┘
```

An `UPDATE` with no `WHERE` changes every row. That is occasionally what you
want. When you are not sure, run a `SELECT` with the same `WHERE` first and look
at what comes back.

## DELETE

```sql
DELETE FROM loans WHERE returned < '2026-03-10';
```

```text
DELETE 2
```

The same warning applies: no `WHERE`, no rows left. If emptying the table is
what you mean, `TRUNCATE` says so plainly and does it faster. It can also start
the numbering again:

```sql
CREATE TABLE scratch (id serial PRIMARY KEY, v text);
INSERT INTO scratch (v) VALUES ('a'), ('b');
TRUNCATE scratch RESTART IDENTITY;
INSERT INTO scratch (v) VALUES ('c');
SELECT * FROM scratch;
```

```text
CREATE TABLE
INSERT 0 2
TRUNCATE TABLE
INSERT 0 1
┌────┬───┐
│ id │ v │
├────┼───┤
│  1 │ c │
└────┴───┘
```

## RETURNING: see what you did

After an insert you often need the `id` the database chose. Add `RETURNING`, and
the statement hands back the rows it wrote:

```sql
INSERT INTO members (name, joined) VALUES ('Femi', '2026-05-20') RETURNING id;
```

```text
┌────┐
│ id │
├────┤
│  6 │
└────┘
INSERT 0 1
```

It works on all three statements, and takes the same kind of list as `SELECT`:

```sql
UPDATE tools SET fee = 7.50 WHERE name = 'Circular saw' RETURNING name, fee, fee * 7 AS per_week;
DELETE FROM members WHERE name = 'Femi' RETURNING *;
```

```text
┌──────────────┬──────┬──────────┐
│     name     │ fee  │ per_week │
├──────────────┼──────┼──────────┤
│ Circular saw │ 7.50 │    52.50 │
└──────────────┴──────┴──────────┘
UPDATE 1
┌────┬──────┬───────┬────────────┐
│ id │ name │ email │   joined   │
├────┼──────┼───────┼────────────┤
│  6 │ Femi │ NULL  │ 2026-05-20 │
└────┴──────┴───────┴────────────┘
DELETE 1
```

For `INSERT` and `UPDATE` you see the row as it was stored. For `DELETE` you see
it as it was just before it went.

## ON CONFLICT: insert, or else

Suppose you keep a count of visits per day. The first visit should add a row,
and later ones should add to it. Without help, the second insert fails:

```sql
CREATE TABLE visits (day date PRIMARY KEY, n int NOT NULL);
INSERT INTO visits VALUES ('2026-05-01', 1);
INSERT INTO visits VALUES ('2026-05-01', 1);
```

```text
CREATE TABLE
INSERT 0 1
Error: duplicate key value violates unique constraint "visits_pkey" (detail: Key (day)=(2026-05-01) already exists., table: visits, constraint: visits_pkey, op: insert, table: visits)
```

You could check first and then decide, but that is two steps, and somebody else
might get in between them. `ON CONFLICT` does it in one:

```sql
INSERT INTO visits VALUES ('2026-05-01', 1)
    ON CONFLICT (day) DO UPDATE SET n = visits.n + excluded.n
    RETURNING day, n;
```

```text
┌────────────┬───┐
│    day     │ n │
├────────────┼───┤
│ 2026-05-01 │ 2 │
└────────────┴───┘
INSERT 0 1
```

Read it as: insert this row, but if a row with the same `day` is already there,
update that one instead. Inside `DO UPDATE`, `visits.n` is the value already
stored and `excluded.n` is the value you tried to insert.

The column in parentheses must be the primary key or have a unique index, since
that is what makes a conflict possible.

If you only want to avoid the error and keep the old row, use `DO NOTHING`:

```sql
INSERT INTO visits VALUES ('2026-05-01', 99), ('2026-05-02', 1)
    ON CONFLICT (day) DO NOTHING;
SELECT * FROM visits ORDER BY day;
```

```text
INSERT 0 1
┌────────────┬───┐
│    day     │ n │
├────────────┼───┤
│ 2026-05-01 │ 2 │
│ 2026-05-02 │ 1 │
└────────────┴───┘
```

The first row was skipped and the second went in, so the count is 1.

## Copying from a query

The rows for an `INSERT` can come from a `SELECT`:

```sql
CREATE TABLE price_list (tool text PRIMARY KEY, weekly numeric NOT NULL);
INSERT INTO price_list SELECT name, fee * 6 FROM tools WHERE category = 'power';
SELECT * FROM price_list;
```

```text
CREATE TABLE
INSERT 0 3
┌──────────────┬────────┐
│     tool     │ weekly │
├──────────────┼────────┤
│ Circular saw │  45.00 │
│ Drill        │  33.00 │
│ Tile cutter  │  48.00 │
└──────────────┴────────┘
```

An `UPDATE` can look things up in another table with `FROM`:

```sql
UPDATE tools t SET fee = p.weekly / 5
FROM price_list p
WHERE p.tool = t.name
RETURNING t.name, t.fee;
```

```text
┌──────────────┬──────┐
│     name     │ fee  │
├──────────────┼──────┤
│ Drill        │ 6.60 │
│ Circular saw │ 9.00 │
│ Tile cutter  │ 9.60 │
└──────────────┴──────┘
UPDATE 3
```

## All or nothing

Each statement either happens completely or does not happen at all. In this one
the second row is bad:

```sql
INSERT INTO visits VALUES ('2026-06-01', 5), ('2026-06-02', NULL);
SELECT count(*) FROM visits WHERE day >= '2026-06-01';
```

```text
Error: null value in column "n" of relation "visits" violates not-null constraint (detail: Failing row contains (2026-06-02, null)., table: visits, column: n, op: insert, table: visits)
┌───────┐
│ count │
├───────┤
│     0 │
└───────┘
```

The good row was not kept either. You never have to clean up after half a
statement. Chapter 16 extends the same guarantee to several statements at once.

## Try it yourself

1. Dev has an email address at last: `dev@example.com`. Record it.
2. Loan 10 came back on 2026-05-20. Record that, and return the number of days
   the tool was out. (Subtracting two dates gives days.)

<details markdown="1">
<summary>Answers</summary>

```sql
UPDATE members SET email = 'dev@example.com' WHERE name = 'Dev';
UPDATE loans SET returned = '2026-05-20' WHERE id = 10 RETURNING returned - lent AS days;
```

```text
UPDATE 1
┌──────┐
│ days │
├──────┤
│    8 │
└──────┘
UPDATE 1
```

</details>

## Summary

- `UPDATE … SET … WHERE` and `DELETE … WHERE`. Mind the `WHERE`.
- `RETURNING` saves a second query.
- `ON CONFLICT` makes "insert or update" a single safe step.
- A statement that fails leaves nothing behind.

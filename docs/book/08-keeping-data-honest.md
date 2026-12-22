<!-- Generated from book/src/08-keeping-data-honest.md, which is the file to edit; then: cd book && go test -update -->

# 8. Keeping data honest

You can check data in your program before saving it, and you should. But programs
have bugs, and more than one program may write to the same data over the years. A
rule kept by the database holds for all of them. Such a rule is called a
**constraint**.

You have met two, `NOT NULL` and `PRIMARY KEY`. There are three more.

## CHECK: a rule about one row

```sql
CREATE TABLE sales (
    id    serial PRIMARY KEY,
    item  text NOT NULL,
    qty   int NOT NULL CHECK (qty > 0),
    price numeric(8,2) NOT NULL,
    paid  numeric(8,2) NOT NULL DEFAULT 0,
    CONSTRAINT not_overpaid CHECK (paid <= qty * price)
);
INSERT INTO sales (item, qty, price) VALUES ('Nails', 0, 2.50);
INSERT INTO sales (item, qty, price, paid) VALUES ('Nails', 2, 2.50, 6);
INSERT INTO sales (item, qty, price, paid) VALUES ('Nails', 2, 2.50, 5);
```

```text
CREATE TABLE
Error: new row for relation "sales" violates check constraint "sales_qty_check" (detail: Failing row contains (1, Nails, 0, 2.50, 0.00)., table: sales, constraint: sales_qty_check)
Error: new row for relation "sales" violates check constraint "not_overpaid" (detail: Failing row contains (1, Nails, 2, 2.50, 6.00)., table: sales, constraint: not_overpaid)
INSERT 0 1
```

The first `CHECK` sits on one column. The second involves several, so it goes
after them. We gave it a name, and that name appears in the error. bytdb made up
`sales_qty_check` for the other.

A `CHECK` rejects a row when its condition is *false*. If the condition is `NULL`
the row passes, so a `CHECK` on a column that allows `NULL` says nothing about
the missing ones.

## UNIQUE: no two alike

```sql
INSERT INTO members (name, email, joined) VALUES ('Ada Two', 'ada@example.com', '2026-05-01');
```

```text
Error: duplicate key value violates unique constraint "members_email_key" (detail: Key (email)=(ada@example.com) already exists., table: members, constraint: members_email_key, op: insert, table: members)
```

`members.email` was declared `UNIQUE`. Several members may still have no email
address, because one `NULL` never equals another:

```sql
INSERT INTO members (name, joined) VALUES ('Femi', '2026-05-01'), ('Gus', '2026-05-02');
SELECT name, email FROM members WHERE email IS NULL;
```

```text
INSERT 0 2
┌──────┬───────┐
│ name │ email │
├──────┼───────┤
│ Dev  │ NULL  │
│ Femi │ NULL  │
│ Gus  │ NULL  │
└──────┴───────┘
```

`UNIQUE` can span columns. This allows many ratings per tool and many per
member, but only one for each pair:

```sql
CREATE TABLE ratings (
    id        serial PRIMARY KEY,
    tool_id   int NOT NULL,
    member_id int NOT NULL,
    stars     int NOT NULL CHECK (stars BETWEEN 1 AND 5),
    UNIQUE (tool_id, member_id)
);
INSERT INTO ratings (tool_id, member_id, stars) VALUES (1, 1, 5), (1, 2, 4);
INSERT INTO ratings (tool_id, member_id, stars) VALUES (1, 1, 3);
```

```text
CREATE TABLE
INSERT 0 2
Error: duplicate key value violates unique constraint "ratings_tool_id_member_id_key" (detail: Key (tool_id, member_id)=(1, 1) already exists., table: ratings, constraint: ratings_tool_id_member_id_key, op: insert, table: ratings)
```

## Foreign keys: a row must exist elsewhere

A loan names a tool and a member. Both had better exist. In `toolshed.sql`, that
rule is written as `REFERENCES`:

```sql
CREATE TABLE loans (
    id        serial PRIMARY KEY,
    tool_id   int  NOT NULL REFERENCES tools,
    member_id int  NOT NULL REFERENCES members,
    ...
```

```mermaid
erDiagram
    members ||--o{ loans : borrows
    tools   ||--o{ loans : "is lent in"
```

`REFERENCES tools` means the value must be the primary key of some row in
`tools`. The rule works in both directions. You cannot lend a tool that is not
there:

```sql
INSERT INTO loans (tool_id, member_id, lent) VALUES (99, 1, '2026-05-20');
```

```text
Error: insert or update on table "loans" violates foreign key constraint "loans_tool_id_fkey" (detail: Key (tool_id)=(99) is not present in table "tools"., table: loans, constraint: loans_tool_id_fkey)
```

And you cannot remove a tool that has loans:

```sql
DELETE FROM tools WHERE name = 'Drill';
```

```text
Error: update or delete on table "tools" violates foreign key constraint "loans_tool_id_fkey" on table "loans" (detail: Key (id)=(3) is still referenced from table "loans"., table: loans, constraint: loans_tool_id_fkey)
```

Tools with no loans are free to go:

```sql
DELETE FROM tools WHERE name = 'Tile cutter';
```

```text
DELETE 1
```

Here `loans` is called the child table, and `tools` and `members` its parents.

## Deleting parents and children together

Sometimes the children have no meaning without the parent. A tool's photographs
should go when the tool goes. Say so with `ON DELETE CASCADE`:

```sql
CREATE TABLE photos (
    id      serial PRIMARY KEY,
    tool_id int NOT NULL REFERENCES tools ON DELETE CASCADE,
    file    text NOT NULL
);
INSERT INTO photos (tool_id, file) VALUES (2, 'level-1.jpg'), (2, 'level-2.jpg');
DELETE FROM tools WHERE id = 2;
SELECT count(*) FROM photos;
```

```text
CREATE TABLE
INSERT 0 2
DELETE 1
┌───────┐
│ count │
├───────┤
│     0 │
└───────┘
```

`DELETE 1` counts the tool only. The two photographs went with it.

Use `CASCADE` for things that are *part of* the parent. For things that are
records in their own right, as loans are, let the delete be refused.

Postgres has further options, such as `ON DELETE SET NULL`. bytdb does not have
those yet, and tells you so if you try.

> **Index your foreign keys.** When you delete a tool, bytdb looks for loans that
> refer to it. Without an index on `loans.tool_id`, that means reading every
> loan. Chapter 18 shows how to add one.

## Adding a rule later

Constraints can be added to a table that already has rows. The existing rows are
checked first, and if one breaks the rule, nothing changes:

```sql
ALTER TABLE loans ADD CONSTRAINT back_after_lent CHECK (returned >= lent);
ALTER TABLE loans ADD CONSTRAINT short_loans CHECK (returned - lent <= 5);
ALTER TABLE loans DROP CONSTRAINT back_after_lent;
```

```text
ALTER TABLE
Error: check constraint "short_loans" of relation "loans" is violated by some row (op: add check, table: loans, constraint: short_loans)
ALTER TABLE
```

The first was added. The second was refused, because loan 3 lasted a week.

## Reading the errors in Go

Every refusal carries the same five-character code that Postgres uses, and in Go
you can test for it with `errors.Is`:

| Rule | Go value | Code |
|---|---|---|
| `NOT NULL` | `bytdb.ErrNotNull` | 23502 |
| foreign key | `bytdb.ErrForeignKey` | 23503 |
| `UNIQUE`, `PRIMARY KEY` | `bytdb.ErrUniqueViolation` | 23505 |
| `CHECK` | `bytdb.ErrCheck` | 23514 |

```go
_, err = db.Exec(`INSERT INTO loans (tool_id, member_id, lent) VALUES ($1, $2, $3)`,
	99, 1, "2026-05-20")

switch {
case errors.Is(err, bytdb.ErrForeignKey):
	fmt.Println("no such tool or member")
case err != nil:
	log.Fatal(err)
}
```

```text
no such tool or member
```

## Try it yourself

Create a table `bookings` for reserving a tool in advance. A booking has a tool,
a member, a first day and a last day. The last day may not be before the first,
and one tool may not have two bookings that start on the same day.

<details markdown="1">
<summary>Answer</summary>

```sql
CREATE TABLE bookings (
    id        serial PRIMARY KEY,
    tool_id   int  NOT NULL REFERENCES tools,
    member_id int  NOT NULL REFERENCES members,
    first_day date NOT NULL,
    last_day  date NOT NULL,
    CHECK (last_day >= first_day),
    UNIQUE (tool_id, first_day)
);
INSERT INTO bookings (tool_id, member_id, first_day, last_day)
VALUES (8, 1, '2026-06-03', '2026-06-01');
```

```text
CREATE TABLE
Error: new row for relation "bookings" violates check constraint "bookings_check" (detail: Failing row contains (1, 8, 1, 2026-06-03, 2026-06-01)., table: bookings, constraint: bookings_check)
```

</details>

## Summary

- `CHECK` is a rule about one row, `UNIQUE` about a table, and `REFERENCES`
  about two.
- A foreign key guards both ends: no child without a parent, and no removing a
  parent that has children.
- `ON DELETE CASCADE` suits parts of a whole.
- Constraints can be added later. Existing rows are checked.

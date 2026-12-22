<!-- Generated from book/src/03-tables-and-types.md, which is the file to edit; then: cd book && go test -update -->

# 3. Tables and types

A table is a list of things of one kind. Each column says what we record about
a thing, and what sort of value that is. This chapter covers the types you will
use every day, and what happens when a value is missing.

## The everyday types

| Type | Holds | Example |
|---|---|---|
| `int` | whole numbers to about ±2 billion | `42` |
| `bigint` | whole numbers to about ±9 quintillion | `9000000000` |
| `numeric` | exact decimals, as many digits as you like | `19.99` |
| `float` | approximate decimals, for measurements | `0.333` |
| `text` | text of any length | `'Ladder'` |
| `varchar(n)` | text of at most `n` characters | `'EH1'` |
| `bool` | true or false | `true` |
| `date` | a calendar day | `'2026-03-02'` |
| `timestamp` | a day and a time | `'2026-03-02 09:30'` |
| `timestamptz` | an exact instant, with its time zone settled | `'2026-03-02 09:30+01'` |
| `uuid` | a 128-bit identifier | `'7b0e…'` |

There are more. `jsonb` and `text[]` have a chapter of their own (15), and so do
dates and times (14). This is enough to build with.

Here is a table that uses several:

```sql
CREATE TABLE tools (
    id       serial PRIMARY KEY,
    name     text,
    code     varchar(6),
    fee      numeric(6,2),
    electric bool,
    bought   date
);
INSERT INTO tools (name, code, fee, electric, bought)
VALUES ('Drill', 'DR-01', 5.5, true, '2024-06-30');
SELECT * FROM tools;
```

```text
CREATE TABLE
INSERT 0 1
┌────┬───────┬───────┬──────┬──────────┬────────────┐
│ id │ name  │ code  │ fee  │ electric │   bought   │
├────┼───────┼───────┼──────┼──────────┼────────────┤
│  1 │ Drill │ DR-01 │ 5.50 │ true     │ 2024-06-30 │
└────┴───────┴───────┴──────┴──────────┴────────────┘
```

`numeric(6,2)` means at most six digits, two of them after the point. We wrote
`5.5` and got back `5.50`, because a `numeric(6,2)` always has two decimal
places.

## Types are promises

bytdb holds you to the types you declare:

```sql
INSERT INTO tools (name, fee) VALUES ('Saw', 'cheap');
INSERT INTO tools (name, code) VALUES ('Saw', 'SAW-000001');
INSERT INTO tools (name, fee) VALUES ('Crane', 123456);
```

```text
Error: invalid input syntax for type numeric: "cheap"
Error: value too long for type character varying(6) (table: tools, column: code, op: insert, table: tools)
Error: numeric field overflow (detail: A field with precision 6, scale 2 must round to an absolute value less than 10^4., table: tools, column: fee, op: insert, table: tools)
```

None of those rows went in. The part in parentheses says where the trouble was:
which table, which column, and sometimes why. A database that refuses bad data is
doing you a favour, because the alternative is finding it later.

Text in quotes is converted when it makes sense. `'5.50'` in quotes would be
fine for `fee`, and dates are always written that way.

## Exact and approximate numbers

Try adding a tenth and two tenths, first as `numeric` and then as `float`:

```sql
SELECT 0.1 + 0.2 AS exact, 0.1::float + 0.2::float AS approximate;
```

```text
┌───────┬─────────────────────┐
│ exact │     approximate     │
├───────┼─────────────────────┤
│   0.3 │ 0.30000000000000004 │
└───────┴─────────────────────┘
```

A `float` stores the nearest binary fraction, and a tenth has no exact one. That
is fine for a temperature and wrong for a bill. Use `numeric` for anything
people will add up and check.

The `::` in that example is a **cast**. It converts a value to another type:

```sql
SELECT '42'::int + 1 AS a, 7.6::int AS b, 42::text || '!' AS c;
```

```text
┌────┬───┬─────┐
│ a  │ b │  c  │
├────┼───┼─────┤
│ 43 │ 8 │ 42! │
└────┴───┴─────┘
```

`||` joins text together.

One surprise worth meeting early is that dividing two whole numbers gives a
whole number:

```sql
SELECT 7 / 2 AS whole, 7 / 2.0 AS exact, 7 % 2 AS remainder;
```

```text
┌───────┬────────────────────┬───────────┐
│ whole │       exact        │ remainder │
├───────┼────────────────────┼───────────┤
│     3 │ 3.5000000000000000 │         1 │
└───────┴────────────────────┴───────────┘
```

## NULL: the value that is not there

Leave a column out of an `INSERT` and it holds `NULL`:

```sql
INSERT INTO tools (name) VALUES ('Mystery box');
SELECT name, fee, electric FROM tools;
```

```text
INSERT 0 1
┌─────────────┬──────┬──────────┐
│    name     │ fee  │ electric │
├─────────────┼──────┼──────────┤
│ Drill       │ 5.50 │ true     │
│ Mystery box │ NULL │ NULL     │
└─────────────┴──────┴──────────┘
```

`NULL` means "unknown" or "does not apply". It is not zero, and it is not an
empty string. We do not know what the mystery box costs.

If you do not want a column to be unknown, say so with `NOT NULL`:

```sql
CREATE TABLE members (
    id   serial PRIMARY KEY,
    name text NOT NULL
);
INSERT INTO members (name) VALUES (NULL);
```

```text
CREATE TABLE
Error: null value in column "name" of relation "members" violates not-null constraint (detail: Failing row contains (1, null)., table: members, column: name, op: insert, table: members)
```

It is a good habit to write `NOT NULL` on every column unless you can say what a
missing value would mean.

## Defaults

A default fills in for a column you leave out:

```sql
CREATE TABLE notes (
    id      serial PRIMARY KEY,
    body    text NOT NULL,
    status  text NOT NULL DEFAULT 'open',
    urgent  bool NOT NULL DEFAULT false,
    written timestamptz NOT NULL DEFAULT now()
);
INSERT INTO notes (body) VALUES ('Drill needs a new bit');
SELECT body, status, urgent, written IS NOT NULL AS has_time FROM notes;
```

```text
CREATE TABLE
INSERT 0 1
┌───────────────────────┬────────┬────────┬──────────┐
│         body          │ status │ urgent │ has_time │
├───────────────────────┼────────┼────────┼──────────┤
│ Drill needs a new bit │ open   │ false  │ true     │
└───────────────────────┴────────┴────────┴──────────┘
```

`now()` is the current time. bytdb accepts constants as defaults, plus a short
list of functions: `now()`, `current_date` and `gen_random_uuid()`.

## Every table has a primary key

The primary key is how a row is told apart from every other. Postgres lets you
create a table without one. bytdb does not:

```sql
CREATE TABLE loose (a int, b int);
```

```text
Error: a primary key is required (table: loose)
```

The reason is physical. bytdb stores rows sorted by primary key, so a row
without a key has nowhere to go. If nothing in your data is a natural key, use
`id serial PRIMARY KEY`. Chapter 9 covers the alternatives.

## Names

Unquoted names are folded to lower case, so `Tools`, `TOOLS` and `tools` are the
same table. Double quotes keep a name exactly as written, and then you must
quote it every time:

```sql
SELECT 1 AS Fee, 2 AS "Fee";
```

```text
┌─────┬─────┐
│ fee │ Fee │
├─────┼─────┤
│   1 │   2 │
└─────┴─────┘
```

Most people stick to lower case with underscores and never need the quotes.
Remember that single quotes are for text and double quotes are for names.

## Changing your mind

`DROP TABLE` removes a table and everything in it. There is no undo.

```sql
DROP TABLE notes;
DROP TABLE IF EXISTS notes;
SELECT * FROM notes;
```

```text
DROP TABLE
NOTICE:  table "notes" does not exist, skipping
DROP TABLE
Error: relation "notes" does not exist (table: notes)
```

Adding `IF EXISTS` turns "it is not there" from an error into a remark, which is
useful in scripts. To change a table without dropping it, see chapter 19.

## Try it yourself

Design a table `repairs` for the shed. Each repair has a description that must
be present, a cost that may be unknown, and a date that defaults to today. Add
one repair, giving only the description.

<details markdown="1">
<summary>Answer</summary>

```sql
CREATE TABLE repairs (
    id   serial PRIMARY KEY,
    what text NOT NULL,
    cost numeric(8,2),
    day  date NOT NULL DEFAULT current_date
);
INSERT INTO repairs (what) VALUES ('Ladder: replaced a rung');
SELECT id, what, cost, day = current_date AS is_today FROM repairs;
```

```text
CREATE TABLE
INSERT 0 1
┌────┬─────────────────────────┬──────┬──────────┐
│ id │          what           │ cost │ is_today │
├────┼─────────────────────────┼──────┼──────────┤
│  1 │ Ladder: replaced a rung │ NULL │ true     │
└────┴─────────────────────────┴──────┴──────────┘
```

</details>

## Summary

- Every column has a type, and bytdb enforces it.
- Use `numeric` for money and `float` for measurements.
- `NULL` means unknown. `NOT NULL` forbids it.
- `DEFAULT` fills in columns you leave out.
- Every table needs a primary key.

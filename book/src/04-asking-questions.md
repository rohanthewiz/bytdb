<!-- seed -->
# 4. Asking questions

`SELECT` is the statement you will write most. This chapter builds one up, a
clause at a time.

## Load the tool shed

From here on we use a slightly larger data set: five members, eight tools and
ten loans. It is in [`toolshed.sql`](toolshed.sql), next to this chapter.
Download it, then load it into a new file:

```sh
bytdb shed.db < toolshed.sql
```

Most chapters start from a fresh copy, so feel free to break things.

```sql run
SELECT * FROM tools;
```

## Choosing columns

List the columns you want, in the order you want them. You can also compute new
ones, and name them with `AS`:

```sql run
SELECT name, fee, fee * 7 AS per_week FROM tools;
```

`SELECT *` is good for looking around. In a program, list the columns: the code
then keeps working when somebody adds one.

## Choosing rows

`WHERE` keeps the rows for which a condition is true.

```sql run
SELECT name, fee FROM tools WHERE category = 'power';
```

Conditions compare with `=`, `<>` (not equal), `<`, `<=`, `>` and `>=`. Join them
with `AND` and `OR`, and turn one around with `NOT`:

```sql run
SELECT name, category, fee
FROM tools
WHERE (category = 'power' OR category = 'garden') AND fee < 6;
```

The parentheses matter. `AND` binds tighter than `OR`, so without them this
would mean "power tools at any price, or garden tools under 6".

Some conditions come up so often that they have a short form:

```sql run
SELECT name FROM tools WHERE category IN ('hand', 'access');
SELECT name, fee FROM tools WHERE fee BETWEEN 3 AND 6;
```

`BETWEEN` includes both ends.

## Matching text

`LIKE` matches a pattern, in which `%` stands for any run of characters and `_`
for exactly one:

```sql run
SELECT name FROM tools WHERE name LIKE 'H%';
SELECT name FROM tools WHERE name LIKE '%saw';
SELECT name FROM tools WHERE name ILIKE '%LEVEL%';
```

`LIKE` cares about capital letters. `ILIKE` does not. For anything fancier, `~`
matches a regular expression. This one finds names that end in either word:

```sql run
SELECT name FROM tools WHERE name ~ '(saw|cutter)$';
```

## Sorting

Without `ORDER BY`, a database may return rows in any order it likes. If the
order matters, ask for it:

```sql run
SELECT name, category, fee FROM tools ORDER BY category, fee DESC;
```

That sorts by category, and within a category by fee, largest first. `DESC` is
descending. `ASC`, the default, is ascending.

`LIMIT` keeps the first few rows, and `OFFSET` skips some:

```sql run
SELECT name, fee FROM tools ORDER BY fee DESC LIMIT 3;
SELECT name, fee FROM tools ORDER BY fee DESC LIMIT 3 OFFSET 3;
```

Those are pages one and two of a price list. Always pair `LIMIT` with
`ORDER BY`. "The first three" means nothing until you say first by what.

## Asking about NULL

Two of the loans are still out, so their `returned` date is `NULL`. The obvious
way to find them does not work:

```sql run
SELECT id, lent FROM loans WHERE returned = NULL;
```

No rows. `NULL` means unknown, and "is this unknown date equal to that unknown
date?" has no answer. The result of the comparison is `NULL` too, and `WHERE`
keeps a row only when the condition is *true*. There is a separate test:

```sql run
SELECT id, tool_id, lent FROM loans WHERE returned IS NULL;
```

The opposite is `IS NOT NULL`. Watch for the same effect with `<>`. Dev has no
email address, and disappears here:

```sql run
SELECT name, email FROM members WHERE email <> 'ada@example.com';
```

Is Dev's address different from Ada's? Unknown, so the row is dropped. When you
want `NULL` treated as an ordinary value, use `IS DISTINCT FROM`:

```sql run
SELECT name, email FROM members WHERE email IS DISTINCT FROM 'ada@example.com';
```

To show something in place of `NULL`, use `coalesce`, which returns its first
argument that is not `NULL`:

```sql run
SELECT name, coalesce(email, '(no email)') AS contact FROM members;
```

## Deciding inside a query

`CASE` picks a value by testing conditions in order:

```sql run
SELECT name, fee,
       CASE WHEN fee < 2 THEN 'cheap'
            WHEN fee < 6 THEN 'fair'
            ELSE 'dear'
       END AS verdict
FROM tools
ORDER BY fee;
```

## Useful functions

bytdb has several hundred functions, with the names and behaviour they have in
Postgres. Some you will reach for early:

```sql run
SELECT upper('drill') AS a, length('drill') AS b,
       replace('hand saw', ' ', '-') AS c, left('Ladder', 3) AS d;
SELECT round(7.256, 2) AS a, ceil(7.2) AS b, abs(-3) AS c, greatest(4, 9, 2) AS d;
```

As you can see, a `SELECT` does not need a table. It makes a good calculator.

## Removing duplicates

`DISTINCT` drops repeated rows from the result:

```sql run
SELECT DISTINCT category FROM tools ORDER BY category;
```

## The order things happen

It helps to know the order in which bytdb works through a `SELECT`, because it
is not the order you write it in:

```mermaid
flowchart LR
    F[FROM] --> W[WHERE] --> S["SELECT<br/>compute columns"] --> D[DISTINCT] --> O[ORDER BY] --> L["LIMIT / OFFSET"]
```

`WHERE` runs before the select list is computed, so it cannot see the names you
give there:

```sql run
SELECT name, fee * 7 AS per_week FROM tools WHERE per_week > 40;
SELECT name, fee * 7 AS per_week FROM tools WHERE fee * 7 > 40 ORDER BY per_week;
```

`ORDER BY` runs later, so it can.

## Try it yourself

1. List the names of members who joined in 2026, newest first.
2. Which loans began in April 2026?
3. Show every tool with its fee, writing `free` where a fee is zero and the fee
   as text otherwise.

<details markdown="1">
<summary>Answers</summary>

```sql run
SELECT name, joined FROM members WHERE joined >= '2026-01-01' ORDER BY joined DESC;
SELECT id, lent FROM loans WHERE lent BETWEEN '2026-04-01' AND '2026-04-30';
SELECT name, CASE WHEN fee = 0 THEN 'free' ELSE fee::text END AS price FROM tools;
```

</details>

## Summary

- `SELECT` columns `FROM` a table `WHERE` a condition holds, `ORDER BY` something,
  `LIMIT` some number.
- Nothing equals `NULL`, not even `NULL`. Use `IS NULL` and `IS DISTINCT FROM`.
- Without `ORDER BY` there is no order you can rely on.

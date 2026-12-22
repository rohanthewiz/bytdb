<!-- Generated from book/src/11-summing-up.md, which is the file to edit; then: cd book && go test -update -->

# 11. Summing up

So far each row of a result has come from a row of a table. This chapter boils
many rows down to a few: counts, totals and averages.

## Aggregates

An **aggregate** function takes a column of values and gives back one:

```sql
SELECT count(*) AS tools, min(fee), max(fee), sum(fee), round(avg(fee), 2) AS avg
FROM tools;
```

```text
┌───────┬──────┬──────┬───────┬──────┐
│ tools │ min  │ max  │  sum  │ avg  │
├───────┼──────┼──────┼───────┼──────┤
│     8 │ 1.00 │ 8.00 │ 36.25 │ 4.53 │
└───────┴──────┴──────┴───────┴──────┘
```

`count(*)` counts rows. `count(column)` counts the rows where that column is not
`NULL`, which is a handy difference:

```sql
SELECT count(*) AS loans, count(returned) AS came_back FROM loans;
```

```text
┌───────┬───────────┐
│ loans │ came_back │
├───────┼───────────┤
│    10 │         8 │
└───────┴───────────┘
```

The other aggregates skip `NULL`s as well. `count(DISTINCT …)` counts different
values:

```sql
SELECT count(DISTINCT member_id) AS borrowers FROM loans;
```

```text
┌───────────┐
│ borrowers │
├───────────┤
│         4 │
└───────────┘
```

## GROUP BY

`GROUP BY` sorts the rows into piles and works out the aggregates for each pile:

```sql
SELECT category, count(*) AS tools, avg(fee)::numeric(6,2) AS average_fee
FROM tools
GROUP BY category
ORDER BY category;
```

```text
┌──────────┬───────┬─────────────┐
│ category │ tools │ average_fee │
├──────────┼───────┼─────────────┤
│ access   │     1 │        4.00 │
│ garden   │     2 │        4.50 │
│ hand     │     2 │        1.25 │
│ power    │     3 │        6.92 │
└──────────┴───────┴─────────────┘
```

You get one row per category. That leads to a rule: everything in the select list
must be either something you grouped by or an aggregate. A category has several
names in it, so asking for `name` makes no sense, and bytdb says so:

```sql
SELECT category, name, count(*) FROM tools GROUP BY category;
```

```text
Error: column "tools.name" must appear in the GROUP BY clause or be used in an aggregate function
```

## Grouping across a join

Join first, then group. How often has each tool been lent?

```sql
SELECT t.name, count(l.id) AS times
FROM tools t
LEFT JOIN loans l ON l.tool_id = t.id
GROUP BY t.id
ORDER BY times DESC, t.name;
```

```text
┌───────────────┬───────┐
│     name      │ times │
├───────────────┼───────┤
│ Drill         │     4 │
│ Ladder        │     2 │
│ Circular saw  │     1 │
│ Hammer        │     1 │
│ Hedge trimmer │     1 │
│ Wheelbarrow   │     1 │
│ Spirit level  │     0 │
│ Tile cutter   │     0 │
└───────────────┴───────┘
```

Two details are doing quiet work here.

- We wrote `count(l.id)`, not `count(*)`. A tool that was never lent still gets a
  row from the `LEFT JOIN`, with `NULL` for the loan. `count(*)` would count that
  row and report 1.
- We grouped by `t.id` but selected `t.name`. That is allowed because `id` is the
  primary key, so each group has exactly one name.

## Grouping by something computed

You can group by any expression. Here are loans per month:

```sql
SELECT to_char(lent, 'YYYY-MM') AS month, count(*) AS loans
FROM loans
GROUP BY month
ORDER BY month;
```

```text
┌─────────┬───────┐
│  month  │ loans │
├─────────┼───────┤
│ 2026-03 │     4 │
│ 2026-04 │     3 │
│ 2026-05 │     3 │
└─────────┴───────┘
```

## HAVING: choosing groups

`WHERE` picks rows before they are grouped. `HAVING` picks groups afterwards, so
it may use aggregates:

```sql
SELECT m.name, count(*) AS loans
FROM loans l JOIN members m ON m.id = l.member_id
WHERE l.lent >= '2026-04-01'
GROUP BY m.id
HAVING count(*) >= 2
ORDER BY m.name;
```

```text
┌──────┬───────┐
│ name │ loans │
├──────┼───────┤
│ Ben  │     2 │
│ Dev  │     2 │
└──────┴───────┘
```

In words: among loans since April, which members had two or more?

The full order of events is now:

```mermaid
flowchart LR
    F[FROM / JOIN] --> W[WHERE] --> G[GROUP BY] --> H[HAVING] --> S[SELECT] --> D[DISTINCT] --> O[ORDER BY] --> L[LIMIT]
```

## Several counts in one pass

`FILTER` feeds an aggregate only some of the rows. That lets one query answer
several questions:

```sql
SELECT t.category,
       count(*)                                    AS loans,
       count(*) FILTER (WHERE l.returned IS NULL)  AS still_out,
       sum(l.returned - l.lent)                    AS days
FROM loans l JOIN tools t ON t.id = l.tool_id
GROUP BY t.category
ORDER BY t.category;
```

```text
┌──────────┬───────┬───────────┬──────┐
│ category │ loans │ still_out │ days │
├──────────┼───────┼───────────┼──────┤
│ access   │     2 │         0 │    2 │
│ garden   │     2 │         0 │    5 │
│ hand     │     1 │         0 │    7 │
│ power    │     5 │         2 │    6 │
└──────────┴───────┴───────────┴──────┘
```

## Gathering values

`string_agg` joins text together, and `array_agg` collects values into an array:

```sql
SELECT category, string_agg(name, ', ' ORDER BY name) AS tools
FROM tools
GROUP BY category
ORDER BY category;
```

```text
┌──────────┬──────────────────────────────────┐
│ category │              tools               │
├──────────┼──────────────────────────────────┤
│ access   │ Ladder                           │
│ garden   │ Hedge trimmer, Wheelbarrow       │
│ hand     │ Hammer, Spirit level             │
│ power    │ Circular saw, Drill, Tile cutter │
└──────────┴──────────────────────────────────┘
```

The `ORDER BY` inside the call sets the order of the names. For yes-or-no
questions there are `bool_and` and `bool_or`:

```sql
SELECT member_id, bool_and(returned IS NOT NULL) AS all_back
FROM loans GROUP BY member_id ORDER BY member_id;
```

```text
┌───────────┬──────────┐
│ member_id │ all_back │
├───────────┼──────────┤
│         1 │ true     │
│         2 │ true     │
│         3 │ false    │
│         4 │ false    │
└───────────┴──────────┘
```

## When there are no rows

An aggregate over nothing still returns a row. The count is 0, and everything
else is `NULL`:

```sql
SELECT count(*), sum(fee), coalesce(sum(fee), 0) AS total
FROM tools WHERE category = 'boats';
```

```text
┌───────┬──────┬───────┐
│ count │ sum  │ total │
├───────┼──────┼───────┤
│     0 │ NULL │     0 │
└───────┴──────┴───────┘
```

`coalesce` is the usual cure when you want a zero.

## Try it yourself

1. How much has the shed earned from each member? Count only loans that are back,
   and charge the tool's fee for each day.
2. Which categories have an average fee above 4?

<details markdown="1">
<summary>Answers</summary>

```sql
SELECT m.name, sum((l.returned - l.lent) * t.fee) AS earned
FROM loans l
JOIN tools t   ON t.id = l.tool_id
JOIN members m ON m.id = l.member_id
WHERE l.returned IS NOT NULL
GROUP BY m.id
ORDER BY earned DESC;

SELECT category FROM tools GROUP BY category HAVING avg(fee) > 4;
```

```text
┌───────┬────────┐
│ name  │ earned │
├───────┼────────┤
│ Ben   │  32.50 │
│ Ada   │  22.00 │
│ Dev   │   6.00 │
│ Chloe │   5.50 │
└───────┴────────┘
┌──────────┐
│ category │
├──────────┤
│ garden   │
│ power    │
└──────────┘
```

</details>

## Summary

- Aggregates turn many values into one, and skip `NULL`s.
- `GROUP BY` gives one row per group. Select only grouped columns and aggregates.
- `WHERE` filters rows, `HAVING` filters groups, `FILTER` filters one aggregate.

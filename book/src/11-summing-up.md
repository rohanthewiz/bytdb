<!-- seed -->
# 11. Summing up

So far each row of a result has come from a row of a table. This chapter boils
many rows down to a few: counts, totals and averages.

## Aggregates

An **aggregate** function takes a column of values and gives back one:

```sql run
SELECT count(*) AS tools, min(fee), max(fee), sum(fee), round(avg(fee), 2) AS avg
FROM tools;
```

`count(*)` counts rows. `count(column)` counts the rows where that column is not
`NULL`, which is a handy difference:

```sql run
SELECT count(*) AS loans, count(returned) AS came_back FROM loans;
```

The other aggregates skip `NULL`s as well. `count(DISTINCT …)` counts different
values:

```sql run
SELECT count(DISTINCT member_id) AS borrowers FROM loans;
```

## GROUP BY

`GROUP BY` sorts the rows into piles and works out the aggregates for each pile:

```sql run
SELECT category, count(*) AS tools, avg(fee)::numeric(6,2) AS average_fee
FROM tools
GROUP BY category
ORDER BY category;
```

You get one row per category. That leads to a rule: everything in the select list
must be either something you grouped by or an aggregate. A category has several
names in it, so asking for `name` makes no sense, and bytdb says so:

```sql run
SELECT category, name, count(*) FROM tools GROUP BY category;
```

## Grouping across a join

Join first, then group. How often has each tool been lent?

```sql run
SELECT t.name, count(l.id) AS times
FROM tools t
LEFT JOIN loans l ON l.tool_id = t.id
GROUP BY t.id
ORDER BY times DESC, t.name;
```

Two details are doing quiet work here.

- We wrote `count(l.id)`, not `count(*)`. A tool that was never lent still gets a
  row from the `LEFT JOIN`, with `NULL` for the loan. `count(*)` would count that
  row and report 1.
- We grouped by `t.id` but selected `t.name`. That is allowed because `id` is the
  primary key, so each group has exactly one name.

## Grouping by something computed

You can group by any expression. Here are loans per month:

```sql run
SELECT to_char(lent, 'YYYY-MM') AS month, count(*) AS loans
FROM loans
GROUP BY month
ORDER BY month;
```

## HAVING: choosing groups

`WHERE` picks rows before they are grouped. `HAVING` picks groups afterwards, so
it may use aggregates:

```sql run
SELECT m.name, count(*) AS loans
FROM loans l JOIN members m ON m.id = l.member_id
WHERE l.lent >= '2026-04-01'
GROUP BY m.id
HAVING count(*) >= 2
ORDER BY m.name;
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

```sql run
SELECT t.category,
       count(*)                                    AS loans,
       count(*) FILTER (WHERE l.returned IS NULL)  AS still_out,
       sum(l.returned - l.lent)                    AS days
FROM loans l JOIN tools t ON t.id = l.tool_id
GROUP BY t.category
ORDER BY t.category;
```

## Gathering values

`string_agg` joins text together, and `array_agg` collects values into an array:

```sql run
SELECT category, string_agg(name, ', ' ORDER BY name) AS tools
FROM tools
GROUP BY category
ORDER BY category;
```

The `ORDER BY` inside the call sets the order of the names. For yes-or-no
questions there are `bool_and` and `bool_or`:

```sql run
SELECT member_id, bool_and(returned IS NOT NULL) AS all_back
FROM loans GROUP BY member_id ORDER BY member_id;
```

## When there are no rows

An aggregate over nothing still returns a row. The count is 0, and everything
else is `NULL`:

```sql run
SELECT count(*), sum(fee), coalesce(sum(fee), 0) AS total
FROM tools WHERE category = 'boats';
```

`coalesce` is the usual cure when you want a zero.

## Try it yourself

1. How much has the shed earned from each member? Count only loans that are back,
   and charge the tool's fee for each day.
2. Which categories have an average fee above 4?

<details markdown="1">
<summary>Answers</summary>

```sql run
SELECT m.name, sum((l.returned - l.lent) * t.fee) AS earned
FROM loans l
JOIN tools t   ON t.id = l.tool_id
JOIN members m ON m.id = l.member_id
WHERE l.returned IS NOT NULL
GROUP BY m.id
ORDER BY earned DESC;

SELECT category FROM tools GROUP BY category HAVING avg(fee) > 4;
```

</details>

## Summary

- Aggregates turn many values into one, and skip `NULL`s.
- `GROUP BY` gives one row per group. Select only grouped columns and aggregates.
- `WHERE` filters rows, `HAVING` filters groups, `FILTER` filters one aggregate.

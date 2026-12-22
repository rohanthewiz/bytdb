<!-- seed -->
# 12. Queries inside queries

A query produces a table, so you can use one wherever a table or a value will do.
This is how large questions are built out of small ones.

## A query as a value

Which tools cost more than average? You need the average first:

```sql run
SELECT name, fee FROM tools
WHERE fee > (SELECT avg(fee) FROM tools)
ORDER BY fee;
```

The part in parentheses is a **subquery**. This one gives a single value, and
bytdb works it out once, not once per tool.

## A query as a list

```sql run
SELECT name FROM members
WHERE id IN (SELECT member_id FROM loans WHERE returned IS NULL);
```

To ask the opposite, prefer `NOT EXISTS` to `NOT IN`. If the list contains a
`NULL`, `NOT IN` matches nothing at all, because bytdb cannot rule out that the
unknown value is the one you are testing:

```sql run
SELECT count(*) FROM members WHERE id NOT IN (SELECT 1 UNION SELECT NULL);
```

## EXISTS: is there at least one?

```sql run
SELECT m.name FROM members m
WHERE NOT EXISTS (SELECT 1 FROM loans l WHERE l.member_id = m.id);
```

The subquery mentions `m.id`, which belongs to the outer query. It is a
**correlated** subquery, and in principle it runs once for each member. What it
selects does not matter, only whether it finds a row. `SELECT 1` is a custom.

## A query as a table

Give a subquery a name, and you can select from it:

```sql run
SELECT max(times) AS most, min(times) AS fewest
FROM (SELECT tool_id, count(*) AS times FROM loans GROUP BY tool_id) AS counts;
```

We needed this because one aggregate cannot go straight inside another.

## WITH: naming the steps

Nested parentheses are hard to read. `WITH` lets you name each step and then use
the names, from top to bottom:

```sql run
WITH costs AS (
    SELECT l.member_id, (l.returned - l.lent) * t.fee AS cost
    FROM loans l JOIN tools t ON t.id = l.tool_id
    WHERE l.returned IS NOT NULL
),
totals AS (
    SELECT member_id, sum(cost) AS total FROM costs GROUP BY member_id
)
SELECT m.name, totals.total
FROM totals JOIN members m ON m.id = totals.member_id
WHERE totals.total > 10
ORDER BY totals.total DESC;
```

Each step is a small query you can test alone. These are known as **common table
expressions**, or CTEs. bytdb computes each one once and keeps its rows in memory
for the rest of the statement.

bytdb does not support `WITH RECURSIVE`, nor `INSERT`, `UPDATE` or `DELETE`
inside a `WITH`.

## Views: naming a query for good

A **view** is a query stored under a name:

```sql run
CREATE VIEW loans_out AS
    SELECT l.id, m.name AS member, t.name AS tool, l.lent
    FROM loans l
    JOIN members m ON m.id = l.member_id
    JOIN tools t   ON t.id = l.tool_id
    WHERE l.returned IS NULL;

SELECT * FROM loans_out;
```

The view holds no rows of its own. Each time you use it, the query runs, so it is
always up to date:

```sql run
UPDATE loans SET returned = '2026-05-20' WHERE id = 9;
SELECT member, tool FROM loans_out;
```

You cannot write to a view, only read from it. And bytdb works out the whole view
before applying your `WHERE`, so a view over a very large table is not a cheap
way to fetch one row.

## Stacking results: UNION and friends

`UNION` puts one result under another. Both must have the same number of columns:

```sql run
SELECT name, 'member' AS kind FROM members WHERE name < 'C'
UNION
SELECT name, 'tool' FROM tools WHERE name < 'E'
ORDER BY name;
```

| Operator | Keeps |
|---|---|
| `UNION` | rows in either, without repeats |
| `UNION ALL` | rows in either, repeats included (and faster) |
| `INTERSECT` | rows in both |
| `EXCEPT` | rows in the first but not the second |

```sql run
SELECT tool_id FROM loans WHERE lent < '2026-04-01'
EXCEPT
SELECT tool_id FROM loans WHERE lent >= '2026-04-01';
```

Tool 1, the hammer, was lent in March and not since.

## LATERAL: the last loan of each tool

A subquery in `FROM` normally cannot see the other tables there. Add `LATERAL`,
and it can use the ones to its left. It then runs once for each of their rows,
which suits questions of the form "the latest N for each":

```sql run
SELECT t.name, last.lent, last.returned
FROM tools t
LEFT JOIN LATERAL (
    SELECT lent, returned FROM loans
    WHERE loans.tool_id = t.id
    ORDER BY lent DESC
    LIMIT 1
) AS last ON true
ORDER BY t.id;
```

`ON true` is there because the matching has already been done inside.

## Making rows from nothing

`generate_series` produces a run of numbers or dates, and works like a table.
It fills gaps that your data leaves. Here are the loans on each day of a week,
including the days with none:

```sql run
SELECT d::date AS day, count(l.id) AS loans
FROM generate_series('2026-05-08'::timestamp, '2026-05-14', '1 day') AS d
LEFT JOIN loans l ON l.lent = d::date
GROUP BY d
ORDER BY d;
```

## Try it yourself

1. List tools whose fee is above the average *for their own category*.
2. Make a view `tool_status` that shows every tool with `in` or `out`.

<details markdown="1">
<summary>Answers</summary>

```sql run
SELECT t.name, t.category, t.fee FROM tools t
WHERE t.fee > (SELECT avg(fee) FROM tools WHERE category = t.category)
ORDER BY t.name;

CREATE VIEW tool_status AS
    SELECT t.name,
           CASE WHEN EXISTS (SELECT 1 FROM loans l
                             WHERE l.tool_id = t.id AND l.returned IS NULL)
                THEN 'out' ELSE 'in' END AS status
    FROM tools t;
SELECT * FROM tool_status WHERE status = 'out';
```

</details>

## Summary

- A subquery can stand in for a value, a list or a table.
- `EXISTS` and `NOT EXISTS` ask whether any row matches. Avoid `NOT IN` where
  `NULL` is possible.
- `WITH` names the steps of one statement. A view names a query for good.
- `LATERAL` runs a subquery once per row of what is on its left.

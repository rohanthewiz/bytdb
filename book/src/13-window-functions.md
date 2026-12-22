<!-- seed -->
# 13. Window functions

`GROUP BY` gives you totals but loses the rows. Sometimes you want both: each row,
and how it compares with the others. That is what window functions are for.

## A total beside every row

```sql run
SELECT name, category, fee, max(fee) OVER (PARTITION BY category) AS dearest
FROM tools
ORDER BY category, fee;
```

All eight rows are still there. `max(fee)` was worked out over a **window**, the
set of rows related to the current one. `PARTITION BY category` says that related
means "same category".

An empty `OVER ()` makes the window the whole result:

```sql run
SELECT name, fee, round(100 * fee / sum(fee) OVER (), 1) AS percent
FROM tools
ORDER BY fee DESC
LIMIT 3;
```

## Numbering and ranking

With `ORDER BY` inside `OVER`, rows in a window have a position:

```sql run
SELECT category, name, fee,
       row_number() OVER (PARTITION BY category ORDER BY fee DESC) AS n
FROM tools
ORDER BY category, n;
```

This solves a common puzzle, the top one (or two, or three) of each group. A
window function cannot be used in `WHERE`, so wrap the query and filter outside:

```sql run
SELECT category, name, fee
FROM (
    SELECT *, row_number() OVER (PARTITION BY category ORDER BY fee DESC) AS n
    FROM tools
) AS ranked
WHERE n = 1
ORDER BY category;
```

`rank` and `dense_rank` differ from `row_number` in how they treat ties:

```sql run
SELECT member_id, count(*) AS loans,
       row_number() OVER (ORDER BY count(*) DESC, member_id) AS row_number,
       rank()       OVER (ORDER BY count(*) DESC)            AS rank,
       dense_rank() OVER (ORDER BY count(*) DESC)            AS dense_rank
FROM loans
GROUP BY member_id
ORDER BY row_number;
```

Members with the same count share a `rank`. After a tie, `rank` skips numbers and
`dense_rank` does not. The example also shows that windows are worked out after
grouping, so they can use the group's aggregates.

## Looking at the neighbours

`lag` reads the row before, and `lead` the row after. How long did the drill sit
idle between loans?

```sql run
SELECT lent, returned,
       lag(returned) OVER (ORDER BY lent)        AS previous_return,
       lent - lag(returned) OVER (ORDER BY lent) AS idle_days
FROM loans
WHERE tool_id = 3
ORDER BY lent;
```

The first loan has nothing before it, so `lag` is `NULL`.

## Running totals

When a window has an `ORDER BY`, an aggregate covers the rows from the start up to
the current one. That makes a running total:

```sql run
SELECT id, lent, count(*) OVER (ORDER BY lent) AS loans_so_far
FROM loans
WHERE lent < '2026-04-15'
ORDER BY lent;
```

## Choosing the frame

The part of the window an aggregate looks at is called the **frame**, and you can
set it. This averages each fee with its neighbours on either side:

```sql run
SELECT id, fee,
       avg(fee) OVER (ORDER BY id
                      ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)::numeric(6,2) AS smoothed
FROM tools
ORDER BY id;
```

A frame can also be measured in time. This counts the loans in the thirty days up
to and including each one:

```sql run
SELECT lent,
       count(*) OVER (ORDER BY lent
                      RANGE BETWEEN '30 days' PRECEDING AND CURRENT ROW) AS last_30_days
FROM loans
ORDER BY lent;
```

One trap is worth knowing. `last_value` looks only as far as its frame, and by
default the frame ends at the current row. To see the true last value, extend it:

```sql run
SELECT name, fee,
       last_value(name) OVER (ORDER BY fee) AS surprise,
       last_value(name) OVER (ORDER BY fee ROWS BETWEEN UNBOUNDED PRECEDING
                                           AND UNBOUNDED FOLLOWING) AS intended
FROM tools
WHERE category = 'power'
ORDER BY fee;
```

## Naming a window

If several functions share a window, define it once:

```sql run
SELECT name, fee,
       rank() OVER w AS rank,
       fee - lag(fee) OVER w AS step
FROM tools
WHERE category = 'power'
WINDOW w AS (ORDER BY fee)
ORDER BY fee;
```

## Try it yourself

For each member, show every loan with its position in their own history: their
first loan is 1, their second is 2, and so on.

<details markdown="1">
<summary>Answer</summary>

```sql run
SELECT m.name, l.lent, row_number() OVER (PARTITION BY m.id ORDER BY l.lent) AS nth
FROM loans l JOIN members m ON m.id = l.member_id
ORDER BY m.name, nth;
```

</details>

## Summary

- `OVER` keeps the rows and adds a value worked out from the related ones.
- `PARTITION BY` says which rows are related, and `ORDER BY` puts them in order.
- `row_number`, `rank`, `lag`, `lead` and running totals cover most needs.
- To filter on a window function, wrap the query.

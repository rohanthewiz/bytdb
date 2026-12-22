<!-- Generated from book/src/13-window-functions.md, which is the file to edit; then: cd book && go test -update -->

# 13. Window functions

`GROUP BY` gives you totals but loses the rows. Sometimes you want both: each row,
and how it compares with the others. That is what window functions are for.

## A total beside every row

```sql
SELECT name, category, fee, max(fee) OVER (PARTITION BY category) AS dearest
FROM tools
ORDER BY category, fee;
```

```text
┌───────────────┬──────────┬──────┬─────────┐
│     name      │ category │ fee  │ dearest │
├───────────────┼──────────┼──────┼─────────┤
│ Ladder        │ access   │ 4.00 │    4.00 │
│ Wheelbarrow   │ garden   │ 3.00 │    6.00 │
│ Hedge trimmer │ garden   │ 6.00 │    6.00 │
│ Hammer        │ hand     │ 1.00 │    1.50 │
│ Spirit level  │ hand     │ 1.50 │    1.50 │
│ Drill         │ power    │ 5.50 │    8.00 │
│ Circular saw  │ power    │ 7.25 │    8.00 │
│ Tile cutter   │ power    │ 8.00 │    8.00 │
└───────────────┴──────────┴──────┴─────────┘
```

All eight rows are still there. `max(fee)` was worked out over a **window**, the
set of rows related to the current one. `PARTITION BY category` says that related
means "same category".

An empty `OVER ()` makes the window the whole result:

```sql
SELECT name, fee, round(100 * fee / sum(fee) OVER (), 1) AS percent
FROM tools
ORDER BY fee DESC
LIMIT 3;
```

```text
┌───────────────┬──────┬─────────┐
│     name      │ fee  │ percent │
├───────────────┼──────┼─────────┤
│ Tile cutter   │ 8.00 │    22.1 │
│ Circular saw  │ 7.25 │    20.0 │
│ Hedge trimmer │ 6.00 │    16.6 │
└───────────────┴──────┴─────────┘
```

## Numbering and ranking

With `ORDER BY` inside `OVER`, rows in a window have a position:

```sql
SELECT category, name, fee,
       row_number() OVER (PARTITION BY category ORDER BY fee DESC) AS n
FROM tools
ORDER BY category, n;
```

```text
┌──────────┬───────────────┬──────┬───┐
│ category │     name      │ fee  │ n │
├──────────┼───────────────┼──────┼───┤
│ access   │ Ladder        │ 4.00 │ 1 │
│ garden   │ Hedge trimmer │ 6.00 │ 1 │
│ garden   │ Wheelbarrow   │ 3.00 │ 2 │
│ hand     │ Spirit level  │ 1.50 │ 1 │
│ hand     │ Hammer        │ 1.00 │ 2 │
│ power    │ Tile cutter   │ 8.00 │ 1 │
│ power    │ Circular saw  │ 7.25 │ 2 │
│ power    │ Drill         │ 5.50 │ 3 │
└──────────┴───────────────┴──────┴───┘
```

This solves a common puzzle, the top one (or two, or three) of each group. A
window function cannot be used in `WHERE`, so wrap the query and filter outside:

```sql
SELECT category, name, fee
FROM (
    SELECT *, row_number() OVER (PARTITION BY category ORDER BY fee DESC) AS n
    FROM tools
) AS ranked
WHERE n = 1
ORDER BY category;
```

```text
┌──────────┬───────────────┬──────┐
│ category │     name      │ fee  │
├──────────┼───────────────┼──────┤
│ access   │ Ladder        │ 4.00 │
│ garden   │ Hedge trimmer │ 6.00 │
│ hand     │ Spirit level  │ 1.50 │
│ power    │ Tile cutter   │ 8.00 │
└──────────┴───────────────┴──────┘
```

`rank` and `dense_rank` differ from `row_number` in how they treat ties:

```sql
SELECT member_id, count(*) AS loans,
       row_number() OVER (ORDER BY count(*) DESC, member_id) AS row_number,
       rank()       OVER (ORDER BY count(*) DESC)            AS rank,
       dense_rank() OVER (ORDER BY count(*) DESC)            AS dense_rank
FROM loans
GROUP BY member_id
ORDER BY row_number;
```

```text
┌───────────┬───────┬────────────┬──────┬────────────┐
│ member_id │ loans │ row_number │ rank │ dense_rank │
├───────────┼───────┼────────────┼──────┼────────────┤
│         1 │     3 │          1 │    1 │          1 │
│         2 │     3 │          2 │    1 │          1 │
│         3 │     2 │          3 │    3 │          2 │
│         4 │     2 │          4 │    3 │          2 │
└───────────┴───────┴────────────┴──────┴────────────┘
```

Members with the same count share a `rank`. After a tie, `rank` skips numbers and
`dense_rank` does not. The example also shows that windows are worked out after
grouping, so they can use the group's aggregates.

## Looking at the neighbours

`lag` reads the row before, and `lead` the row after. How long did the drill sit
idle between loans?

```sql
SELECT lent, returned,
       lag(returned) OVER (ORDER BY lent)        AS previous_return,
       lent - lag(returned) OVER (ORDER BY lent) AS idle_days
FROM loans
WHERE tool_id = 3
ORDER BY lent;
```

```text
┌────────────┬────────────┬─────────────────┬───────────┐
│    lent    │  returned  │ previous_return │ idle_days │
├────────────┼────────────┼─────────────────┼───────────┤
│ 2026-03-02 │ 2026-03-04 │ NULL            │      NULL │
│ 2026-03-14 │ 2026-03-15 │ 2026-03-04      │        10 │
│ 2026-04-18 │ 2026-04-21 │ 2026-03-15      │        34 │
│ 2026-05-12 │ NULL       │ 2026-04-21      │        21 │
└────────────┴────────────┴─────────────────┴───────────┘
```

The first loan has nothing before it, so `lag` is `NULL`.

## Running totals

When a window has an `ORDER BY`, an aggregate covers the rows from the start up to
the current one. That makes a running total:

```sql
SELECT id, lent, count(*) OVER (ORDER BY lent) AS loans_so_far
FROM loans
WHERE lent < '2026-04-15'
ORDER BY lent;
```

```text
┌────┬────────────┬──────────────┐
│ id │    lent    │ loans_so_far │
├────┼────────────┼──────────────┤
│  1 │ 2026-03-02 │            1 │
│  2 │ 2026-03-05 │            2 │
│  3 │ 2026-03-10 │            3 │
│  4 │ 2026-03-14 │            4 │
│  5 │ 2026-04-01 │            5 │
│  6 │ 2026-04-11 │            6 │
└────┴────────────┴──────────────┘
```

## Choosing the frame

The part of the window an aggregate looks at is called the **frame**, and you can
set it. This averages each fee with its neighbours on either side:

```sql
SELECT id, fee,
       avg(fee) OVER (ORDER BY id
                      ROWS BETWEEN 1 PRECEDING AND 1 FOLLOWING)::numeric(6,2) AS smoothed
FROM tools
ORDER BY id;
```

```text
┌────┬──────┬──────────┐
│ id │ fee  │ smoothed │
├────┼──────┼──────────┤
│  1 │ 1.00 │     1.25 │
│  2 │ 1.50 │     2.67 │
│  3 │ 5.50 │     4.75 │
│  4 │ 7.25 │     6.92 │
│  5 │ 8.00 │     6.08 │
│  6 │ 3.00 │     5.67 │
│  7 │ 6.00 │     4.33 │
│  8 │ 4.00 │     5.00 │
└────┴──────┴──────────┘
```

A frame can also be measured in time. This counts the loans in the thirty days up
to and including each one:

```sql
SELECT lent,
       count(*) OVER (ORDER BY lent
                      RANGE BETWEEN '30 days' PRECEDING AND CURRENT ROW) AS last_30_days
FROM loans
ORDER BY lent;
```

```text
┌────────────┬──────────────┐
│    lent    │ last_30_days │
├────────────┼──────────────┤
│ 2026-03-02 │            1 │
│ 2026-03-05 │            2 │
│ 2026-03-10 │            3 │
│ 2026-03-14 │            4 │
│ 2026-04-01 │            5 │
│ 2026-04-11 │            3 │
│ 2026-04-18 │            3 │
│ 2026-05-02 │            3 │
│ 2026-05-09 │            4 │
│ 2026-05-12 │            4 │
└────────────┴──────────────┘
```

One trap is worth knowing. `last_value` looks only as far as its frame, and by
default the frame ends at the current row. To see the true last value, extend it:

```sql
SELECT name, fee,
       last_value(name) OVER (ORDER BY fee) AS surprise,
       last_value(name) OVER (ORDER BY fee ROWS BETWEEN UNBOUNDED PRECEDING
                                           AND UNBOUNDED FOLLOWING) AS intended
FROM tools
WHERE category = 'power'
ORDER BY fee;
```

```text
┌──────────────┬──────┬──────────────┬─────────────┐
│     name     │ fee  │   surprise   │  intended   │
├──────────────┼──────┼──────────────┼─────────────┤
│ Drill        │ 5.50 │ Drill        │ Tile cutter │
│ Circular saw │ 7.25 │ Circular saw │ Tile cutter │
│ Tile cutter  │ 8.00 │ Tile cutter  │ Tile cutter │
└──────────────┴──────┴──────────────┴─────────────┘
```

## Naming a window

If several functions share a window, define it once:

```sql
SELECT name, fee,
       rank() OVER w AS rank,
       fee - lag(fee) OVER w AS step
FROM tools
WHERE category = 'power'
WINDOW w AS (ORDER BY fee)
ORDER BY fee;
```

```text
┌──────────────┬──────┬──────┬──────┐
│     name     │ fee  │ rank │ step │
├──────────────┼──────┼──────┼──────┤
│ Drill        │ 5.50 │    1 │ NULL │
│ Circular saw │ 7.25 │    2 │ 1.75 │
│ Tile cutter  │ 8.00 │    3 │ 0.75 │
└──────────────┴──────┴──────┴──────┘
```

## Try it yourself

For each member, show every loan with its position in their own history: their
first loan is 1, their second is 2, and so on.

<details markdown="1">
<summary>Answer</summary>

```sql
SELECT m.name, l.lent, row_number() OVER (PARTITION BY m.id ORDER BY l.lent) AS nth
FROM loans l JOIN members m ON m.id = l.member_id
ORDER BY m.name, nth;
```

```text
┌───────┬────────────┬─────┐
│ name  │    lent    │ nth │
├───────┼────────────┼─────┤
│ Ada   │ 2026-03-02 │   1 │
│ Ada   │ 2026-03-10 │   2 │
│ Ada   │ 2026-05-02 │   3 │
│ Ben   │ 2026-03-05 │   1 │
│ Ben   │ 2026-04-01 │   2 │
│ Ben   │ 2026-04-18 │   3 │
│ Chloe │ 2026-03-14 │   1 │
│ Chloe │ 2026-05-09 │   2 │
│ Dev   │ 2026-04-11 │   1 │
│ Dev   │ 2026-05-12 │   2 │
└───────┴────────────┴─────┘
```

</details>

## Summary

- `OVER` keeps the rows and adds a value worked out from the related ones.
- `PARTITION BY` says which rows are related, and `ORDER BY` puts them in order.
- `row_number`, `rank`, `lag`, `lead` and running totals cover most needs.
- To filter on a window function, wrap the query.

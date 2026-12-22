<!-- Generated from book/src/10-joining-tables.md, which is the file to edit; then: cd book && go test -update -->

# 10. Joining tables

The `loans` table is full of numbers:

```sql
SELECT * FROM loans LIMIT 3;
```

```text
┌────┬─────────┬───────────┬────────────┬────────────┐
│ id │ tool_id │ member_id │    lent    │  returned  │
├────┼─────────┼───────────┼────────────┼────────────┤
│  1 │       3 │         1 │ 2026-03-02 │ 2026-03-04 │
│  2 │       8 │         2 │ 2026-03-05 │ 2026-03-06 │
│  3 │       1 │         1 │ 2026-03-10 │ 2026-03-17 │
└────┴─────────┴───────────┴────────────┴────────────┘
```

Tool 3 and member 1 are what the computer needs, and not what you want to read. A
**join** puts related rows from two tables side by side.

## The basic join

```sql
SELECT loans.id, tools.name, loans.lent
FROM loans
JOIN tools ON tools.id = loans.tool_id
ORDER BY loans.id;
```

```text
┌────┬───────────────┬────────────┐
│ id │     name      │    lent    │
├────┼───────────────┼────────────┤
│  1 │ Drill         │ 2026-03-02 │
│  2 │ Ladder        │ 2026-03-05 │
│  3 │ Hammer        │ 2026-03-10 │
│  4 │ Drill         │ 2026-03-14 │
│  5 │ Wheelbarrow   │ 2026-04-01 │
│  6 │ Hedge trimmer │ 2026-04-11 │
│  7 │ Drill         │ 2026-04-18 │
│  8 │ Ladder        │ 2026-05-02 │
│  9 │ Circular saw  │ 2026-05-09 │
│ 10 │ Drill         │ 2026-05-12 │
└────┴───────────────┴────────────┘
```

For each loan, bytdb finds the tools for which the `ON` condition is true, and
joins them into one wider row. Here there is always exactly one, because
`tool_id` is a foreign key.

When a query names several tables, say which one each column comes from. Short
aliases keep that readable:

```sql
SELECT l.id, m.name AS member, t.name AS tool, l.lent
FROM loans l
JOIN tools t   ON t.id = l.tool_id
JOIN members m ON m.id = l.member_id
WHERE l.returned IS NULL;
```

```text
┌────┬────────┬──────────────┬────────────┐
│ id │ member │     tool     │    lent    │
├────┼────────┼──────────────┼────────────┤
│  9 │ Chloe  │ Circular saw │ 2026-05-09 │
│ 10 │ Dev    │ Drill        │ 2026-05-12 │
└────┴────────┴──────────────┴────────────┘
```

That is two joins, and it answers "who has what?". You can keep adding tables in
the same way.

## Keeping rows that have no match

Esi has never borrowed anything. An ordinary join drops Esi, because there is no
loan to pair with:

```sql
SELECT m.name, l.id AS loan
FROM members m
JOIN loans l ON l.member_id = m.id
WHERE m.name IN ('Dev', 'Esi');
```

```text
┌──────┬──────┐
│ name │ loan │
├──────┼──────┤
│ Dev  │    6 │
│ Dev  │   10 │
└──────┴──────┘
```

`LEFT JOIN` keeps every row of the table on the left. Where there is no match, the
columns from the right are `NULL`:

```sql
SELECT m.name, l.id AS loan
FROM members m
LEFT JOIN loans l ON l.member_id = m.id
WHERE m.name IN ('Dev', 'Esi');
```

```text
┌──────┬──────┐
│ name │ loan │
├──────┼──────┤
│ Dev  │    6 │
│ Dev  │   10 │
│ Esi  │ NULL │
└──────┴──────┘
```

This gives a neat way to find what is *missing*. Which tools have never been
lent?

```sql
SELECT t.name
FROM tools t
LEFT JOIN loans l ON l.tool_id = t.id
WHERE l.id IS NULL;
```

```text
┌──────────────┐
│     name     │
├──────────────┤
│ Spirit level │
│ Tile cutter  │
└──────────────┘
```

## ON or WHERE?

In a plain join it makes no difference where you put a condition. In a
`LEFT JOIN` it does. Suppose we want every member, with any loans from May:

```sql
SELECT m.name, l.lent
FROM members m
LEFT JOIN loans l ON l.member_id = m.id AND l.lent >= '2026-05-01'
ORDER BY m.id;
```

```text
┌───────┬────────────┐
│ name  │    lent    │
├───────┼────────────┤
│ Ada   │ 2026-05-02 │
│ Ben   │ NULL       │
│ Chloe │ 2026-05-09 │
│ Dev   │ 2026-05-12 │
│ Esi   │ NULL       │
└───────┴────────────┘
```

The condition in `ON` decides which loans count as a match, and members without
one still appear. Move it to `WHERE`, and it is applied to the finished rows:

```sql
SELECT m.name, l.lent
FROM members m
LEFT JOIN loans l ON l.member_id = m.id
WHERE l.lent >= '2026-05-01'
ORDER BY m.id;
```

```text
┌───────┬────────────┐
│ name  │    lent    │
├───────┼────────────┤
│ Ada   │ 2026-05-02 │
│ Chloe │ 2026-05-09 │
│ Dev   │ 2026-05-12 │
└───────┴────────────┘
```

Ben and Esi are gone, because for them `lent` is `NULL`. If a `LEFT JOIN` is
losing rows, look for a condition in `WHERE` that belongs in `ON`.

## A table joined to itself

Which pairs of tools have the same category? Use the table twice, under two
names:

```sql
SELECT a.category, a.name, b.name AS other
FROM tools a
JOIN tools b ON b.category = a.category AND b.id > a.id
ORDER BY a.category, a.name;
```

```text
┌──────────┬──────────────┬───────────────┐
│ category │     name     │     other     │
├──────────┼──────────────┼───────────────┤
│ garden   │ Wheelbarrow  │ Hedge trimmer │
│ hand     │ Hammer       │ Spirit level  │
│ power    │ Circular saw │ Tile cutter   │
│ power    │ Drill        │ Circular saw  │
│ power    │ Drill        │ Tile cutter   │
└──────────┴──────────────┴───────────────┘
```

`b.id > a.id` keeps a tool from being paired with itself, and each pair from
appearing twice.

## Every combination

`CROSS JOIN` has no condition. It pairs every row with every row, so the result
is as long as the two lengths multiplied:

```sql
SELECT m.name, c.category
FROM members m
CROSS JOIN (VALUES ('hand'), ('power')) AS c(category)
WHERE m.id <= 2;
```

```text
┌──────┬──────────┐
│ name │ category │
├──────┼──────────┤
│ Ada  │ hand     │
│ Ada  │ power    │
│ Ben  │ hand     │
│ Ben  │ power    │
└──────┴──────────┘
```

`VALUES` makes a small table on the spot. If you see far more rows than you
expected from an ordinary join, a missing `ON` condition has probably turned it
into one of these.

## Joins in parentheses

Who has borrowed a garden tool? Every member should be listed, with the tool or
with nothing. A loan only counts if its tool is a garden tool, so loans and tools
must be joined to each other first. Parentheses say so:

```sql
SELECT m.name, t.name AS tool
FROM members m
LEFT JOIN (loans l JOIN tools t ON t.id = l.tool_id AND t.category = 'garden')
    ON l.member_id = m.id
ORDER BY m.name, tool;
```

```text
┌───────┬───────────────┐
│ name  │     tool      │
├───────┼───────────────┤
│ Ada   │ NULL          │
│ Ben   │ Wheelbarrow   │
│ Chloe │ NULL          │
│ Dev   │ Hedge trimmer │
│ Esi   │ NULL          │
└───────┴───────────────┘
```

Without them, `LEFT JOIN loans … JOIN tools …` would drop the members who have
borrowed no garden tool: the last join keeps only rows that have one.

## USING

When the joining columns have the same name in both tables, `USING` is shorter
than `ON`:

```sql
CREATE TABLE stock (tool_id int PRIMARY KEY REFERENCES tools, shelf text NOT NULL);
INSERT INTO stock VALUES (1, 'A1'), (3, 'C2'), (8, 'wall');
SELECT tool_id, shelf, lent FROM loans JOIN stock USING (tool_id) ORDER BY lent LIMIT 4;
```

```text
CREATE TABLE
INSERT 0 3
┌─────────┬───────┬────────────┐
│ tool_id │ shelf │    lent    │
├─────────┼───────┼────────────┤
│       3 │ C2    │ 2026-03-02 │
│       8 │ wall  │ 2026-03-05 │
│       1 │ A1    │ 2026-03-10 │
│       3 │ C2    │ 2026-03-14 │
└─────────┴───────┴────────────┘
```

bytdb has inner, left and cross joins. It does not have `RIGHT` or `FULL` joins.
A right join is a left join with the tables written the other way round.

## Try it yourself

1. List each loan with the member's name and what the loan cost: the number of
   days times the tool's fee. Leave out loans that are not back yet.
2. Which members have nothing on loan at the moment?

<details markdown="1">
<summary>Answers</summary>

```sql
SELECT m.name, t.name AS tool, (l.returned - l.lent) * t.fee AS cost
FROM loans l
JOIN tools t   ON t.id = l.tool_id
JOIN members m ON m.id = l.member_id
WHERE l.returned IS NOT NULL
ORDER BY cost DESC;

SELECT m.name
FROM members m
LEFT JOIN loans l ON l.member_id = m.id AND l.returned IS NULL
WHERE l.id IS NULL;
```

```text
┌───────┬───────────────┬───────┐
│ name  │     tool      │ cost  │
├───────┼───────────────┼───────┤
│ Ben   │ Drill         │ 16.50 │
│ Ben   │ Wheelbarrow   │ 12.00 │
│ Ada   │ Drill         │ 11.00 │
│ Ada   │ Hammer        │  7.00 │
│ Dev   │ Hedge trimmer │  6.00 │
│ Chloe │ Drill         │  5.50 │
│ Ben   │ Ladder        │  4.00 │
│ Ada   │ Ladder        │  4.00 │
└───────┴───────────────┴───────┘
┌──────┐
│ name │
├──────┤
│ Ada  │
│ Ben  │
│ Esi  │
└──────┘
```

</details>

## Summary

- `JOIN … ON` pairs rows for which a condition is true.
- `LEFT JOIN` keeps unmatched rows from the left, with `NULL`s on the right.
- `LEFT JOIN … WHERE right.id IS NULL` finds what is missing.
- With a `LEFT JOIN`, conditions on the right-hand table belong in `ON`.

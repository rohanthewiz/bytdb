<!-- Generated from book/src/14-dates-and-times.md, which is the file to edit; then: cd book && go test -update -->

# 14. Dates and times

Dates look simple until months have different lengths and the clocks change. bytdb
follows Postgres here in some detail, which mostly means that you do not have to
think about it.

## Which type?

| Type | Use it for | Example |
|---|---|---|
| `date` | a calendar day | a birthday, the day a tool was lent |
| `timestamptz` | a moment that happened | when a row was created |
| `timestamp` | a clock reading with no zone attached | "doors open at 9" on a given day |
| `interval` | a length of time | two weeks, 90 minutes |

When you record when something happened, use `timestamptz`. The name suggests that
it stores a time zone, but it stores a moment. It reads the zone you give it,
converts to UTC, and remembers only the instant:

```sql
SELECT '2026-07-01 09:00+02'::timestamptz AS moment,
       '2026-07-01 09:00+02'::timestamp   AS clock;
```

```text
┌────────────────────────┬─────────────────────┐
│         moment         │        clock        │
├────────────────────────┼─────────────────────┤
│ 2026-07-01 07:00:00+00 │ 2026-07-01 09:00:00 │
└────────────────────────┴─────────────────────┘
```

The two columns differ by two hours. `timestamp` ignored the zone and kept the
clock reading.

There is no type for a time of day alone. Use `text`, or a number of minutes.

## Arithmetic

Subtracting dates gives days. Adding a number moves by days:

```sql
SELECT date '2026-03-01' - date '2026-02-01' AS days,
       date '2026-03-01' + 14                AS in_two_weeks;
```

```text
┌──────┬──────────────┐
│ days │ in_two_weeks │
├──────┼──────────────┤
│   28 │ 2026-03-15   │
└──────┴──────────────┘
```

For anything else, add an interval:

```sql
SELECT timestamp '2026-03-01 09:30' + interval '90 minutes' AS a,
       timestamp '2026-03-01 09:30' - interval '1 day 2 hours' AS b;
```

```text
┌─────────────────────┬─────────────────────┐
│          a          │          b          │
├─────────────────────┼─────────────────────┤
│ 2026-03-01 11:00:00 │ 2026-02-28 07:30:00 │
└─────────────────────┴─────────────────────┘
```

Months follow the calendar. A month after 31 January is the last day of February:

```sql
SELECT (date '2026-01-31' + interval '1 month')::date AS a,
       (date '2028-01-31' + interval '1 month')::date AS leap_year;
```

```text
┌────────────┬────────────┐
│     a      │ leap_year  │
├────────────┼────────────┤
│ 2026-02-28 │ 2028-02-29 │
└────────────┴────────────┘
```

Subtracting two timestamps gives an interval:

```sql
SELECT timestamp '2026-03-04 17:00' - timestamp '2026-03-02 09:15' AS taken;
```

```text
┌─────────────────┐
│      taken      │
├─────────────────┤
│ 2 days 07:45:00 │
└─────────────────┘
```

## Taking dates apart

`extract` pulls out one field, and `date_trunc` rounds down to a unit:

```sql
SELECT extract(year FROM lent) AS year,
       extract(month FROM lent) AS month,
       extract(isodow FROM lent) AS weekday,
       date_trunc('month', lent)::date AS month_start
FROM loans WHERE id = 4;
```

```text
┌──────┬───────┬─────────┬─────────────┐
│ year │ month │ weekday │ month_start │
├──────┼───────┼─────────┼─────────────┤
│ 2026 │     3 │       6 │ 2026-03-01  │
└──────┴───────┴─────────┴─────────────┘
```

`isodow` numbers the days from Monday as 1 to Sunday as 7. Truncating to the month
or week is the usual way to group by period:

```sql
SELECT date_trunc('week', lent)::date AS week_of, count(*) AS loans
FROM loans GROUP BY week_of ORDER BY week_of LIMIT 4;
```

```text
┌────────────┬───────┐
│  week_of   │ loans │
├────────────┼───────┤
│ 2026-03-02 │     2 │
│ 2026-03-09 │     2 │
│ 2026-03-30 │     1 │
│ 2026-04-06 │     1 │
└────────────┴───────┘
```

## Showing dates

`to_char` formats a date to a pattern:

```sql
SELECT to_char(lent, 'FMDay DD Mon YYYY') AS a,
       to_char(lent, 'DD/MM/YY') AS b
FROM loans WHERE id <= 3 ORDER BY id;
```

```text
┌──────────────────────┬──────────┐
│          a           │    b     │
├──────────────────────┼──────────┤
│ Monday 02 Mar 2026   │ 02/03/26 │
│ Thursday 05 Mar 2026 │ 05/03/26 │
│ Tuesday 10 Mar 2026  │ 10/03/26 │
└──────────────────────┴──────────┘
```

(`FM` drops the padding that `Day` would otherwise add.) Format at the last
moment. While you are still sorting or comparing, keep dates as dates.

## Now

```sql
SELECT now() > '2026-01-01' AS later, current_date = now()::date AS today;
```

```text
┌───────┬───────┐
│ later │ today │
├───────┼───────┤
│ true  │ true  │
└───────┴───────┘
```

`now()` gives the same answer everywhere within one statement, so a thousand rows
inserted together get exactly the same time.

"In the last thirty days" is simple arithmetic:

```sql
SELECT * FROM loans WHERE lent > current_date - 30;
```

## Time zones

bytdb always computes and prints in UTC. To see a moment on some other clock, use
`AT TIME ZONE`:

```sql
SELECT timestamptz '2026-07-01 12:00Z' AT TIME ZONE 'America/New_York' AS new_york,
       timestamptz '2026-01-01 12:00Z' AT TIME ZONE 'America/New_York' AS in_winter;
```

```text
┌─────────────────────┬─────────────────────┐
│      new_york       │      in_winter      │
├─────────────────────┼─────────────────────┤
│ 2026-07-01 08:00:00 │ 2026-01-01 07:00:00 │
└─────────────────────┴─────────────────────┘
```

New York is four hours behind UTC in July and five in January, and the zone's name
takes care of that. Prefer names such as `Europe/Paris` to fixed offsets.

It works the other way too. Given a clock reading, it finds the moment:

```sql
SELECT timestamp '2026-07-01 09:00' AT TIME ZONE 'Europe/Paris' AS moment;
```

```text
┌────────────────────────┐
│         moment         │
├────────────────────────┤
│ 2026-07-01 07:00:00+00 │
└────────────────────────┘
```

Storing moments as `timestamptz` and converting only for display avoids most time
zone trouble.

Postgres shows a `timestamptz` in the zone set by `SET time zone`. bytdb accepts
that setting, but it still prints UTC.

## Intervals

```sql
SELECT interval '1 week' AS a, interval '36 hours' AS b,
       justify_hours(interval '36 hours') AS c,
       make_interval(days => 3, hours => 4) AS d;
```

```text
┌────────┬──────────┬────────────────┬─────────────────┐
│   a    │    b     │       c        │        d        │
├────────┼──────────┼────────────────┼─────────────────┤
│ 7 days │ 36:00:00 │ 1 day 12:00:00 │ 3 days 04:00:00 │
└────────┴──────────┴────────────────┴─────────────────┘
```

An interval keeps months, days and time apart, because a month is not a fixed
number of days and a day is not always 24 hours. `justify_hours` turns 24 hours
into a day when that is what you want.

You can store intervals in a column, compare them and add them up:

```sql
CREATE TABLE courses (name text PRIMARY KEY, length interval NOT NULL);
INSERT INTO courses VALUES ('Sharpening', '90 minutes'), ('Joinery', '2 days'),
                           ('Safety', '45 min');
SELECT name, length FROM courses WHERE length < '1 day' ORDER BY length;
SELECT sum(length) FROM courses;
```

```text
CREATE TABLE
INSERT 0 3
┌────────────┬──────────┐
│    name    │  length  │
├────────────┼──────────┤
│ Safety     │ 00:45:00 │
│ Sharpening │ 01:30:00 │
└────────────┴──────────┘
┌─────────────────┐
│       sum       │
├─────────────────┤
│ 2 days 02:15:00 │
└─────────────────┘
```

## In Go

Through `database/sql`, dates and times come and go as `time.Time`, as chapter 6
showed. An interval arrives as text:

```go
var due time.Time
var span string
check(db.QueryRow(`SELECT lent + interval '2 weeks', interval '2 weeks'
                   FROM loans WHERE id = 1`).Scan(&due, &span))
fmt.Println(due.Format(time.DateOnly), "after", span)
```

```text
2026-03-16 after 14 days
```

## Try it yourself

1. A loan is overdue after 7 days. On 20 May 2026, which open loans are overdue,
   and by how many days?
2. On which day of the week do most loans begin?

<details markdown="1">
<summary>Answers</summary>

```sql
SELECT id, date '2026-05-20' - (lent + 7) AS days_late
FROM loans
WHERE returned IS NULL AND lent + 7 < date '2026-05-20';

SELECT to_char(lent, 'FMDay') AS day, count(*) AS loans
FROM loans GROUP BY day ORDER BY loans DESC LIMIT 1;
```

```text
┌────┬───────────┐
│ id │ days_late │
├────┼───────────┤
│  9 │         4 │
│ 10 │         1 │
└────┴───────────┘
┌──────────┬───────┐
│   day    │ loans │
├──────────┼───────┤
│ Saturday │     5 │
└──────────┴───────┘
```

</details>

## Summary

- `timestamptz` for moments, `date` for days, `interval` for lengths.
- Add intervals and let the calendar work itself out.
- `date_trunc` groups by period, and `to_char` formats for people.
- bytdb works in UTC. `AT TIME ZONE` converts for display.

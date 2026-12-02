-- EXTRACT is numeric, as in Postgres 14+ (N-065): every unit over a
-- timestamp, a date and an interval compares as exact numeric text
-- (scale included: extract(second ...) keeps six decimals), date_part
-- stays float8, a date follows extract_date's own rules (whole numbers,
-- time-of-day units refused), the infinities, BC years, unit spellings,
-- the errors, and the column's name ("extract"). The session is UTC, as
-- every bytdb timestamp is.

-- @setup
set timezone = 'UTC';
create table e (id int primary key, ts timestamptz, d date);
insert into e values
  (1, '2024-02-29 13:45:30.123456+00', '2024-02-29'),
  (2, '1999-12-31 23:59:59+00', '1970-01-01'),
  (3, '1969-07-20 20:17:40.5+00', '1969-07-20'),
  (4, '2021-01-03 00:00:00+00', '2021-01-03'),
  (5, 'infinity', 'infinity'),
  (6, '-infinity', '-infinity'),
  (7, null, null);

-- @queries
-- @ordered
select id, extract(microseconds from ts), extract(milliseconds from ts), extract(second from ts), extract(minute from ts), extract(hour from ts) from e order by id;
-- @ordered
select id, extract(day from ts), extract(month from ts), extract(quarter from ts), extract(week from ts), extract(year from ts), extract(decade from ts) from e order by id;
-- @ordered
select id, extract(century from ts), extract(millennium from ts), extract(isoyear from ts), extract(dow from ts), extract(isodow from ts), extract(doy from ts) from e order by id;
-- @ordered
select id, extract(epoch from ts), extract(julian from ts), extract(timezone from ts), extract(timezone_hour from ts), extract(timezone_minute from ts) from e order by id;
-- Unit spellings: plurals, abbreviations, case, a quoted field, and
-- DecodeUnits' ten-byte truncation (microsecondsxyz).
select extract(y from timestamptz '2024-05-06 07:08:09.5+00'), extract(YEARS from timestamptz '2024-05-06 07:08:09.5+00'), extract(hrs from timestamptz '2024-05-06 07:08:09.5+00'), extract(mm from timestamptz '2024-05-06 07:08:09.5+00'), extract(m from timestamptz '2024-05-06 07:08:09.5+00'), extract(s from timestamptz '2024-05-06 07:08:09.5+00');
select extract(msec from timestamptz '2024-05-06 07:08:09.5+00'), extract(us from timestamptz '2024-05-06 07:08:09.5+00'), extract(microsecondsxyz from timestamptz '2024-05-06 07:08:09.5+00'), extract(qtr from timestamptz '2024-05-06 07:08:09.5+00'), extract(w from timestamptz '2024-05-06 07:08:09.5+00'), extract(c from timestamptz '2024-05-06 07:08:09.5+00'), extract(mil from timestamptz '2024-05-06 07:08:09.5+00');
select extract(j from timestamptz '2020-01-01 06:00:00.5+00'), extract(jd from timestamptz '2020-01-01 00:00+00'), extract('Day' from timestamptz '2024-05-06 07:08:09.5+00'), extract("hour" from timestamptz '2024-05-06 07:08:09.5+00');
-- Pre-1970 and BC instants, reached by arithmetic: Postgres has no
-- year 0 (1 BC reads -1), and decade, century, millennium and isoyear
-- follow its BC formulas.
select extract(year from timestamptz '0001-01-01 00:00+00' - interval '1 day'), extract(decade from timestamptz '0001-01-01 00:00+00' - interval '1 day'), extract(century from timestamptz '0001-01-01 00:00+00' - interval '1 day'), extract(millennium from timestamptz '0001-01-01 00:00+00' - interval '1 day'), extract(isoyear from timestamptz '0001-01-01 00:00+00' - interval '1 day');
select extract(year from timestamptz '0001-01-01 00:00+00' - interval '101 years'), extract(decade from timestamptz '0001-01-01 00:00+00' - interval '101 years'), extract(century from timestamptz '0001-01-01 00:00+00' - interval '101 years'), extract(epoch from timestamptz '0001-01-01 00:00+00' - interval '101 years'), extract(julian from timestamptz '0001-01-01 12:00+00' - interval '101 years');
select extract(epoch from timestamptz '1969-12-31 23:59:59.999999+00'), extract(julian from timestamptz '1969-12-31 18:00+00'), extract(second from timestamptz '1969-12-31 23:59:59.999999+00');

-- A date: extract_date's own function, not the timestamp's.
-- @ordered
select id, extract(day from d), extract(month from d), extract(quarter from d), extract(week from d), extract(year from d), extract(decade from d), extract(century from d) from e order by id;
-- @ordered
select id, extract(millennium from d), extract(isoyear from d), extract(dow from d), extract(isodow from d), extract(doy from d), extract(epoch from d), extract(julian from d) from e order by id;
-- @error 0A000
select extract(hour from date '2024-01-01');
-- @error 0A000
select extract(second from date '2024-01-01');
-- @error 0A000
select extract(timezone from date '2024-01-01');
-- @error 0A000
select extract(hour from date 'infinity');
-- @error 0A000
select extract(now from date '2024-01-01');
-- @error 22023
select extract(fortnight from date '2024-01-01');

-- An interval: interval.Extract (already numeric before N-065, but
-- typed float8 through date_part until then).
select extract(second from interval '1 day 02:03:04.5'), extract(milliseconds from interval '00:00:01.25'), extract(epoch from interval '1 year 1 day'), extract(hour from interval '-36 hours'), extract(quarter from interval '7 mons');
-- @error 0A000
select extract(dow from interval '1 day');

-- Errors over a timestamp.
-- @error 22023
select extract(fortnight from timestamptz '2024-01-01 00:00+00');
-- @error 22023
select extract(fortnight from timestamptz 'infinity');
-- @error 0A000
select extract(now from timestamptz '2024-01-01 00:00+00');
-- @error 0A000
select extract(today from timestamptz 'infinity');
-- @error 42883
select extract(year from 1);
-- @error 42883
select extract(year from true);

-- date_part is still float8 (its own Postgres function), now with
-- Postgres's unit spellings and BC rules too.
-- @ordered
select id, date_part('second', ts), date_part('milliseconds', ts), date_part('epoch', ts), date_part('julian', ts), date_part('y', ts), date_part('century', ts) from e order by id;
select date_part('year', timestamptz '0001-01-01 00:00+00' - interval '1 day'), date_part('century', timestamptz '0001-01-01 00:00+00' - interval '1 day'), date_part('hour', date '2024-01-01'), date_part('epoch', date '2024-01-01'), date_part('decade', timestamptz 'infinity'), date_part('dow', timestamptz '-infinity');
-- @error 0A000
select date_part('now', timestamptz '2024-01-01 00:00+00');
-- @error 22023
select date_part('fortnight', timestamptz '2024-01-01 00:00+00');

-- The result as a value: its type, arithmetic, comparison, casts,
-- aggregates and grouping, all numeric.
-- @notype
select pg_typeof(extract(year from timestamptz '2024-01-01 00:00+00')), pg_typeof(extract(year from date '2024-01-01')), pg_typeof(extract(year from interval '1 year')), pg_typeof(date_part('year', timestamptz '2024-01-01 00:00+00'));
select extract(epoch from timestamptz '2024-01-01 00:00:01.5+00') * 1000, extract(second from timestamptz '2024-01-01 00:00:01.5+00') + 1, extract(year from date '2024-06-01')::int, extract(second from timestamptz '2024-01-01 00:00:01.5+00')::float8, extract(epoch from date '2024-01-01') / 86400;
-- @ordered
select id from e where extract(year from ts) = 2024 or extract(month from d) = 7 order by id;
select sum(extract(second from ts)), avg(extract(year from d)), max(extract(epoch from ts)), min(extract(julian from d)) from e where id <= 4;
-- @ordered
select extract(dow from d) as wd, count(*) from e where id <= 4 group by extract(dow from d) order by wd;
-- The output column is named "extract", as in Postgres 14+; date_part
-- keeps its own name.
-- @ordered
select s.extract from (select extract(year from ts) from e) s where s.extract is not null order by 1;
select s.date_part from (select date_part('year', ts) from e where id = 1) s;

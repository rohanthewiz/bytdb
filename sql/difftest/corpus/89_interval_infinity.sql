-- Interval infinity (N-069): Postgres 17's 'infinity' and '-infinity'
-- intervals, and the input rules 17 changed along with them. Until
-- N-069 bytdb and this corpus followed Postgres 16, which refused
-- 'infinity'::interval (22007) and timestamp - timestamp with an
-- infinite side (22008). Timestamps are timestamptz in a UTC session.

-- @setup
set timezone = 'UTC';
create table vi (id int primary key, v interval);
insert into vi values (1, '1 day'), (2, 'infinity'), (3, '-infinity'), (4, '-2 hours'), (5, null), (6, '1 mon');
create table ki (k interval primary key, n int);
insert into ki values ('infinity', 1), ('-infinity', 2), ('0', 3), ('178956970 years 7 mons', 4), ('-178956970 years -8 mons', 5);
create index ki_n on ki (n);
create table tsi (id int primary key, t timestamptz);
insert into tsi values (1, '2024-01-01 00:00+00'), (2, '2024-01-02 00:00+00'), (3, 'infinity'), (4, '-infinity'), (5, '2024-01-03 00:00+00');
create table ivw (id int primary key, v interval);
insert into ivw values (1, '-infinity'), (2, '-1 day'), (3, '0'), (4, '1 day'), (5, '2 days'), (6, 'infinity');

-- @queries
-- Input and output. A type modifier leaves an infinity alone, and the
-- infinities' exact fields read as the infinities.
select interval 'infinity', interval '-infinity', '+infinity'::interval, 'INFINITY'::interval, '@ infinity'::interval, '- infinity'::interval;
select 'infinity'::interval year, 'infinity'::interval(2), '-infinity'::interval day to second(1), interval 'infinity' minute;
select '2147483647 months 2147483647 days 9223372036854775807 us'::interval, '-2147483648 months -2147483648 days -9223372036854775808 us'::interval;
select '1 week infinity'::interval, '2147483647 months 2147483647 days 9223372036854775806 us'::interval;
-- @error 22007
select 'infinity ago'::interval;
-- @error 22007
select '1 day infinity'::interval;
-- @error 22007
select 'infinity 1 day'::interval;
-- @error 22007
select 'infinity infinity'::interval;
-- @error 22007
select 'inf'::interval;
-- Every IntervalStyle prints the infinities alike.
set intervalstyle = sql_standard;
select interval 'infinity', interval '-infinity', interval 'infinity'::text, '-infinity'::interval;
set intervalstyle = iso_8601;
select interval 'infinity', interval '-infinity';
set intervalstyle = postgres_verbose;
select interval 'infinity', interval '-infinity';
set intervalstyle = postgres;
select interval 'infinity' || '', '-infinity'::interval::text, 'x' || interval '-infinity';

-- The other input rules Postgres 17 changed: "at" and "on" are
-- skipped, "mm" is minutes, a unit word must have a number, "ago" must
-- come last, and the date-only units are refused.
select '1 day at'::interval, '5 mm'::interval, '01:00 hours'::interval, '1 day on'::interval, '1.5 mm'::interval;
-- @error 22007
select 'hours 1 day'::interval;
-- @error 22007
select '1 hours days'::interval;
-- @error 22007
select '1 day ago ago'::interval;
-- @error 22007
select '1 ago day'::interval;
-- @error 22007
select '1 julian'::interval;
-- @error 22007
select '1 day ago at'::interval;

-- Storage, keys, order and grouping.
-- @ordered
select id, v from vi order by v, id;
-- @ordered
select k, n from ki order by k;
-- @ordered
select k, n from ki order by k desc;
select k from ki where k > '1000000 years';
select k from ki where k = 'infinity';
select n from ki where k = '-infinity'::interval;
select k from ki where n = 2;
select k from ki where k between '-infinity' and '0';
-- @error 23505
insert into ki values ('2147483647 months 2147483647 days 9223372036854775807 us', 9);
select count(distinct v), min(v), max(v) from vi;
select v, count(*) from vi group by v;
select distinct v from vi;

-- Comparison and isfinite.
select interval 'infinity' > interval '178956970 years 7 mons', interval '-infinity' < interval '-178956970 years -8 mons', interval 'infinity' = interval 'infinity', interval 'infinity' <> interval '-infinity';
select isfinite(interval 'infinity'), isfinite(interval '-infinity'), isfinite(interval '1 day'), isfinite(interval '2147483647 days');
select id, isfinite(v) from vi;

-- Interval arithmetic: the infinity wins, and every infinity - infinity
-- form is out of range.
select interval 'infinity' + interval '1 day', interval '1 day' + interval '-infinity', interval 'infinity' + interval 'infinity', interval '-infinity' - interval 'infinity', interval '1 day' - interval 'infinity';
-- @error 22008
select interval 'infinity' + interval '-infinity';
-- @error 22008
select interval 'infinity' - interval 'infinity';
-- @error 22008
select interval '-infinity' - interval '-infinity';
select -interval 'infinity', -interval '-infinity', - v from vi where id = 2;
select interval 'infinity' * 2, interval 'infinity' * -0.5, interval '-infinity' / 3, interval 'infinity' / -3;
select interval '1 day' * 'infinity'::float8, interval '-1 mon +1 day' * 'infinity'::float8, interval '1 day' * '-infinity'::float8, interval '1 day' / 'infinity'::float8;
-- @error 22008
select interval 'infinity' * 0;
-- @error 22008
select interval '0' * 'infinity'::float8;
-- @error 22008
select interval '1 mon -30 days' * 'infinity'::float8;
-- @error 22008
select interval 'infinity' / 'infinity'::float8;
-- @error 22008
select interval 'infinity' * 'nan'::float8;
-- @error 22012
select interval 'infinity' / 0;
-- A finite result on an infinity's fields is out of range.
-- @error 22008
select interval '178956970 years 7 mons 2147483647 days 2562047788:00:54.775806' + interval '00:00:00.000001';
-- @error 22008
select -interval '-178956970 years -7 mons -2147483647 days -2562047788:00:54.775807';

-- Timestamps meet infinite intervals.
select timestamptz '2024-01-01 00:00+00' + interval 'infinity', timestamptz '2024-01-01 00:00+00' - interval 'infinity', timestamptz 'infinity' + interval 'infinity', (date '2024-01-01' + interval '-infinity')::timestamptz, interval 'infinity' + timestamptz '2024-01-01 00:00+00';
-- @error 22008
select timestamptz 'infinity' + interval '-infinity';
-- @error 22008
select interval 'infinity' + timestamptz '-infinity';
-- @error 22008
select timestamptz '-infinity' - interval '-infinity';
-- @error 22008
select date 'infinity' + interval '-infinity';
select timestamptz 'infinity' - timestamptz '2024-01-01 00:00+00', timestamptz '2024-01-01 00:00+00' - timestamptz 'infinity', timestamptz 'infinity' - timestamptz '-infinity', timestamptz '-infinity' - timestamptz 'infinity';
-- @error 22008
select timestamptz 'infinity' - timestamptz 'infinity';
-- @error 22008
select timestamptz '-infinity' - timestamptz '-infinity';
select age(timestamptz 'infinity', timestamptz '2024-01-01 00:00+00'), age(timestamptz '2024-01-01 00:00+00', timestamptz '-infinity'), age(timestamptz '-infinity', timestamptz 'infinity');
-- @error 22008
select age(timestamptz '-infinity', timestamptz '-infinity');
select id, t - timestamptz '2024-01-02 00:00+00' from tsi;
-- Postgres 17 negates the interval of timestamp - interval checked, so
-- a field at its minimum fails even against an infinite timestamp.
-- @error 22008
select timestamptz 'infinity' - interval '-2147483648 days';

-- Functions.
select justify_hours(interval 'infinity'), justify_days(interval '-infinity'), justify_interval(interval 'infinity');
select date_trunc('day', interval 'infinity'), date_trunc('week', interval '-infinity'), date_trunc('bogus', interval 'infinity');
select extract(epoch from interval 'infinity'), extract(hour from interval '-infinity'), extract(day from interval 'infinity'), extract(year from interval '-infinity'), extract(millennium from interval 'infinity');
select extract(minute from interval 'infinity'), extract(second from interval '-infinity'), extract(month from interval 'infinity'), extract(quarter from interval 'infinity'), extract(microseconds from interval 'infinity');
select date_part('epoch', interval 'infinity'), date_part('hour', interval '-infinity'), date_part('minute', interval 'infinity'), date_part('century', interval 'infinity');
select id, extract(hour from v), extract(minute from v), date_part('day', v) from vi;
-- @error 0A000
select extract(week from interval 'infinity');
-- @error 22023
select extract(bogus from interval 'infinity');
-- @error 0A000
select date_part('now', interval 'infinity');
select to_char(interval 'infinity', 'HH24:MI'), to_char(interval '-infinity', 'YYYY'), to_char(v, 'DD') from vi where id = 2;

-- Aggregates: an infinity is the sum and the average, and both signs
-- together are out of range.
select sum(v), avg(v) from vi where id in (1, 2, 4);
select sum(v), avg(v) from vi where id in (1, 3, 4);
select sum(v), avg(v) from vi where id in (2, 2);
select sum(v), avg(v) from vi where id in (1, 4, 6);
select sum(v), avg(v) from vi where id = 5;
-- @error 22008
select sum(v) from vi;
-- @error 22008
select avg(v) from vi;
-- @ordered
select id, sum(v) over (order by id rows between 1 preceding and current row), avg(v) over (order by id rows between 1 preceding and current row) from ivw order by id;
-- @error 22008
select id, sum(v) over (order by id) from ivw;

-- RANGE frames: an infinite offset from the infinity on its own side
-- takes in every row (in_range's special case); other infinite offsets
-- and infinite keys go through the arithmetic.
-- @ordered
select id, count(*) over (order by v range between interval 'infinity' preceding and current row) from ivw order by id;
-- @ordered
select id, count(*) over (order by v range between current row and interval 'infinity' following) from ivw order by id;
-- @ordered
select id, count(*) over (order by v range between interval '1 day' preceding and interval '1 day' following) from ivw order by id;
-- @ordered
select id, count(*) over (order by v desc range between interval 'infinity' preceding and current row) from ivw order by id;
-- @ordered
select id, count(*) over (order by v range between interval 'infinity' following and interval 'infinity' following) from ivw order by id;
-- @ordered
select id, count(*) over (order by t range between interval 'infinity' preceding and interval 'infinity' following) from tsi order by id;
-- @ordered
select id, count(*) over (order by t range between interval '1 day' preceding and current row) from tsi order by id;
-- @ordered
select id, count(*) over (order by t range between interval 'infinity' preceding and interval 'infinity' preceding) from tsi order by id;

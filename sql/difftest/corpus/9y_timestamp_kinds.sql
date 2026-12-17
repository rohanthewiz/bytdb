-- timestamp without time zone beside timestamptz (N-124): a timestamp
-- column, literal or cast is its own type, described as OID 1114 and
-- printed without a zone; text input drops a zone instead of applying
-- it; and the kind survives min/max, the window value functions,
-- CASE/COALESCE/GREATEST, UNION, date arithmetic, date_trunc and
-- generate_series. AT TIME ZONE runs in Postgres's two directions
-- (N-130): a timestamp read as wall time in the zone gives an instant,
-- an instant gives the zone's wall time. The 9p window corpus left out
-- every timestamp aggregate and value function for want of this.

-- @setup
create table tk (id int primary key, g int, ts timestamp, tz timestamptz, d date);
insert into tk values
  (1, 1, '2024-02-29 12:00:00', '2024-02-29 12:00:00+00', '2024-02-29'),
  (2, 1, '2024-01-01 00:00:00+05', '2024-01-01 00:00:00+05', '2024-01-01'),
  (3, 2, '2024-03-10 02:30:00', '2024-03-10 02:30:00 America/New_York', '2024-03-10'),
  (4, 2, '2024-11-03 01:30:00.25', '2024-11-03 01:30:00.25+00', '2024-11-03'),
  (5, 2, null, null, null),
  (6, 3, 'infinity', '-infinity', 'infinity');

-- @queries
-- @ordered
select id, ts, tz, d from tk order by id;
-- @ordered
select id, ts::text, tz::text from tk order by id;
select max(ts), min(ts), max(tz), min(tz) from tk;
select max(ts) from tk where id < 5;
-- @ordered
select g, max(ts), min(ts), count(ts) from tk group by g order by g;
-- @ordered
select id, max(ts) over (), first_value(ts) over (order by id), lag(ts) over (order by id), last_value(ts) over (order by id rows between current row and 1 following) from tk order by id;
-- An untyped LAG/LEAD default takes the value's type (it was a string
-- in a timestamp or integer column, refused as XX000).
-- @ordered
select id, nth_value(ts, 2) over (order by id), lead(ts, 1, '2000-01-01') over (order by id), max(ts) over (partition by g) from tk order by id;
-- @ordered
select id, lag(tz, 1, '2000-01-01 00:00+00') over (order by id), lead(id, 2, '7') over (order by id), lag(ts, 1, date '1999-12-31') over (order by id) from tk order by id;
-- @ordered
select id, max(tz) over (), lag(tz) over (order by id) from tk order by id;
-- Arrays are text[] in bytdb whatever their elements (docs/gotchas.md):
-- the elements' text is what is compared.
-- @notype
select array_agg(ts order by id), array_agg(tz order by id) from tk;

-- AT TIME ZONE, both kinds (N-130).
-- @ordered
select id, ts at time zone 'America/New_York', tz at time zone 'America/New_York' from tk order by id;
-- @ordered
select id, ts at time zone 'UTC' at time zone 'America/New_York', tz at time zone 'UTC' at time zone 'America/New_York' from tk order by id;
-- @ordered
select id, timezone('Asia/Kolkata', ts), timezone('+05:30', ts), timezone('PST', ts) from tk order by id;
select timestamp '2024-03-10 02:30' at time zone 'America/New_York', timestamp '2024-11-03 01:30' at time zone 'America/New_York';
select date '2024-01-01' at time zone 'America/New_York', '2024-01-01 00:00+00' at time zone 'America/New_York';
select pg_typeof(ts at time zone 'UTC')::text, pg_typeof(tz at time zone 'UTC')::text from tk where id = 1;

-- Text input: a zone in timestamp text is dropped, in timestamptz text applied.
select '2024-01-01 12:00+05'::timestamp, '2024-01-01 12:00 America/New_York'::timestamp, '2024-01-01 12:00 PST'::timestamp, timestamp '2024-01-01T12:00:00Z';
select '2024-01-01 12:00+05'::timestamptz, timestamptz '2024-01-01 12:00 America/New_York';
select timestamp 'infinity', '-infinity'::timestamp, timestamp '2024-01-01 12:00:00.5', '0050-01-01 12:00 BC'::timestamp;

-- Casts between the kinds and date.
-- @ordered
select id, ts::timestamptz, tz::timestamp, ts::date, d::timestamp, d::timestamptz from tk order by id;
select pg_typeof(now()::timestamp)::text, pg_typeof(localtimestamp)::text, localtimestamp <= now()::timestamp + interval '1 minute';

-- Type resolution.
-- @ordered
select id, coalesce(ts, d), case when id = 1 then ts else tz end, greatest(ts, d), least(ts, tz) from tk order by id;
select ts from tk where id = 1 union all select d from tk where id = 2;
select ts from tk where id = 1 union all select tz from tk where id = 2;
-- @notype
select array[timestamp '2024-01-01', date '2024-01-02'], array[timestamp '2024-01-01', timestamptz '2024-01-02 00:00+00'];

-- Comparison and arithmetic across the kinds.
-- @ordered
select id, ts = tz, ts < tz + interval '1 hour', ts = d, ts > '2024-02-29 11:00+05' from tk order by id;
-- @ordered
select id, ts - tz, ts - d, d - ts, ts + interval '1 month', d + interval '1 day', interval '1 day' + d, d - interval '1 hour' from tk where id < 5 order by id;
select id from tk where ts between '2024-02-29' and '2024-03-01';
select id from tk where ts in ('2024-02-29 12:00', '2024-01-01 00:00');
select id from tk where ts = timestamptz '2024-02-29 12:00:00+00';
select id from tk where d < ts;

-- Functions whose overload follows the kind.
-- @ordered
select id, date_trunc('month', ts), date_trunc('month', tz), date_trunc('month', d), date_trunc('hour', ts) from tk where id < 5 order by id;
-- @ordered
select id, extract(epoch from ts), extract(hour from ts), extract(julian from ts), date_part('dow', ts), date_part('epoch', ts) from tk order by id;
-- @ordered
select id, to_char(ts, 'YYYY-MM-DD HH24:MI:SS TZ|tz|OF|TZH|TZM'), to_char(tz, 'YYYY-MM-DD HH24:MI:SS TZ|tz|OF|TZH|TZM') from tk order by id;
-- @error 0A000
select extract(timezone from ts) from tk;
-- @error 0A000
select date_part('timezone_hour', timestamp '2024-01-01');
select extract(timezone from timestamp 'infinity'), extract(timezone from tz) from tk where id = 1;
select g from generate_series(timestamp '2024-01-01', timestamp '2024-01-01 02:00', '1 hour') g;
select g from generate_series(timestamp '2024-01-01', date '2024-01-02', '12 hours') g;
select g from generate_series(timestamp '2024-01-01', '2024-01-01 01:00', '30 min') g;
select g from generate_series(timestamp '2024-01-01', timestamptz '2024-01-01 01:00+00', '30 min') g;
select g from generate_series(date '2024-01-01', date '2024-01-02', '1 day') g;
select age(timestamp '2024-03-01', timestamp '2023-01-15 12:00'), isfinite(timestamp 'infinity');

-- The catalog.
-- @ordered
select attname, atttypid::regtype::text, format_type(atttypid, atttypmod) from pg_attribute where attrelid = 'tk'::regclass and attnum > 0 order by attnum;
-- @ordered
select column_name, data_type, udt_name, datetime_precision from information_schema.columns where table_name = 'tk' order by ordinal_position;

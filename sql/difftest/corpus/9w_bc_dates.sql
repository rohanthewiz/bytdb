-- BC dates and timestamps (N-115): input with a BC or AD era word, text
-- output with the year counted back from 1 BC and " BC" after
-- everything else, and the functions that read a BC year. Mostly
-- timestamptz and date; a timestamp without time zone (N-124) prints
-- the same text without the zone.

-- @setup
create table bc (id int primary key, d date, ts timestamptz);
insert into bc values (1, '0050-01-01 BC', '0050-01-01 12:30:00.25+00 BC'), (2, '0001-12-31 BC', '0001-12-31 23:59:59 BC'), (3, '0001-01-01', '0001-01-01 00:00:00+00'), (4, '4714-11-24 BC', '4714-11-24 00:00:00 BC'), (5, '0005-02-29 BC', '0005-02-29 06:00 BC');

-- @queries
-- @ordered
select id, d::text, ts::text from bc order by id;
-- @ordered
select id, d, ts from bc order by d;
select ('0001-01-01'::date - 1)::text, ('0001-01-01'::date - 366)::text;
select ('0001-01-01 00:00:00+00'::timestamptz - interval '50 years')::text;
select '0050-01-01 bc'::date::text, '0050-01-01BC'::date::text, '00500101 BC'::date::text, '2024-01-02 AD'::date::text;
select '0050-01-01T12:00:00 BC'::timestamptz::text, '0050-01-01 12:00:00+00 BC'::timestamptz::text;
select '0050-01-01 12:00:00.25 BC'::timestamp::text, '0050-01-01 12:00 BC America/New_York'::timestamp::text, timestamp '0001-12-31 23:59:59 BC' + interval '1 second';
select '0050-01-01 12:00 BC America/New_York'::timestamptz::text, '0050-01-01 12:00 America/New_York BC'::timestamptz::text;
select '0001-01-01 00:30:00+01'::timestamptz::text, '0001-01-01 00:30:00+01'::date::text;
select '0001-02-29 BC'::date::text, '0005-02-29 BC'::date::text;
-- @error 22008
select '0000-01-01'::date;
-- @error 22008
select '0000-01-01 BC'::date;
-- @error 22008
select '0002-02-29 BC'::date;
-- @error 22008
select '4714-11-23 BC'::date;
-- @error 22008
select '4714-11-23 BC'::timestamptz;
-- @ordered
select id, extract(year from d), extract(century from d), extract(decade from d), extract(millennium from d) from bc order by id;
-- Not row 4: its decade, century and millennium start before 4714-11-24
-- BC, which Postgres refuses as out of range (bytdb returns them).
-- @ordered
select id, date_trunc('year', ts)::text, date_trunc('decade', ts)::text, date_trunc('century', ts)::text, date_trunc('millennium', ts)::text from bc where id <> 4 order by id;
-- @ordered
select id, to_char(ts, 'YYYY-MM-DD BC') from bc order by id;
select make_date(-50, 1, 1)::text, make_date(-1, 2, 29)::text;
-- @error 22008
select make_date(0, 1, 1);
select date '0001-01-01' - date '0001-01-01 BC', '0050-01-01 BC'::date < '0049-01-01 BC'::date;
select array['0050-01-01 BC'::date]::text;
-- @ordered
select g::text from generate_series('0002-01-01 00:00:00+00 BC'::timestamptz, '0001-01-01 00:00:00+00'::timestamptz, interval '1 year') g;

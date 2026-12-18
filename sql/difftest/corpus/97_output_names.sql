-- Implicit output column names (N-087): difftest compares every
-- column's name with Postgres's. A cast falls back to its type's name
-- unless its operand names the column; CASE takes its ELSE's name when
-- that is a real name; a scalar subquery takes its output's name;
-- functions keep the name they were written with.

-- @setup
create table nm (id int primary key, n int, s text, b bool, ts timestamptz, d date);
insert into nm values (1, 5, 'x', true, '2024-01-01 00:00+00', '2024-01-02'), (2, null, null, null, null, null);

-- @queries
-- @ordered
select n::text, s::varchar, b::int, ts::date, d::timestamptz from nm order by id;
select 1::int, 1::integer, 1::bigint, 1::smallint, 1::int2, 1::int4, 1::int8;
select 1::real, 1::float4, 1::float8, 1::double precision, 1::float, 1::numeric, 1::decimal, 1::numeric(5,2);
select true::text, 'x'::text, 'x'::varchar, 'x'::character varying, 'x'::varchar(3), 't'::boolean, 't'::bool;
-- (Plain timestamp was timestamptz here until N-124 made it its own
-- type; 9y_timestamp_kinds.sql checks its values, and the modified
-- literals below its name.)
select '2024-01-01'::date, '2024-01-01'::timestamptz, '2024-01-01'::timestamp with time zone;
select date '2024-01-01', timestamptz '2024-01-01', timestamp with time zone '2024-01-01';
-- A typed literal may carry a type modifier (N-154). Only numeric's is
-- applied here (docs/gotchas.md), so the other values are ones their
-- modifier leaves alone.
select varchar(3) 'x', numeric(5,2) '12.345', decimal(3) '12.5', decimal( 10 , 2 ) '1.235';
select timestamp(3) '2024-01-01 12:00:00.125', timestamp(0) without time zone '2024-01-01',
  timestamp(3) with time zone '2024-01-01 12:00:00.5+05', timestamptz(6) '2024-01-01 12:00+00';
select '{a}'::text[], cast('1 day' as interval), cast(5 as text), '1'::interval hour, interval '1' hour;
select '0101'::bit(4), '01'::varbit, '01'::bit varying, '{}'::jsonb, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid;
select 1::bool::int, (1::int)::text, 'x'::text::varchar;
select -1::int, (-1)::int, - 1::int, -n::int from nm where id = 1;
-- @ordered
select case when n > 1 then 'big' else s end, case when n > 1 then 1 else 0 end, case n when 5 then n end from nm order by id;
-- @ordered
select case when b then n else n::int end, case when b then 1 else coalesce(n, 0) end from nm order by id;
-- @ordered
select n is distinct from 1, n is not distinct from null, b is true, b is not false, b is unknown from nm order by id;
select (select n from nm where id = 1), (select count(*) from nm), (select max(n) + 1 from nm), (select s as label from nm where id = 1);
-- @notype
select (select n from nm where id = 1 union select 7 order by 1 limit 1), exists (select 1 from nm), array[1, 2], array(select n from nm order by id);
select position('o' in 'foo'), strpos('foo', 'o'), every(b), bool_and(b), octet_length('ab'), bit_length('ab'), bit_length(B'101'), octet_length(B'101') from nm;
select now()::date = now()::date, current_date - current_date, coalesce(n, 0)::text from nm where id = 1;
select n + 1, -n, not b, s || 'y', 1, 'lit', null from nm where id = 1;

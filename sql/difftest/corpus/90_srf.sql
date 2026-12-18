-- Set-returning functions (N-077): generate_series (integer, numeric,
-- timestamp), unnest, regexp_matches and regexp_split_to_table, in FROM
-- (column naming, WITH ORDINALITY, multi-array unnest, scalar functions
-- as one-row tables, joins, correlated arguments) and in the select
-- list (Postgres 10+'s lock-step expansion, then ORDER BY / DISTINCT /
-- LIMIT over the expanded rows), with the placement errors.
-- Timestamps use timestamptz: bytdb has one timestamp type, which
-- renders with its zone.

-- @setup
create extension if not exists citext;
create table srf (id int primary key, n int, tags text[]);
insert into srf values (1, 2, '{a,b}'), (2, 3, '{c}'), (3, 0, null);

-- @queries
select * from generate_series(1, 3);
select * from generate_series(1, 2) g;
select g, g.g from generate_series(1, 2) g;
select * from generate_series(1, 2) as g(x);
select * from generate_series(1, 10, 3) x(n);
select * from generate_series(10, 1, -4);
select * from generate_series(1, 2) with ordinality;
select * from generate_series(1, 2) with ordinality as t;
select * from generate_series(1, 2) with ordinality as t(a, b);
select * from generate_series(4, 5) with ordinality as t(a);
select * from pg_catalog.generate_series(1, 2);
select * from unnest(array['a','b'], array['x','y','z']);
select * from unnest(array['a'], array['b']) as u(p);
select * from lower('ABC');
select * from lower(NULL) as l;
select * from upper('x') with ordinality;
select * from (select 1) s join generate_series(1, 2) g on g = 1;
select * from (values (1),(2)) v(x) left join generate_series(1, 1) g on g = x;
select g from generate_series(1, 3) g where g > 1 order by g desc limit 1;
select * from regexp_matches('a1b2', '\d', 'g') with ordinality;
select * from regexp_split_to_table('a,b', ',') as t(x) where x = 'b';
select count(*) from generate_series(1, 100);
-- Correlated: a FROM function re-runs per outer row.
-- @ordered
select id, (select count(*) from generate_series(1, n)) from srf order by id;
-- @ordered
select id, (select string_agg(g::text, ',') from generate_series(1, srf.n) g) from srf order by id;
select id from srf where exists (select 1 from unnest(tags) u where u = 'c');
-- @ordered
select (select count(*) from generate_series(1, n) n) from srf order by id;
select srf.id, g from srf, generate_series(1, 2) g;
select srf.id, g from srf join generate_series(1, 3) g on g <= srf.n;
-- The select list: lock-step, NULL padding, empty sets.
select generate_series(1, 3), generate_series(1, 2);
select generate_series(1, 3) + 10 as x, 'k';
select unnest(array['a', null, 'c']);
select generate_series(3, 1);
select generate_series(1, null);
select unnest(null::text[]);
select unnest('{}'::text[]);
select unnest('{x,"y z",NULL}'::text[]);
-- @ordered
select generate_series(1, 3) order by 1 desc;
-- @ordered
select distinct unnest(array['a','b','a']) order by 1;
-- @ordered
select generate_series(1, 10) limit 3 offset 2;
select generate_series(1, 2) union all select 9;
-- @ordered
select generate_series(1, 2) as g, generate_series(1, 2) as g2 order by g desc;
select 1 order by generate_series(1, 3);
select x, generate_series(1, x) from (values (1),(2),(0)) v(x);
select x, unnest(regexp_split_to_array(x, ',')) from (values ('a,b'),(''),(null)) v(x);
select id, unnest(tags) from srf;
-- @ordered
select n, generate_series(1, n) as s from srf order by n desc, s limit 3;
-- ARRAY(SELECT ...) of text is text[] (N-084).
select array(select unnest(array['b','a']) order by 1);
select 1 where 2 in (select generate_series(1, 3));
with s as (select generate_series(1, 3) g) select sum(g) from s;
-- generate_series's overloads.
select generate_series(1, 5, 2), generate_series(5, 1, -2);
select generate_series(1, '3');
select generate_series(9223372036854775806, 9223372036854775807);
select generate_series(1.0, 2.0, 0.5);
select generate_series(1, 3, 0.5);
select generate_series(0.1, 0.35, 0.1);
select generate_series('2024-01-01'::date, '2024-01-02'::date, '1 day');
select generate_series(timestamptz '2024-01-01 00:00+00', '2024-01-01 01:00+00', '30 min');
select generate_series(timestamptz '2024-01-01 00:00+00', 'infinity', '1 day') limit 2;
-- regexp_matches, regexp_split_to_table, and their citext versions.
select regexp_matches('foobarbequebaz', '(bar)(beque)');
select regexp_matches('foobarbequebazilbarfbonk', '(b[^b]+)(b[^b]+)', 'g');
select regexp_matches('abc', 'b');
select regexp_matches('abc', 'z');
select regexp_matches('abc', '(z)?b');
select regexp_matches('aBc', 'b', 'gi');
select regexp_matches('baaac', 'a*', 'g');
select regexp_split_to_table('the quick brown', '\s+');
select regexp_split_to_table('', ',');
select regexp_split_to_table('abc', '');
select regexp_split_to_table('abc', 'x*');
select regexp_split_to_table(null, ',');
select regexp_matches('ABab'::citext, 'a', 'g');
select regexp_matches('ABab'::citext, 'a', 'gc');
select regexp_split_to_table('aXbxc'::citext, 'x');
-- pg_typeof over a set function keeps the call, so the row still
-- expands (N-155). The types are ones both sides name alike: Postgres
-- types generate_series(1, 3) integer, bytdb bigint (int widths); and
-- as text, since Postgres's pg_typeof returns regtype and bytdb's text.
select pg_typeof(unnest(array['a', 'b']))::text;
select pg_typeof(generate_series(1::bigint, 3))::text, 'k';
select pg_typeof(generate_series(1::bigint, 2))::text, generate_series(1, 3);
select count(*) from (select pg_typeof(generate_series(1, 3))) s;
select x, pg_typeof(generate_series(1::bigint, x))::text from (values (1::bigint), (2)) v(x);
-- @error 0A000
select 1 where pg_typeof(generate_series(1, 2))::text = 'integer';
-- Errors.
-- @error 22023
select generate_series(1, 3, 0);
-- @error 22023
select generate_series(1.0, 3, 0);
-- @error 22023
select generate_series('NaN'::numeric, 3);
-- @error 22023
select generate_series(1, 'infinity'::numeric);
-- @error 22023
select generate_series(1, 3, 'NaN'::numeric);
-- @error 22023
select generate_series(timestamptz '2024-01-01', '2024-01-02', '0 days');
-- @error 22023
select generate_series(timestamptz '2024-01-01', '2024-01-02', 'infinity'::interval);
-- @error 22023
select regexp_split_to_table('abc', 'b', 'g');
-- @error 42883
select generate_series(1.5::float8, 3);
-- @error 42725
select generate_series('1', '3');
-- @error 42725
select unnest('{1,2}');
-- @error 42P10
select * from generate_series(1, 3) as g(a, b);
-- @error 42803
select * from count(1);
-- @error 0A000
select 1 where generate_series(1, 2) > 1;
-- @error 0A000
select count(generate_series(1, 3));
-- @error 0A000
select case when true then generate_series(1, 3) end;
-- @error 0A000
select coalesce(generate_series(1, 3), 0);
-- @error 0A000
select * from generate_series(1, generate_series(1, 2));
-- @error 0A000
values (generate_series(1, 2));
-- @error 0A000
update srf set n = generate_series(1, 2);
-- A FROM function reads an earlier FROM item: implicit LATERAL (N-083).
select x from (values (1),(2)) v(x), generate_series(1, x) g;
-- An aggregate query's select list and nested calls (N-083; more in
-- 9e_srf_grouped_nested.sql).
select count(*), generate_series(1, 2) from srf;
select generate_series(1, generate_series(1, 3));

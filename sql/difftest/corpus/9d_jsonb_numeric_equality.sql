-- jsonb numbers compare as numerics (N-099). Postgres compares the
-- numbers inside two jsonb documents as numeric values, so 1.0 = 1,
-- 1e3 = 1000 and -0 = 0, and everything keyed on jsonb (=, joins, IN,
-- DISTINCT, GROUP BY, set operations, window partitions, primary keys,
-- unique constraints, ON CONFLICT) treats them as one value, while each
-- document still prints its numbers as written. bytdb compared the
-- stored text before N-099, which keeps each number's spelling.

-- @setup
create table jn (id int primary key, j jsonb);
insert into jn values
  (1, '1'), (2, '1.0'), (3, '1.00'), (4, '1e0'), (5, '10e-1'),
  (6, '{"a": 1000}'), (7, '{"a": 1e3}'), (8, '{"a": 1.000e3}'),
  (9, '[1.5]'), (10, '[1.50]'), (11, '[15e-1]'),
  (12, '0'), (13, '-0'), (14, '-0.0'), (15, '0e10'),
  (16, '"1.0"'), (17, '"1"'),
  (18, '{"a": [1, {"b": 2.0}]}'), (19, '{"a": [1.0, {"b": 2}]}'),
  (20, '100000000000000000000000'), (21, '1e23'),
  (22, '0.00000000000000000000000000001'), (23, '1e-29');
create table ju (j jsonb primary key, u jsonb unique, n int);
insert into ju values ('{"a": 1.50}', '1', 1), ('[2]', '2.0', 2);

-- @queries
select '1.0'::jsonb = '1'::jsonb, '{"a":1e3}'::jsonb = '{"a":1000}'::jsonb, '[1.50]'::jsonb = '[1.5]'::jsonb, '-0'::jsonb = '0'::jsonb;
select '1.0'::jsonb <> '1'::jsonb, '"1.0"'::jsonb = '"1"'::jsonb, '1'::jsonb = '"1"'::jsonb, '1.01'::jsonb = '1.1'::jsonb;
select '{"a":1.0}'::jsonb is distinct from '{"a":1}'::jsonb, nullif('1.0'::jsonb, '1'::jsonb);
select id, j from jn where id in (2, 7, 10, 14, 21) order by id;
select id from jn where j = '1' order by id;
select id from jn where j = '{"a": [1, {"b": 2}]}' order by id;
select id from jn where j in ('{"a": 1000}', '[1.5]', '-0.000') order by id;
select id from jn where j in (select '1.0'::jsonb) order by id;
select id from jn where j -> 'a' = '1e3' order by id;
select a.id, b.id from jn a join jn b on a.j = b.j and a.id < b.id order by a.id, b.id;
select count(*), count(distinct j) from jn;
select count(*) from (select distinct j from jn) s;
select min(id), max(id), count(*) from jn group by j order by min(id);
select count(*) from (select j from jn where id <= 5 union select j from jn where id between 12 and 15) s;
select count(*) from (select j from jn intersect select '1'::jsonb) s;
select count(*) from (select j from jn except select '1'::jsonb) s;
select id, rank() over (partition by j order by id), count(*) over (partition by j) from jn order by id;
select id, case j when '1' then 'one' when '0' then 'zero' else 'other' end from jn order by id;
select '{"a":1.0}'::jsonb @> '{"a":1}', '[1.50, 2]'::jsonb @> '[1.5]', '{"a":1e3}'::jsonb <@ '{"a":1000, "b":1}';
-- @error 23505
insert into ju values ('{"a": 1.5}', '3', 3);
-- @error 23505
insert into ju values ('{"b": 1}', '1.0', 3);
-- @error 23505
insert into ju values ('[2.00]', '9', 3);
insert into ju values ('{"a": 1.500}', '7', 7) on conflict (j) do update set n = excluded.n;
select j, u, n from ju where j = '{"a": 1.5}';
insert into ju values ('[3]', '2', 8) on conflict (u) do nothing;
select count(*) from ju;
update ju set u = '1.0' where n = 7;
select j, u from ju where u = '1';
-- @error 23505
update ju set u = '2e0' where n = 7;

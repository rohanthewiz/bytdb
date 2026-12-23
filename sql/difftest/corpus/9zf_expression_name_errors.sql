-- A name inside an expression that does not resolve is refused when the
-- statement starts, whatever the data (N-184). The tables n0 and m0 are
-- empty, or the expression sits where nothing evaluates it, so only
-- analysis can catch it. 9v covers the same names inside subqueries.

-- @setup
create table n0 (id int primary key, x int, y int);
create table m0 (id int primary key, x int, z int);
create table n1 (id int primary key, x int, y int);
insert into n1 values (1, 1, 10), (2, null, 20);

-- @queries
-- The select list, WHERE, GROUP BY, HAVING, ORDER BY and windows.
-- @error 42703
select case when nosuch = 1 then 1 end from n0;
-- @error 42702
select 1 from n0, m0 where id in (1, 2);
-- @error 42P01
select q.id + 1 from n0;
-- @error 42703
select 1 from n1 where true or nosuch in (1);
-- @error 42703
select coalesce(1, nosuch) from n1;
-- @error 42703
select count(*) from n0 group by nosuch + 1;
-- @error 42703
select x, count(*) from n0 group by x having nosuch in (1);
-- @error 42703
select sum(x) filter (where nosuch in (1)) from n0;
-- @error 42703
select id from n0 order by nosuch + 1;
-- @error 42703
select id as q from n0 order by q + 1;
-- @error 42703
select row_number() over (partition by nosuch) from n0;
-- @error 42703
select 1 from n0 union all select nosuch + 1 from n0;
-- @error 42703
with w as (select nosuch + 1 as k from n0) select 1;
-- @error 42703
select 1 from n0 join m0 on nosuch in (1);
-- A statement with no FROM.
-- @error 42703
select case when true then 1 else nosuch end;
-- @error 42703
select nosuch + 1 where false;
-- @error 42P01
select q.id + 1 where false;
-- @error 42703
values (case when true then 1 else nosuch end);
-- UPDATE, DELETE and INSERT.
-- @error 42703
update n0 set y = nosuch;
-- @error 42703
update n1 set y = nosuch + 1 where false;
-- @error 42702
update n0 set y = id from m0;
-- @error 42703
delete from n0 where nosuch in (1, 2);
-- @error 42702
delete from n0 using m0 where id in (1, 2);
-- @error 42703
delete from n0 returning nosuch + 1;
-- @error 42703
insert into n0 (id, x) select id, nosuch + 1 from m0;
-- @error 42703
insert into n0 (id) values (1) on conflict (id) do update set y = nosuch + 1;
-- A bare name in DO UPDATE's SET or WHERE. The query gives no row, so the
-- tables stay the same on both sides.
-- @bytdb: a bare name in DO UPDATE is the existing row's; Postgres finds it ambiguous (42702) (docs/gotchas.md)
insert into n0 (id) select 1 from n1 where false on conflict (id) do update set y = y + 1;
-- @bytdb: a bare name in DO UPDATE is the existing row's; Postgres finds it ambiguous (42702) (docs/gotchas.md)
insert into n0 (id) select 1 from n1 where false on conflict (id) do update set y = n0.y + 1 where x = 1;
-- @error 42702
insert into n0 (id) select 1 from n1 where false on conflict (id) do update set y = (select y + 1);
-- A VALUES row does not see the target's columns.
-- @error 42703
insert into n0 (id, x) values (1, case when true then 1 else id end);
-- Functions in FROM, LATERAL and a star body, inside a subquery that no
-- row reaches.
-- @error 42703
select * from n0, generate_series(1, nosuch) g;
-- @error 42702
select * from n0, m0, generate_series(1, id) g;
-- @error 42703
select (select g from generate_series(1, nosuch) g limit 1) from n0;
-- @error 42703
select (select v from lateral (select nosuch + 1 as v from m0) s) from n0;
-- @error 42703
select (select count(*) from (select * from m0 where nosuch in (1)) d) from n0;
-- Names that do resolve keep working.
select id + 1 as x from n1 order by x + 1;
select (select n1.id + 1) from n1;
select (select sum(k) from (select 1 + n1.id as k) d) from n1;
select (select count(*) from (select m0.*, n1.x + 1 as q from m0 where n1.y in (10)) d) from n1;
-- The derived table's column is an integer, by the outer column it reads.
select (select d.k + 1 from (select coalesce(n1.x, i.y) as k from n1 i where i.id = 1) d) from n1;
select (select count(*) from n0, generate_series(1, n1.id) g) from n1;
select n1.id, g from n1, generate_series(1, n1.id) g;
insert into n0 (id, x) values (1, 1) returning id + x;
insert into n0 (id, x) values (1, 5) on conflict (id) do update set x = excluded.x + n0.x returning x;

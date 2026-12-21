-- An aggregate written in a subquery whose columns are all an enclosing
-- query's belongs to that query (N-105): it is computed per group of
-- the enclosing query, makes an ungrouped one an aggregate query, and
-- the subquery reads it as a constant, wherever in the subquery it
-- sits. Where the enclosing query may not aggregate (WHERE, GROUP BY,
-- JOIN conditions, inside its own aggregate, UPDATE, DELETE, RETURNING)
-- it is refused as Postgres refuses it.

-- @setup
create table oa (x int, n int, k int primary key);
insert into oa values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table oa2 (id int primary key, x int, y int);
insert into oa2 values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8);
create table oa3 (z int primary key);
insert into oa3 values (100), (200);

-- @queries
select x, (select sum(oa.n)) from oa group by x;
select (select sum(oa.n)) from oa;
select (select sum(oa.n)) from oa where false;
select (select count(*)) from oa;
select x, (select max(oa.n) + min(oa2.y) from oa2 where oa2.x = oa.x) from oa group by x;
-- The call's own FILTER, ORDER BY and DISTINCT.
select (select sum(oa.n) filter (where oa.x = 1)) from oa;
select x, (select string_agg(oa.n::text, ',' order by oa.n)) from oa group by x;
select x, (select count(distinct oa.n)) from oa group by x;
select x, (select bool_and(oa.n > 15)) from oa group by x;
-- In the enclosing query's HAVING and ORDER BY.
select x from oa group by x having (select sum(oa.n)) > 15;
-- @ordered
select x from oa group by x order by (select sum(oa.n)) desc nulls last, 1;
select (select sum(oa.n)) from oa group by x having count(*) > 1;
-- Anywhere in the subquery: WHERE, FILTER, ORDER BY, GROUP BY, HAVING,
-- beside a window, inside the subquery's own aggregate.
select x, (select count(*) from oa2 where oa2.y * 3 < sum(oa.n)) from oa group by x;
select x, (select count(*) from oa2 where oa2.x = oa.x and oa2.y > min(oa.k)) from oa group by x;
select x, (select sum(oa.n) where sum(oa.n) > 25) from oa group by x;
select (select max(oa2.y) filter (where oa2.y < sum(oa.n) / 5) from oa2) from oa;
select x, (select oa2.y from oa2 order by abs(oa2.y - avg(oa.n) / 3) limit 1) from oa group by x;
select x, (select count(*) from oa2 group by sum(oa.n)) from oa group by x;
select x, (select 1 from oa2 having sum(oa.n) > 0 limit 1) from oa group by x;
select x, (select max(oa.n) + row_number() over () from oa2 limit 1) from oa group by x;
select x, (select sum(oa2.y + max(oa.n)) from oa2) from oa group by x;
select x, (select sum(oa2.y + (select max(oa.n))) from oa2) from oa group by x;
-- Every subquery kind; two levels down; an owner that is itself a
-- correlated subquery.
select x, exists (select 1 from oa2 where oa2.y > avg(oa.n)) from oa group by x;
select x, 30 in (select sum(oa.n)) from oa group by x;
-- @notype (an array of bigint is text[] here, docs/features.md)
select x, array(select sum(oa.n) from oa2 where oa2.x = oa.x) from oa group by x;
select x, (select (select sum(oa.n))) from oa group by x;
select k, (select (select sum(g.n)) from oa g where g.x = oa.x) from oa;
select k, (select (select count(g.k)) from oa g where g.x = oa.x) from oa;
select k, (select (select max(g.n) + oa.k) from oa g where g.x = oa.x) from oa;
-- One accumulator for equal calls; windows over the groups; a set
-- operation's arms each their own query.
select sum(n), (select sum(oa.n)) from oa;
select x, sum((select sum(oa.n))) over () from oa group by x;
select x, (select sum(oa.n)), rank() over (order by x desc) from oa group by x;
select (select sum(oa.n)) from oa union all select (select max(oa2.y)) from oa2;

-- @error 42803
select x from oa where (select sum(oa.n)) > 0;
-- @error 42803
select count(*) from oa group by (select sum(oa.n));
-- @error 42803
select sum((select sum(oa.n))) from oa;
-- @error 42803
select (select sum(max(oa.n))) from oa;
-- @error 42803
select count(*) from oa join oa2 on oa2.y < (select sum(oa.n));
-- @error 42803
select * from oa, lateral (select sum(oa.n)) s;
-- @error 42803
update oa set n = (select sum(oa.n));
-- @error 42803
delete from oa where n = (select max(oa.n));
-- @error 42803
insert into oa values (9, 9, 9) returning (select sum(oa.n));
-- @error 42803
insert into oa values (1, 5, 1) on conflict (k) do update set n = (select sum(oa.n));
-- @error 42803
select k, (select count(oa.k) from oa2 group by x limit 1) from oa;
-- @error 42803
select x, (select sum(oa.n) + oa.k) from oa group by x;
-- @error 42803
select * from oa where count(*) > 1;
-- @error 42803
select sum(count(*)) from oa;
-- @error 42803
select count(*) filter (where sum(n) > 1) from oa;
-- The subquery is no aggregate query once its call has moved out.
-- @error
select x, (select sum(oa.n) from oa2) from oa group by x;

-- N-164: the move reaches into the subquery's FROM: a derived table
-- (nested, under EXISTS, a UNION arm, a star body, one with no row), a
-- FROM function's argument and a LATERAL body.
-- @queries
select x, (select s from (select sum(oa.n) s) dt) from oa group by x;
select (select s from (select sum(oa.n) s) dt) from oa;
select x, (select s + 1 from (select sum(oa.n) s, 1 z) dt) from oa group by x;
select x, (select s from (select sum(oa.n) s) dt where s > 25) from oa group by x;
select x, (select count(*) from (select oa2.x, sum(oa.n) s from oa2 group by oa2.x) dt) from oa group by x;
select x, (select s from (select sum(oa.n) s union all select 0) dt order by 1 desc limit 1) from oa group by x;
select x, (select s from (select s from (select sum(oa.n) s) d1) d2) from oa group by x;
select x, (select (select s from (select sum(oa.n) s) d2)) from oa group by x;
select x, exists (select 1 from (select sum(oa.n) s) d where s > 25) from oa group by x;
select x from oa group by x having (select s from (select sum(oa.n) s) d) > 15;
-- @ordered
select x from oa group by x order by (select s from (select sum(oa.n) s) d) desc nulls last, 1;
select x, (select count(*) from oa2 where oa2.y < (select s from (select sum(oa.n) s) d)) from oa group by x;
select x, (select count(*) from (select sum(oa.n) s where false) d) from oa group by x;
select x, (select count(*) from (select sum((select oa.n)) s where false) d) from oa group by x;
select (select s from (select sum((select oa.n)) s) d) from oa;
select x, (select c from (select count(*) c) d) from oa group by x;
select x, (select g from generate_series(1, sum(oa.n)::int) g order by g desc limit 1) from oa group by x;
select x, (select l.s from oa2, lateral (select sum(oa.n) s) l limit 1) from oa group by x;
-- @error 42803
select x from oa where (select s from (select sum(oa.n) s) d) > 0;
-- @error 42803
select count(*) from oa group by (select s from (select sum(oa.n) s) d);
-- @error 42803
select sum((select s from (select sum(oa.n) s) d)) from oa;
-- @error 42803
select * from oa, lateral (select s from (select sum(oa.n) s) d) l;
-- @error
select x, (select s from (select sum(oa.n) s from oa2) dt) from oa group by x;

-- N-164: a call whose argument, FILTER or ORDER BY holds a subquery
-- counts the columns that subquery reads toward its level, each by how
-- far out of the call it reaches.
-- @queries
select x, (select sum(oa.n + (select 0))) from oa group by x;
select x, (select sum(oa.n + (select oa.k))) from oa group by x;
select x, (select sum((select oa.n))) from oa group by x;
select (select sum(oa.n + (select 1))) from oa;
select x, (select (select sum(oa.n + (select 0)))) from oa group by x;
select x, (select sum(oa.n + (select max(oa3.z) from oa3))) from oa group by x;
select x, (select sum(oa.n * (select count(*) from oa2 where oa2.x = oa.x))) from oa group by x;
select x, (select count(*) filter (where oa.n > (select 15))) from oa group by x;
select x, (select count(*) filter (where exists (select 1 from oa3 where oa3.z > oa.n * 9))) from oa group by x;
select x, (select string_agg(oa.n::text, ',' order by (select -oa.n))) from oa group by x;
select x, (select count(*) from oa2 where oa2.y * 3 < sum(oa.n + (select 0))) from oa group by x;
select x, (select sum(oa.n + (select v from (select 1 as v) d))) from oa group by x;
select x, (select sum(oa.n + (select oa3.z as w from oa3 order by w limit 1))) from oa group by x;
select k, (select sum(oa.n + (select oa2.y)) from oa2) from oa;
select k, (select sum(oa.n + (select 1 from oa3 where oa3.z > oa2.y limit 1)) from oa2) from oa;
select (select avg(oa.n + (select 0))) from oa;
-- @error 42803
select x, (select sum(oa.n + (select oa2.y)) from oa2) from oa group by x;
-- @error 42803
select (select sum(oa.n + (select max(oa.k)))) from oa;
-- @error 42803
select x from oa where (select sum(oa.n + (select 0))) > 0;

-- Where bytdb's move still does not reach, the call stays refused
-- (0A000), never folded over the subquery's rows (docs/gotchas.md): one
-- that holds a call of a level further out than its own.
-- @todo N-165: a call holding a further-out level's call stays refused
select x, (select (select sum(oa2.y + max(oa.n))) from oa2 limit 1) from oa group by x;
-- @todo N-165: a call holding a further-out level's call stays refused
select x, (select (select sum(oa2.y + (select max(oa.n)))) from oa2 limit 1) from oa group by x;

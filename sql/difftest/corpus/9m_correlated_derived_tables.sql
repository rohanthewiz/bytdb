-- A derived table inside a subquery reading the enclosing query's row
-- (N-103). Derived tables hoist to statement-level CTEs; one from an
-- expression subquery that cannot materialize up front is deferred
-- and materialized per run of its subquery, typed against the scopes
-- enclosing it.

-- @setup
create table cdt (x int, n int, k int primary key);
insert into cdt values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table cdt3 (id int primary key, y int);
insert into cdt3 values (1, 10), (2, 20), (3, 30);

-- @queries
select x, (select count(*) from (select c2.n from cdt c2 where c2.x = cdt.x) s) from cdt;
select k, (select max(s.n) from (select c2.n from cdt c2 where c2.x = cdt.x and c2.k <> cdt.k) s) from cdt;
select k, exists (select 1 from (select cdt3.y from cdt3 where cdt3.y = cdt.n) s) from cdt;
select k, cdt.n in (select s.y from (select cdt3.y from cdt3 where cdt3.y >= cdt.n) s) from cdt;
-- @notype (an ARRAY subquery is text[] here)
select k, array(select s.y from (select cdt3.y from cdt3 where cdt3.y > coalesce(cdt.n, 0)) s order by 1) from cdt;
select k, (select count(*) from (select * from (select cdt3.y from cdt3 where cdt3.y > cdt.n) a) b) from cdt;
select k, (select sum(s.y) from (select cdt3.y from cdt3 where cdt3.y > cdt.n union all select cdt.n) s) from cdt;
select k, (select count(*) from (select cdt3.y, (select count(*) from (select 1 from cdt c4 where c4.n = cdt3.y and c4.x = cdt.x) z) c from cdt3) s where s.c > 0) from cdt;
select k, (select s.y from (select cdt3.y from cdt3 order by abs(cdt3.y - cdt.n) limit 1) s) from cdt;
select k, (select count(*) from (select c2.n from cdt c2 where c2.x = cdt.x) s join cdt3 on cdt3.y = s.n) from cdt;
select x, (select count(*) from (select c2.n from cdt c2 where c2.x = cdt.x) s) from cdt group by x;
select x, (select count(*) from (select c2.n from cdt c2 where c2.x = cdt.x) s) from cdt where false;
select k, (select count(*) from (select 1 from cdt3) s) from cdt;
select k, (select count(*) from (select cdt3.y / 0 from cdt3 where cdt3.y > cdt.n) s) from cdt where k = 4;
-- @error 42703
select k, (select count(*) from (select nope from cdt3 where cdt3.y > cdt.n) s) from cdt;

-- A derived table in a derived table, typed from the FROM inside the
-- subquery against its real scopes; a star over it described from the
-- typed body (N-164).
-- @queries
select (select max(five) from (select * from (select cdt.n, 5 as five) d1) d2) from cdt;
select (select n from (select * from (select cdt.n, 5 as five) d1) d2) from cdt;
select (select count(*) from (select * from (select cdt.n) d1) d2) from cdt;
select (select s from (select s from (select cdt.n * 2 as s) d1) d2) from cdt;
-- A bare ORDER BY name a subquery's item is aliased to is that output
-- column, even where the enclosing query has a column of that name.
select (select cdt3.y as w from cdt3 order by w desc limit 1) from cdt;
select (select cdt3.y as k from cdt3 order by k desc limit 1) from cdt;
select (select cdt.k as kk from cdt3 order by kk limit 1) from cdt;
select (select cdt.k from cdt3 order by k limit 1) from cdt;

-- A column only a derived table inside a subquery reads, where the table
-- is scanned by a query other than the statement's own body: a UNION arm,
-- a WITH entry, a derived table, a subquery, a LATERAL body (N-167; it
-- read as NULL).
-- @queries
select 0, 2 union all select k, (select s from (select cdt.n s) e)::int from cdt;
with c as (select k, (select s from (select cdt.n s) e)::int s from cdt) select * from c;
select * from (select k, (select s from (select cdt.n s) e)::int s from cdt) q;
select k, (select max((select s from (select cdt3.y s) e)::int) from cdt3 where cdt3.id >= cdt.x) from cdt;
select k, (select sum((select s from (select cdt3.y s) e)::int) from cdt3) from cdt;
select k, 20 in (select (select s from (select cdt3.y s) e)::int from cdt3) from cdt;
select k, array(select (select s from (select cdt3.y s) e)::int::text from cdt3 where cdt3.id >= cdt.x) from cdt;
select k, (select count(*) from cdt3 where (select s from (select cdt3.y s) e)::int > 15 and cdt3.id >= cdt.x) from cdt;
select k, l.m from cdt, lateral (select max((select s from (select cdt3.y s) e)::int) m from cdt3 where cdt3.id >= cdt.x) l;
select 0, 2 union all select k, (select s from (select t from (select cdt.n t) e1) e2(s))::int from cdt;
select 0, 2 union all select k, (select (select s from (select cdt.n s) e))::int from cdt;
select 0, 2 union all select k, (select count(*) from (select 1 from cdt3 where cdt3.y > cdt.n) e) from cdt;

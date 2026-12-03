-- An aggregate in a correlated subquery whose arguments read the
-- enclosing query's columns beside the subquery's own (N-105, part).
-- The aggregate is the subquery's, and the outer column a constant per
-- run. An aggregate reading only outer columns belongs to the enclosing
-- query in Postgres; bytdb refuses it (0A000), pinned @todo N-105.

-- @setup
create table ca (x int, n int, k int primary key);
insert into ca values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table ca2 (id int primary key, x int, y int);
insert into ca2 values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8);

-- @queries
select k, (select sum(ca2.y * ca.k) from ca2) from ca;
select k, (select sum(ca2.y) filter (where ca2.x = ca.x) from ca2) from ca;
select k, (select max(ca2.y + ca.n) from ca2 where ca2.x = ca.x) from ca;
select k, (select string_agg(ca2.y::text, ca.k::text) from ca2) from ca;
select k, (select count(distinct ca2.y % ca.k) from ca2) from ca;
-- @notype (array_agg is text[] here, docs/features.md)
select k, (select array_agg(ca2.y order by ca2.y * ca.k desc) from ca2) from ca;
select k, (select avg(y + k) from ca2) from ca;
select k, (select sum(ca2.y * ca.k)::text || 'x' from ca2) from ca;
-- Grouped subqueries: an outer column in an aggregate, in a key, beside
-- a window over the groups, in HAVING.
select k, (select sum(y * ca.k) from ca2 group by x order by 1 desc limit 1) from ca;
select k, (select x + ca.k from ca2 group by x order by 1 limit 1) from ca;
select k, (select count(*) over () + ca.k from ca2 group by x limit 1) from ca;
select k, (select max(y) from ca2 group by x having sum(y) > ca.k * 3 order by 1 limit 1) from ca;
select k, (select x from ca2 group by x, ca.k order by 1 limit 1) from ca;
-- Two levels down; and the subquery of an aggregate query.
select k, (select count(*) from ca2 where ca2.y > (select sum(c3.n * ca.k) from ca c3)) from ca;
select x, (select sum(ca2.y * ca.x) from ca2) from ca group by x;
-- @todo N-105: an aggregate whose arguments are all outer columns belongs to the outer query
select (select sum(ca.n)) from ca;
-- @todo N-105: an aggregate whose arguments are all outer columns belongs to the outer query
select x, (select sum(ca.n) from ca2 where ca2.id = 1) from ca group by x;

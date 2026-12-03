-- A subquery in an aggregate query reading the enclosing query's columns
-- (N-102). A grouped column — one GROUP BY names by itself — has one
-- value per group, so the subquery reads it; any other column is
-- Postgres's 42803, "subquery uses ungrouped column ... from outer
-- query", from every place a group-phase subquery sits: the select list,
-- HAVING, ORDER BY, and a window over groups.

-- @setup
create table gs (x int, n int, k int primary key);
insert into gs values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table gs2 (id int primary key, x int, y int);
insert into gs2 values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8);

-- @queries
-- The per-group lookup, and the same read from HAVING and ORDER BY.
select x, (select count(*) from gs g2 where g2.x = gs.x) from gs group by x;
select x, count(*) from gs group by x having count(*) <= (select count(*) from gs2 where gs2.x = gs.x);
-- @ordered
select x from gs group by x order by (select sum(y) from gs2 where gs2.x = gs.x) desc;
-- EXISTS, IN, a nested subquery, two keys, a key named by position.
select x, exists (select 1 from gs2 where gs2.x = gs.x and gs2.y > 5) from gs group by x;
select x, x in (select gs2.x from gs2 where gs2.y = gs.x + 4) from gs group by x;
select x, (select (select gs.x + gs2.y) from gs2 where gs2.x = gs.x limit 1) from gs group by x;
select x, n, (select count(*) from gs2 where gs2.x = gs.x and gs.n is not null) from gs group by x, n;
select x, count(*), (select count(*) from gs2 where gs2.x = gs.x) from gs group by 1;
-- A set function over the subquery's value expands each group.
select x, generate_series(1, (select count(*)::int from gs2 where gs2.x = gs.x)) from gs group by x;
-- A subquery inside an aggregate's argument runs per input row, where
-- every column is readable.
select x, sum((select count(*) from gs2 where gs2.x = gs.x and gs2.y > gs.n / 10)) from gs group by x;
-- Windows over groups: the group row holds keys then aggregates, so a
-- grouped column that is not the table's first must still read its key.
select n, (select gs.n), row_number() over (order by n) from gs group by n;
select n, rank() over (order by (select gs.n) desc) from gs group by n;
select x, rank() over (order by (select sum(y) from gs2 where gs2.x = gs.x)) from gs group by x;
select n, count(*), sum(x), (select gs.n) from gs group by n;
-- Joins: a key from the second table, a USING key, a NULL group.
select gs2.y, (select count(*) from gs g3 where g3.x = gs2.x and g3.n is not null) from gs join gs2 on gs.x = gs2.x group by gs2.y, gs2.x;
select x, (select gs.x + 0) from gs join gs2 using (x) group by x;
select gs2.x, (select count(*) from gs where gs.x = gs2.x) from gs2 left join gs on false group by gs2.x;
-- An aggregate subquery between: its own grouped column, and the
-- outermost query's row.
select gs.k, (select (select gs.x * 100 + gs2.x) from gs2 group by gs2.x order by 1 limit 1) from gs;
-- Without GROUP BY an uncorrelated subquery still reads nothing ungrouped.
select count(*), (select count(*) from gs2) from gs;

-- Ungrouped references: 42803.
-- @error 42803
select x, (select count(*) from gs g2 where g2.x = gs.n) from gs group by x;
-- @error 42803
select x, (select n from gs2 limit 1) from gs group by x;
-- @error 42803
select x + 1, (select gs.x) from gs group by x + 1;
-- @error 42803
select count(*), (select gs.x) from gs;
-- @error 42803
select x, (select gs.n), row_number() over () from gs group by x;
-- @error 42803
select n, count(*), (select gs.x), row_number() over () from gs group by n;
-- @error 42803
select a.x, (select a.n) from gs as a group by a.x;
-- @error 42803
select gs2.y, (select gs.k) from gs join gs2 on gs.x = gs2.x group by gs2.y;
-- @error 42803
select x, (select gs2.x + 0) from gs join gs2 using (x) group by x;
-- @error 42803
select gs.k, (select (select gs2.y) from gs2 group by gs2.x limit 1) from gs;
-- @error 42803
select n from gs group by x;

-- @bytdb: an ungrouped reference fails when it evaluates, not when the query is parsed, so one that never evaluates does not fail (docs/gotchas.md)
select x, (select gs.n from gs2 where false) from gs group by x;
-- @todo N-106: a primary-key column in GROUP BY does not make the table's other columns readable
select k, (select gs.n) from gs group by k;
-- @todo N-106: a primary-key column in GROUP BY does not make the table's other columns readable
select k, n from gs group by k;
-- @todo N-105: an aggregate whose arguments are all outer columns belongs to the outer query
select x, (select sum(gs.n)) from gs group by x;

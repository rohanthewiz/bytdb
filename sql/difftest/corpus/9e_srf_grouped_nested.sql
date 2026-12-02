-- Set-returning functions in aggregate and window queries, in GROUP BY,
-- and nested in another's arguments (N-083). The select list's calls
-- expand after grouping, HAVING and windows, before DISTINCT, ORDER BY
-- and LIMIT (Postgres's ProjectSet above Agg and WindowAgg); a GROUP BY
-- call expands each input row before grouping (ProjectSet below Agg);
-- nested calls stack one level per depth, each level in lock-step.

-- @setup
create table sg (id int primary key, x int, n int);
insert into sg values (1, 1, 2), (2, 1, 3), (3, 2, 1), (4, 3, 0);

-- @queries
-- bytdb has one array type, text[] (docs/gotchas.md), so an unnest of an
-- integer array is text here: those lines skip the type comparison.
-- The aggregate select list.
-- @ordered
select x, generate_series(1, count(*)::int) from sg group by x order by x, 2;
-- @ordered
-- @notype
select unnest(array_agg(x order by x)) from sg;
select generate_series(1, 3), count(*) from sg;
select x, generate_series(1, 2) from sg group by x having count(*) > 1;
select x, generate_series(1, 0) from sg group by x;
-- @notype
select unnest(array_agg(x)) from sg where false;
select generate_series(1, count(*)::int);
-- @notype
select unnest(array[1, 2]), count(*);
-- @notype
select x, unnest(array_agg(n order by n)) from sg group by x;
select x, generate_series(1, max(n)) + count(*) from sg group by x;
-- ORDER BY, OFFSET and LIMIT count expanded rows.
-- @ordered
select x, generate_series(1, sum(n)::int) g from sg group by x order by g desc, x limit 4;
-- @ordered
select x, generate_series(1, 3) from sg group by x order by x, 2 limit 4 offset 1;
-- @ordered
select x from sg group by x order by generate_series(1, 2), x;
-- @ordered
select x, generate_series(1, 2) g from sg group by x order by 2 desc, 1;
-- @ordered
select distinct generate_series(1, count(*)::int) from sg group by x order by 1;
-- @ordered
select distinct x, generate_series(1, 2) from sg group by x order by 1, 2;
-- Windows see the unexpanded rows.
-- @ordered
select x, n, generate_series(1, 2) g, count(*) over () c, row_number() over (order by x, n) r from sg order by r, g;
-- @ordered
select x, generate_series(1, 2) g, rank() over (order by x) r from sg group by x order by x, g;
select id, generate_series(1, 2), sum(n) over (order by id) from sg;
-- GROUP BY: rows expand before grouping.
select generate_series(1, n) g, count(*) from sg group by g;
select generate_series(1, n) g, count(*), sum(x) from sg group by 1;
select generate_series(1, n) + 10 g, count(*) from sg group by generate_series(1, n) + 10;
select count(*) from sg group by generate_series(1, 2);
select generate_series(1, 2) g from sg group by g;
select generate_series(1, 2), count(*) from sg where false group by 1;
select generate_series(1, 2) a, generate_series(1, 3) b, count(*) from sg group by 1, 2;
select generate_series(1, 3) a, count(*) from sg group by generate_series(1, 3), generate_series(1, 2);
select generate_series(1, n) g, count(*) from sg group by g having count(*) > 1;
select generate_series(1, n) g, count(*), rank() over (order by count(*) desc) from sg group by g;
select generate_series(1, n) g, generate_series(1, 2) h, count(*) from sg group by g;
select generate_series(1, 2) g, count(*), generate_series(1, count(*)::int) h from sg group by g;
select unnest(array['a', 'b', 'a']) u, count(*) from sg group by u;
-- Nesting.
-- @ordered
select generate_series(1, generate_series(1, 3));
-- @ordered
select generate_series(1, 2) a, generate_series(1, generate_series(1, 3)) b;
-- @ordered
-- @notype
select generate_series(1, 3) a, unnest(array[generate_series(1, 2)]) b;
-- @ordered
select generate_series(1, generate_series(1, generate_series(1, 2)));
select 1 order by generate_series(1, generate_series(1, 2));
-- @ordered
select x, generate_series(x, generate_series(1, n)) from sg order by id;
-- @ordered
select generate_series(1, generate_series(1, 3)) limit 4;
-- @ordered
select generate_series(1, generate_series(1, count(*)::int)) from sg;
select generate_series(1, generate_series(1, 2)) g, count(*) from sg group by 1;
select generate_series(1, generate_series(1, 2)) from sg group by 1;
select unnest(regexp_split_to_array(unnest(array['a,b', 'c']), ','));
-- A correlated subquery that aggregates and expands.
-- @notype
select x, array(select generate_series(1, count(*)::int) from sg s2 where s2.x = sg.x) from sg;
-- Still refused, as Postgres refuses them.
-- @error 0A000
select case when count(*) > 0 then generate_series(1, 2) end from sg;
-- @error 0A000
select sum(generate_series(1, 2)) from sg;
-- @error 0A000
select lag(x, generate_series(1, 2)) over () from sg;
-- @error 0A000
select 1 from sg group by case when true then generate_series(1, 2) end;
-- @error 0A000
select 1 from sg group by x having generate_series(1, 2) > 1;
-- Postgres expands these before the window runs; bytdb does not.
-- @bytdb: set functions in a window's PARTITION BY or ORDER BY are not implemented
select count(*) over (partition by generate_series(1, 2)) from sg;

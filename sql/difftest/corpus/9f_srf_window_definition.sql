-- Set-returning functions in a window's PARTITION BY or ORDER BY (N-101).
-- Postgres computes those expressions below the WindowAgg, so the rows
-- expand before any window runs (a ProjectSet under it), and a select
-- item equal to a whole definition expression reads its value rather
-- than expanding again. A set function in a frame offset stays refused.

-- @setup
create table swd (id int primary key, x int, n int);
insert into swd values (1, 1, 10), (2, 1, 20), (3, 2, 30), (4, 3, 40);

-- @queries
-- Every window sees the expanded rows, the one whose definition holds
-- the call or not.
select count(*) over (partition by generate_series(1, 2)) c from swd;
select count(*) over () a, count(*) over (partition by generate_series(1, 2)) b from swd;
-- @ordered
select x, n, count(*) over (partition by x, generate_series(1, 2)) c from swd order by x, n, c;
-- A select item, or a part of one, equal to a whole window-definition
-- expression reads its value; a call of its own expands again, above
-- the windows. The wrapped counts sum every column, so Postgres cannot
-- prune the window away.
-- @ordered
select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2)) c from swd order by 1, 2;
select count(*), sum(c), sum(g) from (select generate_series(1, 3) g, count(*) over (partition by generate_series(1, 2)) c from swd) s;
-- @ordered
select generate_series(1, 2) + 1 g, count(*) over (partition by generate_series(1, 2)) c from swd order by 1, 2;
-- @ordered
select generate_series(1, 2)::text g, count(*) over (partition by generate_series(1, 2)) c from swd order by 1, 2;
-- @ordered
select x, generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2) + x) c from swd order by 1, 2, 3;
select count(*), sum(c), sum(g) from (select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2) + 1) c from swd) s;
select count(*), sum(c), sum(g) from (select (generate_series(1, 2) + x) * 2 g, count(*) over (partition by generate_series(1, 2) + x) c from swd) s;
-- @ordered
select generate_series(1, generate_series(1, 2)) g, count(*) over (partition by generate_series(1, 2)) c from swd order by 1, 2;
-- @ordered
select generate_series(1, 2) + count(*) over (partition by generate_series(1, 2)) v from swd order by 1;
-- The window's ORDER BY; two definitions' calls in lock-step; nesting.
-- @ordered
select x, n, row_number() over (order by generate_series(1, 2), n) r from swd order by r;
-- @ordered
select x, n, row_number() over (order by generate_series(1, 2) desc, n) r from swd order by r limit 3;
-- @ordered
select x, count(*) over (partition by generate_series(1, 2)) a, row_number() over (order by generate_series(1, 3), n) b from swd order by 1, 2, 3;
-- @ordered
select x, n, count(*) over (partition by generate_series(1, 2) order by generate_series(1, 2) + 1, n) c from swd order by 1, 2, 3;
-- @ordered
select count(*) over (partition by generate_series(1, generate_series(1, 2))) c from swd order by 1;
-- The query's ORDER BY; empty and NULL sets; a named window; DISTINCT;
-- under COALESCE and CASE.
-- @ordered
select x, count(*) over (partition by generate_series(1, 2)) c from swd order by generate_series(1, 2), x;
-- @ordered
select id from swd order by count(*) over (partition by generate_series(1, x)), id;
select count(*) over (partition by generate_series(1, 0)) from swd;
-- @ordered
select x, count(*) over (partition by generate_series(1, case when x = 1 then null else 2 end)) c from swd order by 1, 2;
select count(*) over v from swd window v as (partition by generate_series(1, 2));
-- @ordered
select distinct count(*) over (partition by generate_series(1, x)) from swd order by 1;
select coalesce(count(*) over (partition by generate_series(1, 2)), 0) c from swd;
-- @ordered
select case when row_number() over (order by generate_series(1, 2), id) > 4 then 'b' else 'a' end k from swd order by 1;
-- Typed sets, and a RANGE offset over a set function's key.
-- @notype
-- @ordered
select unnest(array['a', 'b']) u, count(*) over (partition by unnest(array['a', 'b'])) c from swd order by 1, 2;
-- @ordered
select x, n, sum(n) over (order by generate_series(1, 2) range between 1 preceding and current row) s from swd order by 1, 2, 3;
-- Aggregate + window: the groups HAVING kept expand between the
-- aggregation and the windows.
-- @ordered
select x, sum(x) over (partition by generate_series(1, 2)) s from swd group by x order by 1, 2;
-- @ordered
select x, generate_series(1, 2) g, sum(x) over (partition by generate_series(1, 2)) s from swd group by x order by 1, 2, 3;
-- @ordered
select x, rank() over (order by generate_series(1, 2), x) r from swd group by x order by 2;
-- @ordered
select x, count(*) over (partition by generate_series(1, x)) c from swd group by x having x > 1 order by 1, 2;
-- @ordered
select x, count(*) over (partition by generate_series(1, count(*)::int)) c from swd group by x order by 1, 2;
-- @ordered
select x, generate_series(1, count(*)::int) g, count(*) over (partition by generate_series(1, count(*)::int)) c from swd group by x order by 1, 2, 3;
-- In a correlated subquery.
-- @ordered
select x, (select count(*) over (partition by generate_series(1, 2)) from swd w2 where w2.n = swd.n limit 1) c from swd order by 1, 2;
-- GROUP BY beside a window definition; outer references; FROM-less;
-- derived tables and UNION; value functions and frames; LIMIT/OFFSET.
-- @ordered
select generate_series(1, 2) g, count(*) over (partition by generate_series(1, 2)) c from swd group by g order by 1, 2;
-- @ordered
select generate_series(1, 2) g, count(*), sum(count(*)) over (order by generate_series(1, 3)) c from swd group by g order by 1, 2, 3;
-- @ordered
select x, (select count(*) over (partition by generate_series(1, swd.x)) from swd w2 limit 1) c from swd order by 1, 2;
-- @ordered
select x, (select sum(w2.n) over (partition by generate_series(1, swd.x)) from swd w2 order by 1 limit 1) c from swd order by 1, 2;
select count(*) over (partition by generate_series(1, 3)) c;
-- @ordered
select generate_series(1, 2) g, row_number() over (order by generate_series(1, 2) desc) r order by 1, 2;
-- @ordered
select * from (select x, count(*) over (partition by generate_series(1, 2)) c from swd) s order by 1, 2;
-- @ordered
select x, count(*) over (partition by generate_series(1, 2)) from swd union all select 9, 9 order by 1, 2;
-- @ordered
select x, lag(n) over (partition by generate_series(1, 2) order by n) l from swd order by 1, 2 nulls first;
-- @ordered
select x, first_value(n) over (order by generate_series(1, 2), n desc rows between unbounded preceding and unbounded following) f from swd order by 1, 2;
-- @ordered
select generate_series(1, 2) as g, count(*) over (partition by generate_series(1, 2)) from swd order by g limit 3 offset 2;
-- @ordered
select x, count(*) over (partition by generate_series(1, 2), generate_series(1, 3)) c from swd order by 1, 2;
select count(*) over (partition by generate_series(1, 2) + 0, generate_series(1, 2) * 1) c from swd;
select x, count(*) over (partition by generate_series(1, 2)) c from swd group by x having count(*) > 1;
-- Still refused, as Postgres refuses them.
-- @error 0A000
select count(*) over (order by id rows between generate_series(1, 2) preceding and current row) from swd;
-- @error 0A000
select count(*) over (partition by case when true then generate_series(1, 2) end) from swd;
-- @error 0A000
select lag(x, generate_series(1, 2)) over (partition by generate_series(1, 2)) from swd;

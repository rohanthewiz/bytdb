-- ntile, percent_rank and cume_dist (N-104). ntile's bucket count is
-- read at each partition's first row; the first rows%n buckets take one
-- row more. percent_rank and cume_dist read the row's peer group. All
-- three ignore the frame. Then every aggregate as a window function,
-- FILTER included, over each row's frame.

-- @setup
create table wdt (id int primary key, g int, v int);
insert into wdt values (1,1,10),(2,1,20),(3,1,20),(4,1,30),(5,1,40),(6,2,5),(7,2,null),(8,3,1);
create table wda (id int primary key, g int, s text, b bool, x int);
insert into wda values (1,1,'a',true,6),(2,1,'b',false,3),(3,1,null,true,5),(4,2,'c',null,12),(5,2,'d',true,null);

-- @queries
select id, ntile(3) over (order by id) from wdt;
select id, ntile(3) over (partition by g order by id) from wdt;
select id, ntile(10) over (order by id) from wdt;
select id, ntile(g) over (partition by g order by id) from wdt;
select id, ntile(id) over (order by id) from wdt;
select id, ntile(null) over (order by id) from wdt;
select id, ntile('2') over (order by id), lag(id, '1') over (order by id), nth_value(id, '2') over (order by id) from wdt;
select id, ntile(2) over (order by v desc nulls last rows between current row and current row) from wdt;
select id, percent_rank() over (order by v) from wdt;
select id, cume_dist() over (order by v) from wdt;
select id, percent_rank() over (partition by g order by v), cume_dist() over (partition by g order by v) from wdt;
select id, percent_rank() over (), cume_dist() over () from wdt;
select g, ntile(2) over (order by g), percent_rank() over (order by sum(v)), cume_dist() over (order by count(*)) from wdt group by g;
select id, ntile(4) over w, percent_rank() over w, cume_dist() over w from wdt window w as (order by v desc);
-- @error 22014
select ntile(0) over () from wdt;
-- @error 22014
select ntile(-1) over () from wdt;
select id, string_agg(s, ',') over (order by id) from wda;
select id, string_agg(s, '-') over (partition by g order by id rows between 1 preceding and current row) from wda;
-- @notype (array_agg is text[] here)
select id, array_agg(x) over (partition by g order by id) from wda;
select id, array_agg(s) over (order by id rows between current row and 1 following) from wda;
select id, bool_and(b) over (order by id), bool_or(b) over (partition by g), every(b) over () from wda;
select id, bit_and(x) over (order by id), bit_or(x) over (order by id), bit_xor(x) over (order by id) from wda;
select id, count(*) filter (where b) over (order by id), sum(x) filter (where x > 4) over (partition by g) from wda;
select id, string_agg(s, ',') filter (where id <> 2) over (order by id) from wda;
-- @notype (array_agg is text[] here)
select g, string_agg(max(s), '|') over (order by g), array_agg(sum(x)) over () from wda group by g;
select id, string_agg(s, s) over (order by id) from wda;
select id, string_agg(s, ',') over (order by id rows between unbounded preceding and current row exclude current row) from wda;
-- @error 42883
select string_agg(x, ',') over () from wda;
-- An ORDER BY inside a window aggregate's call is refused by both, as
-- feature_not_supported (N-157: bytdb's pgwire sent XX000).
-- @error 0A000
select array_agg(x order by id) over () from wda;
-- @error 0A000
select string_agg(s, ',' order by id) over (partition by g) from wda;

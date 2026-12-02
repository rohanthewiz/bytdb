-- The WINDOW clause (N-082): OVER w uses a named window as defined,
-- OVER (w ...) builds on one (adding an ORDER BY or a frame), and a
-- definition may build on an earlier one. Postgres's rules refuse
-- overriding the named window's PARTITION BY or ORDER BY, and copying
-- one that has a frame.

-- @setup
create table wt (id int primary key, g text, v int);
insert into wt values (1, 'a', 10), (2, 'a', 20), (3, 'b', 30), (4, 'b', 40);

-- @queries
-- @ordered
select id, sum(v) over w from wt window w as (order by id) order by id;
-- @ordered
select id, sum(v) over (w rows between 1 preceding and current row) from wt window w as (order by id) order by id;
-- @ordered
select id, g, sum(v) over w, rank() over w, count(*) over (w2) from wt window w as (partition by g order by id), w2 as (partition by g) order by id;
-- @ordered
select id, sum(v) over w2 from wt window w1 as (partition by g), w2 as (w1 order by id desc) order by id;
-- @ordered
select id, sum(v) over w from wt window w as (order by id rows between unbounded preceding and unbounded following) order by id;
-- @ordered
select id from wt window w as (order by id) order by sum(v) over w desc, id;
-- @ordered
select sum(v) over (w range between 1 preceding and current row) from wt window w as (order by id) order by 1;
select (select sum(v) over w from wt window w as (order by id) order by 1 desc limit 1), count(*) over w from wt window w as () limit 1;
-- @error 42704
select sum(v) over x from wt window w as (order by id);
-- @error 42P20
select sum(v) over (w order by v) from wt window w as (order by id);
-- @error 42P20
select sum(v) over (w partition by g) from wt window w as (order by id);
-- @error 42P20
select sum(v) over (w) from wt window w as (order by id rows 1 preceding);
-- @error 42P20
select 1 from wt window w as (order by id), w as (order by v);

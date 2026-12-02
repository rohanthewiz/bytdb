-- Implicit LATERAL (N-083): a function in FROM reads the FROM items to
-- its left, and runs once per combined row of them.

-- @setup
create table lt (id int primary key, n int, tags text[]);
insert into lt values (1, 2, '{a,b}'), (2, 0, '{}'), (3, 3, '{c}'), (4, null, null);

-- @queries
-- @ordered
select t.id, g from lt t, generate_series(1, t.n) g order by 1, 2;
-- @ordered
select t.id, u from lt t, unnest(t.tags) u order by 1, 2;
-- @ordered
select t.id, u.x, u.ordinality from lt t cross join unnest(t.tags) with ordinality u(x) order by 1, 3;
-- @ordered
select t.id, g from lt t left join generate_series(1, t.n) g on true order by 1, 2;
-- @ordered
select t.id, g from lt t join generate_series(1, t.n) g on g > 1 order by 1, 2;
-- @ordered
select t.id, count(*) from lt t, generate_series(1, t.n) g group by t.id order by 1;
-- @ordered
select a.id, b.id, g from lt a, lt b, generate_series(a.n, b.n) g where a.id < b.id order by 1, 2, 3;
-- @ordered
select t.id, (select sum(g) from generate_series(1, t.n) g) from lt t order by 1;
select count(*) from lt t, generate_series(1, t.n) g, generate_series(1, g) h;
-- @ordered
select t.id, g from lt t, generate_series(1, t.n) g where g = t.n order by 1;

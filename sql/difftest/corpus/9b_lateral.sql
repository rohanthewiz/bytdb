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

-- N-166: a subquery in the function's argument reads the items to the
-- left too, at any depth.
-- @setup
create table fa (x int, n int, k int primary key);
insert into fa values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table fb (id int primary key, x int, y int);
insert into fb values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8);
-- @queries
select k, g from fa, generate_series(1, (select fa.k)) g;
select k, g from fa, generate_series(1, (select k)) g;
select k, g from fa, lateral generate_series(1, (select fa.k)) g;
select k, g from fa cross join generate_series(1, (select fa.k)) g;
select k, g from fa left join generate_series(2, (select fa.k)) g on true;
select k, g from fa left join generate_series(1, (select fa.k)) g on g > 1;
select k, g from fa join generate_series(1, (select fa.k)) g on g = fa.x;
select k, g, o from fa, generate_series(1, (select fa.k)) with ordinality as t(g, o);
select k, g from fa, generate_series(1, (select count(*) from fb where fb.x = fa.x)) g;
select k, g from fa, generate_series(1, (select count(*) from fb)) g;
select k, g from fa, generate_series(1, (select max(y) - 5 from fb)) g;
select k, g from fa, generate_series((select min(fb.id) from fb where fb.x = fa.x), (select max(fb.id) from fb where fb.x = fa.x)) g;
select k, g from fa, generate_series(1, (select (select fa.k))) g;
select k, g from fa, generate_series(1, (select m from (select fa.k m) d)) g;
select k, g from fa, generate_series(1, (select m from (select m from (select fa.k m) d) e)) g;
select k, g from fa, generate_series(1, (select count(*) from (select 1 from fb where fb.x = fa.x) d)) g;
select k, g from fa, generate_series(1, (select h from generate_series(1, fa.k) h order by h desc limit 1)) g;
select k, g from fa, generate_series(1, (select l.m from fb, lateral (select fa.k + fb.id m) l where fb.id = 1)) g;
select k, g from fa, generate_series(1, case when exists (select 1 from fb where fb.id = fa.k and fb.y > 6) then 2 else 0 end) g;
select k, g from fa, generate_series(1, fa.k - (select min(k) from fa)) g;
select k, g from fa, generate_series(1, (select fa.k - min(b.k) from fa b)) g;
select k, u from fa, unnest(array(select fb.y::text from fb where fb.x = fa.x)) u;
select k, a, b from fa, unnest(array(select fb.y::text from fb where fb.x = fa.x), array(select fb.id::text from fb where fb.id <= fa.k)) q(a, b);
select k, v from fa, abs((select -fa.k)) v;
select k, id, g from fa join fb on fb.x = fa.x, generate_series(1, (select fa.k - fb.id + 1)) g;
select k, id, g from fa, fb, generate_series(fb.id, (select fa.k)) g;
select a.k, g, h from fa a, generate_series(1, (select a.k)) g, generate_series(1, (select g)) h where a.k < 4;
select k, (select count(*) from fb, generate_series(1, (select fb.y)) g where fb.x = fa.x) from fa;
select k, (select count(*) from fb, generate_series(1, (select fa.k)) g where fb.x = fa.x) from fa;
select k, (select count(*) from fb, generate_series(1, (select fa.k + fb.id)) g where fb.x = fa.x) from fa;
select x, (select count(*) from fb, generate_series(1, (select max(fa.k)::int)) g) from fa group by x;
select x, (select count(*) from fb, generate_series(1, (select max(fa.k)::int + fb.id)) g) from fa group by x;
select x, count(g) from fa left join generate_series(1, (select fa.k)) g on true group by x;
select count(*) from fa, generate_series(1, (select fa.k)) g;
select sum(g) from fa, generate_series(1, (select fa.k)) g where g < 3;
select k, g, rank() over (partition by k order by g desc) from fa, generate_series(1, (select fa.k)) g;
with c as (select k, g from fa, generate_series(1, (select fa.k)) g) select k, count(*) from c group by k;
select 0, 0 union all select k, g from fa, generate_series(1, (select fa.k)) g;
select k, l.c from fa, lateral (select count(*) c from fb, generate_series(1, (select fb.y - fa.k)) g) l;
select n, g from (select n, k from fa) q, generate_series(1, (select q.k)) g;
select k, g from fa, generate_series(1, (select n / 10)) g;
select k from fa where exists (select 1 from fb, generate_series(1, (select fb.y - 5)) g where g = fa.k);
select x.k, g from (select 1 as k, 2 as m) x, generate_series(1, (select m + x.k)) g;
select g, h from generate_series(1, 3) g, generate_series(1, (select g)) h;
select g, h from generate_series(1, 3) g, generate_series(1, (select count(*) from fb where fb.id < g)) h;
-- a name the function's own alias shares reads the left item or errors
-- @error 42703
select k, g from fa, generate_series(1, (select g)) g;
-- @error 42703
select k, g from fa, generate_series(1, (select nosuch)) g;
-- @error
select g from generate_series(1, (select fa.k)) g, fa;
-- @error 42803
select * from fa, generate_series(1, (select sum(fa.k)::int)) g;
-- @error 42803
select * from fa, generate_series(1, (select sum(fa.k + (select 0))::int)) g;
-- @error
select k, g from fa right join generate_series(1, (select fa.k)) g on true;
-- @error
select k, g from fa full join generate_series(1, (select fa.k)) g on true;
-- @error 21000
select k, g from fa, generate_series(1, (select fb.y from fb where fb.x = fa.x)) g;
-- @error 42702
select k, g from fa, fa b, generate_series(1, (select k)) g;

-- N-169: a function in UPDATE ... FROM or DELETE ... USING reads the items
-- to its left, never the target.
-- @setup
create table ua (x int, n int, k int primary key);
insert into ua values (1, 10, 1), (1, 20, 2), (2, 30, 3), (3, null, 4);
create table ub (id int primary key, x int, y int);
insert into ub values (1, 1, 2), (2, 1, 3), (3, 2, 1), (4, 3, 0);
-- @queries
update ua set n = ub.y from ub, generate_series(1, ub.y) g where ub.id = ua.k and g = ub.y returning ua.k, ua.n, g;
select * from ua;
update ua set n = g from ub, generate_series(ub.y, (select ub.y)) g where ub.id = ua.k returning ua.k, ua.n;
update ua set n = g * 10 from ub, generate_series((select max(b.y) from ub b where b.x = ub.x), (select max(b.y) from ub b where b.x = ub.x)) g where ub.id = ua.k returning ua.k, ua.n;
-- A bare name the target has is refused, though ub has it too.
-- @error 42P10
update ua set n = g from ub, generate_series(x, x) g where ub.id = ua.k returning ua.k, ua.n;
-- @bytdb: inside a subquery a bare name both the target and an item to the left have is the left item's; Postgres refuses it (42P10)
update ua set n = g from ub, generate_series((select x), (select x)) g where ub.id = ua.k returning ua.k, ua.n;
update ua set n = g from generate_series(1, 4) i, generate_series(i, i) g where i = ua.k returning ua.k, ua.n;
update ua set n = c from ub left join generate_series(3, ub.y) g on true, lateral (select coalesce(g, -1) c) l where ub.id = ua.k returning ua.k, ua.n;
update ua set n = g from ub, generate_series(1, (select max(y) from ub)) g where ub.id = ua.k and g = 2 returning ua.k, ua.n;
update ua set n = g from generate_series(1, (select max(y) from ub)) g where g = ua.k returning ua.k, ua.n;
update ua set n = o from ub, generate_series(ub.y, ub.y) with ordinality as t(g, o) where ub.id = ua.k returning ua.k, ua.n, g;
update ua as t set n = g from ub, generate_series(ub.y, ub.y) g where ub.id = t.k returning t.k, t.n;
update ua set n = s.c from ub, lateral (select count(*) c from generate_series(1, ub.y)) s where ub.id = ua.k returning ua.k, ua.n;
delete from ua using ub, generate_series(1, ub.y) g where ub.id = ua.k and g = 3 returning ua.k, g;
delete from ua using ub, generate_series(1, (select ub.y)) g where ub.id = ua.k and g = 2 returning ua.k, g;
select * from ua;
-- @error 42P10
update ua set n = g from generate_series(1, ua.k) g;
-- @error 42P10
update ua set n = g from ub, generate_series(1, ua.k) g;
-- @error 42P10
delete from ua using ub, generate_series(1, ua.k) g;
-- @error
update ua set n = g from generate_series(1, n) g;
-- @error
update ua set n = g from generate_series(1, (select ua.k)) g;
-- @error
update ua set n = g from ub, generate_series(1, (select ua.k)) g;
-- @error
update ua set n = g from generate_series(1, ub.y) g, ub;
-- @error 42703
update ua set n = g from ub, generate_series(1, (select nosuch)) g;
-- @error 42803
update ua set n = g from ub, generate_series(1, (select sum(ub.y)::int)) g;
-- @error 42803
update ua set n = l.s from ub, lateral (select sum(ub.y) s) l;

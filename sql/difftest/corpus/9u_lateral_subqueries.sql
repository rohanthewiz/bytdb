-- LATERAL subqueries in FROM (N-110): the body reads the FROM items to
-- its left and runs once per combined row of them, through the full
-- SELECT executor (ORDER BY, LIMIT, grouping and set operations inside).

-- @setup
create table la (k int primary key, a int);
create table lb (id int primary key, k int, v text);
create table lw (id int primary key, n int);
insert into la values (1, 10), (2, 20), (3, 30), (4, null);
insert into lb values (1, 1, 'x'), (2, 1, 'y'), (3, 2, 'z'), (4, 1, 'w'), (5, 3, null);
insert into lw values (1, 0), (2, 0), (3, 0);

-- @queries
-- @ordered
select la.k, s.v from la, lateral (select lb.v from lb where lb.k = la.k order by lb.v limit 2) s order by 1, 2;
-- @ordered
select la.k, s.n, s.m from la left join lateral (select count(*) n, max(v) m from lb where lb.k = la.k) s on true order by 1;
-- @ordered
select la.k, s.v from la left join lateral (select v from lb where lb.k = la.k and v > 'x') s on true order by 1;
-- @ordered
select la.k, s.v from la join lateral (select v from lb where lb.k = la.k) s on s.v > 'w' order by 1, 2;
-- @ordered
select la.k, s.* from la, lateral (select lb.* from lb where lb.k = la.k and lb.id > 1) s order by 1, s.id;
-- @ordered
select x.* from la cross join lateral (select la.a * 2 as d, la.k + 1) x(dd) order by 2;
-- @ordered
select la.k, s.v, r.x from la, lateral (select v from lb where lb.k = la.k order by v limit 1) s, lateral (select s.v || '!' x) r order by 1;
-- @ordered
select k, x from la, lateral (values (la.a), (la.a + 1)) v(x) order by 1, 2;
-- @ordered
select k, x from la, lateral (select a x union all select -a) v order by 1, 2;
-- @ordered
select * from la, lateral (select * from (select la.k * 100 z) d) s order by 1;
select la.k, s.c from la, lateral (select count(*) c from lb where lb.k = la.k group by lb.k having count(*) > 1) s;
select * from lateral (select 1 a, 'q' b) s;
-- @ordered
select la.k, (select count(*) from lb, lateral (select lb.v || la.k::text w) z where z.w like '%1') from la order by 1;
-- @ordered
select la.k from la where exists (select 1 from lb, lateral (select lb.v where lb.k = la.k) s) order by 1;
-- @ordered
select s.d from la, lateral (select la.a * 2 d) s order by 1;
-- @ordered
with c as (select k from la where k > 1) select c.k, count(s.v) from c left join lateral (select v from lb where lb.k = c.k) s on true group by c.k order by 1;
-- @ordered
select la.k, g from la, lateral generate_series(1, la.k) g where la.k < 3 order by 1, 2;
-- @ordered
select la.k, s.x from la, lateral (select r.x from lb, lateral (select lb.v || la.a::text x) r where lb.k = la.k order by 1 limit 1) s order by 1;
-- @ordered
select la.k, s.rn, s.v from la, lateral (select row_number() over (order by v) rn, v from lb where lb.k = la.k) s order by 1, 2;
-- @ordered
select la.k, s.total from la, lateral (select sum(lb.id) total from lb where lb.k <= la.k) s order by 1;
-- @error 42P10
select * from la, lateral (select 1 a) s(b, c);
-- @error 22012
select * from la, lateral (select 1 / (la.k - 2) x) s;
update lw set n = s.c from la, lateral (select count(*) c from lb where lb.k = la.k) s where lw.id = la.k returning lw.*;
-- @ordered
select * from lw order by 1;
delete from lw using la, lateral (select lb.id from lb where lb.k = la.k and lb.v = 'z') s where lw.id = la.k returning lw.id, s.id;
-- No alias, since Postgres 16 (N-152): unnamed items are read through
-- unqualified names only.
select * from (select 1 a), (select 2 b);
-- @ordered
select * from (values (1), (2)) order by 1;
-- @ordered
select la.k, x, y from la, lateral (select la.k * 10 x), lateral (select x + 1 y) order by 1;

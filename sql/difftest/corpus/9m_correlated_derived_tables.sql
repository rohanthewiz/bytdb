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

-- N-168: a derived table selecting u.* beside an enclosing query's column
-- or aggregate has a shape: its columns type as Postgres types them.
-- @setup
create table sa (x int, n int, k int primary key, d date);
insert into sa values (1, 10, 1, '2024-01-01'), (1, 20, 2, '2024-01-02'), (2, 30, 3, '2024-01-03'), (3, null, 4, null);
create table sb (id int primary key, x int, y int);
insert into sb values (1, 1, 5), (2, 1, 6), (3, 2, 7), (4, 3, 8);
-- @queries
select k, (select count(*) from (select sb.*, sa.k kk from sb) e where y > kk + 4) from sa;
select k, (select max(kk) from (select sb.*, sa.k kk from sb) e) from sa;
select k, (select max(y + kk) from (select *, sa.k kk from sb) e) from sa;
select k, (select max(k) from (select sb.*, sa.k from sb) e) from sa;
select k, (select max(d) from (select sb.*, sa.d from sb) e) from sa;
select k, (select max(d) + 1 from (select sb.*, sa.d from sb) e) from sa;
select x, (select max(s) from (select sb.*, sum(sa.n) s from sb) e) from sa group by x;
select x, (select max(s) + max(y) from (select sb.*, sum(sa.n) s from sb) e) from sa group by x;
select x, (select sum(sa.n + (select id from (select sb.*, sa.k kk from sb limit 1) e))) from sa group by x;
select x, (select sum(sa.n + (select max(id + kk) from (select sb.*, sa.k kk from sb) e))) from sa group by x;
select k, (select e.b from (select sb.*, sa.k from sb where sb.id = sa.k) e(a, b, c, d)) from sa;
select k, (select e.d + e.c from (select sb.*, sa.k from sb where sb.id = sa.k) e(a, b, c, d)) from sa;
select k, (select kk from (select e.*, sa.k + 1 kk from (select sb.*, sa.n from sb) e where e.id = 1) f) from sa;
select k, (select n + 1 from (select * from (select sb.*, sa.n from sb) e where e.id = 1) f) from sa;
select k, (select count(*) from (select a.*, b.y yy, sa.k kk from sb a join sb b on b.id = a.id) e where yy >= kk + 5) from sa;
select k, (select t from (select sb.*, 'lit' t, null u, sa.k from sb limit 1) e) from sa;
select k, (select c + 1 from (select sb.*, (select max(sa.k)) c from sb limit 1) e) from sa group by k;
select k, exists (select 1 from (select sb.*, sa.k kk from sb) e where e.id = e.kk) from sa;
select k, 5 in (select y from (select sb.*, sa.k kk from sb) e where kk < 3) from sa;
select k, g from sa, generate_series(1, (select max(kk) from (select sb.*, sa.k kk from sb) e)) g;
-- @error 42883
select k, (select count(*) from (select sb.*, sa.k kk from sb) e where kk = true) from sa;
-- @error 42703
select k, (select nosuch from (select sb.*, sa.k kk from sb) e) from sa;
-- @error 42703
select k, (select y from (select sb.*, sa.nosuch kk from sb) e) from sa;

-- N-171: an enclosing query's table.* in a subquery's select list. N-172: a
-- set operation over u.* and an enclosing query's column has a shape.
-- @queries
select k, (select count(*) from (select sa.*) e) from sa;
select k, (select e.n + e.k from (select sa.*) e) from sa;
select k, exists (select sa.*) from sa;
select sa.k, l.* from sa, lateral (select sa.*) l;
select sa.k, l.* from sa, lateral (select sa.*, sb.* from sb where sb.id = sa.k) l;
select k, (select max(y + n) from (select sa.*, sb.* from sb) e(a, n, k, d, id, x, y)) from sa;
select k, (select max(e.n) from (select sb.id, sa.* from sb) e) from sa;
select k, (select max(e.n) from (select f.* from (select sa.*) f) e) from sa;
select k, (select (select max(e.n) from (select sa.*) e)) from sa;
select x, (select count(*) from (select sa.*) e) from sa group by k;
select sq.x, (select sq.* ) from (select x from sa) sq;
select k, (select max(sa.y) from (select sa.*) e, sb sa) from sa;
select k, (select count(*) from (select sa.* from sb sa) e) from sa;
select k, (select max(id) from (select sb.*, sa.k kk from sb union all select 9, 9, 9, 9) e) from sa;
select k, (select max(id + kk) from (select sb.*, sa.k kk from sb union all select 9, 9, 9, 9) e) from sa;
select k, (select max(kk) from (select sb.*, sa.k kk from sb union all select 9, 9, 9, 9.5) e) from sa;
select k, (select max(y) from (select sb.*, sa.k kk from sb union select 9, 9, 9.5, 9) e) from sa;
select k, (select count(*) from (select 9, 9, 9, 9 union all select sb.*, sa.k kk from sb) e(a, b, c, d) where d + a > 10) from sa;
select k, (select max(y) from (select *, sa.k kk from sb union select * , 1 from sb) e) from sa;
select k, (select max(y) from (select * from sb union select sa.k, 1, 100) e) from sa;
select k, (select max(k) from (select sa.* union all select sa.*) e) from sa;
select k, (select max(k) from (select sa.* except select sa.*) e) from sa;
select k, l.* from sa, lateral (select * from sb where sb.id = sa.k union all select 1, 2, 3.5) l;
select x, (select sum(sa.n + (select max(id) from (select sb.*, sa.k kk from sb union all select 9, 9, 9, 9) e))) from sa group by x;
select * from (select sb.*, 1.5 z from sb union all select 1, 2, 3, 4) q;
select (select max(z) from (select sb.*, null z from sb union all select 1, 2, 3, sa.k) e) from sa;
-- @error 42803
select x, (select count(*) from (select sa.*) e) from sa group by x;
-- @error 42P01
select k, (select count(*) from (select nosuch.*) e) from sa;

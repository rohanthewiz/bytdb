-- Executor streaming and foreign-key fast paths (NP-47): each change
-- keeps the answer and reaches it with less work, so each is compared
-- with Postgres on the inputs it changes.
--
-- SELECT DISTINCT dedups as rows arrive and, with a LIMIT and no ORDER
-- BY, stops at the limit's distinct rows; which rows a LIMIT without
-- ORDER BY returns is unspecified, so those are compared by count. UNION
-- ALL chains under a LIMIT run each arm only for the rows still missing,
-- in arm order (Postgres's Append order), and an arm past the limit not
-- at all: arms with their own LIMIT and OFFSET, and LIMIT 0 forms that
-- would fail per row. Grouped ORDER BY ... LIMIT keeps the best groups
-- in a bounded heap; ties are broken by the full key. A top-N heap of
-- exactly the rows asked for. Foreign keys probe each parent through one
-- plan per statement: primary-key parents by key, unique and composite
-- parents by index, a unique key that contains the primary key (both
-- columns must match), numeric keys, cascades into a NO ACTION
-- grandchild, key swaps, and DELETE's skipped parent re-check. UPDATE
-- over many rows with a CHECK and RETURNING.

-- @setup
create table st (id int primary key, a int, b text, c numeric(6,2));
insert into st values
  (1, 3, 'x', 1.50), (2, 1, 'y', 2.00), (3, 3, null, 1.50), (4, null, 'x', 0.25),
  (5, 2, 'y', 9.99), (6, 1, 'x', 2.00), (7, 3, 'z', 4.75), (8, null, null, 1.50),
  (9, 2, 'x', 3.25), (10, 1, 'y', 2.00), (11, 4, 'z', 0.25), (12, 3, 'x', 8.50);
create table su (k int primary key, a int);
insert into su values (1, 1), (2, 3), (3, 3), (4, 5);
create table fp (id int primary key, code text unique, a int, b int, v int, unique (a, b));
create table fp2 (id int primary key, x int, unique (id, x));
create table fn (k numeric primary key);
create table fc1 (id int primary key, pid int references fp(id));
create table fc2 (id int primary key, pcode text references fp(code) on delete cascade);
create table fc3 (id int primary key, pa int, pb int, foreign key (pa, pb) references fp(a, b));
create table fc4 (id int primary key, pid int, px int, foreign key (pid, px) references fp2(id, x));
create table fgc (id int primary key, c2 int references fc2(id));
create table fnc (id int primary key, k numeric references fn(k));
create table fnode (id int primary key, parent int references fnode(id) on delete cascade);
insert into fp values (1, 'k1', 0, 0, 0), (2, 'k2', 0, 1, 0), (3, 'k3', 1, 0, 0), (4, 'k4', 1, 1, 0), (5, null, null, 5, 0);
insert into fp2 values (1, 10), (2, 20), (3, null);
insert into fn values (1.5), (2.50);
create table ut (id int primary key, v int, s text, check (v < 1000));
insert into ut select g, g, 's' || (g % 7) from generate_series(1, 300) g;

-- @queries
-- DISTINCT: whole results, then counts under a LIMIT.
-- @ordered
select distinct a from st order by a;
select distinct a, b from st;
select distinct a % 2, b is null from st;
select distinct st.a, su.k from st join su on su.a = st.a;
select distinct b || '!' from st where a > 1;
-- @ordered
select distinct b from st order by b nulls first limit 2 offset 1;
-- @ordered
select distinct c from st order by c desc limit 3;
select count(*) from (select distinct a from st limit 3) x;
select count(*) from (select distinct a, b from st limit 4 offset 2) x;
select count(*) from (select distinct a from st limit 100) x;
select count(*) from (select distinct a from st offset 3) x;
select count(*) from (select distinct generate_series(1, a) from st limit 3) x;

-- UNION ALL under a LIMIT, in arm order.
-- @ordered
select * from (select a from st where id <= 3 union all select k from su limit 5) x order by 1 nulls last;
select count(*) from (select a from st union all select a from st limit 15) x;
select count(*) from (select a from st union all select a from st limit 5 offset 10) x;
-- @ordered
select * from ((select id from st order by id limit 2) union all (select id from st order by id desc limit 2) limit 3) x order by 1;
-- @ordered
select * from ((select id from st order by id limit 3 offset 1) union all select k from su limit 4) x order by 1;
-- @ordered
select * from (select 1 as n union all select 2 union all select 3 limit 2) x order by 1;
select a from st union all select null::int limit 0;
select count(*) from (select a from st union all select a from st where a > 2 union all select k from su limit 0) x;
-- A UNION (not ALL) keeps whole arms: which rows its LIMIT keeps is
-- unspecified, so only how many.
select count(*) from (select a from st union select k from su limit 4) x;

-- LIMIT 0 returns nothing and evaluates nothing per row.
select a, b from st order by c limit 0;
select 10 / (a - a) from st where a is not null limit 0;
select st.a, su.k from st join su on su.a = st.a limit 0;

-- Grouped ORDER BY ... LIMIT, ties broken by the full key.
-- @ordered
select a, count(*) from st group by a order by count(*) desc, a nulls first limit 3;
-- @ordered
select a, sum(c) from st group by a order by sum(c) desc nulls last, a limit 2 offset 1;
-- @ordered
select b, min(c), max(id) from st group by b order by min(c), max(id) desc limit 10;
-- @ordered
select a, count(*) from st group by a order by a desc nulls first;
-- @ordered
select a % 2 as p, count(*) from st group by a % 2 order by 2, 1 nulls last limit 0;

-- Top-N.
-- @ordered
select id from st order by c desc, id limit 5 offset 2;
-- @ordered
select id, c from st order by c, id desc limit 12;

-- Foreign keys: children checked once per statement, the first bad row
-- refused.
-- @error 23503
insert into fc1 values (10, 1), (11, 9), (12, 2);
insert into fc1 values (10, 1), (11, null), (12, 2), (13, 2);
-- @error 23503
insert into fc2 values (20, 'k1'), (21, 'K1');
insert into fc2 values (20, 'k1'), (21, 'k3'), (22, null);
insert into fgc values (30, 21);
-- @error 23503
insert into fc3 values (40, 0, 1), (41, 1, 2);
insert into fc3 values (40, 0, 1), (41, 1, 1), (42, null, 7);
-- The unique key (id, x) contains the primary key: x must match too.
-- @error 23503
insert into fc4 values (50, 1, 11);
insert into fc4 values (50, 1, 10), (51, 2, 20), (52, 3, null);
-- @error 23503
insert into fnc values (60, 2.49);
insert into fnc values (60, 2.5), (61, 1.50);
-- A node's parent may arrive in the same statement.
insert into fnode values (1, null), (3, 2), (2, 1), (4, 3), (5, 4);
-- @ordered
select id, pid from fc1 order by id;

-- Parent keys: a shift is refused; a rotation (1 to 9, then 3 to 1)
-- leaves key 1 in place by the end; a direct swap fails on the primary
-- key mid-statement, as in Postgres.
-- @error 23503
update fp set id = id + 10 where id = 1;
update fp set id = case id when 1 then 9 when 3 then 1 end where id in (1, 3);
-- @error 23505
update fp set id = case when id = 1 then 2 else 1 end where id in (1, 2);
-- @error 23503
update fp set code = 'k9' where code = 'k3';
update fp set code = 'k9' where code = 'k4';
-- @error 23503
update fp2 set x = 11 where id = 1;
update fp set a = 7 where id = 3;
-- @ordered
select id, code, a, b from fp order by id;

-- Deletes: refused by a child, cascading, and refused by a grandchild
-- under a cascade.
-- @error 23503
delete from fp where id = 2;
delete from fp where id = 5;
-- @error 23503
delete from fp where code = 'k3';
delete from fgc;
delete from fp where id in (select pid from fc1 where false) or code = 'k3';
-- @ordered
select id, pcode from fc2 order by id;
delete from fnode where id = 2;
-- @ordered
select id from fnode order by id;
-- @error 23503
delete from fn where k = 1.5;
delete from fnc where k = 1.5;
delete from fn where k = 1.5;

-- UPDATE over many rows: SET reading the old row, a CHECK, RETURNING.
update ut set v = v + 1 where id % 3 = 0 returning id, v;
update ut set v = v * 2, s = s || 'x' where s = 's2' returning id, v, s;
-- @error 23514
update ut set v = v + 900 where id > 50;
update ut set v = (select max(v) from ut) - v where id <= 10 returning id, v;
-- @ordered
select id, v, s from ut where id <= 15 or id > 295 order by id;
-- A set operation that keeps nothing, as a CTE, a derived table or a
-- derived arm of a UNION chain, is an empty table (N-145): it used to
-- fail with relation "*derived*1" does not exist.
-- @ordered
select a from su union all select a from st where id < 0 intersect all select count(*) from st order by 1;
-- @ordered
select k from su union all select null::int intersect all (select 2 limit 1) order by 1;
select * from (select a from su union all select a from st where id < 0 intersect all select count(*) from st) x;
with x as (select a from st except select a from st) select count(*) from x;
select k from su where exists (select from st where id < 0 intersect select from st);

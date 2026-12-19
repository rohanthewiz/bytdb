-- Locking clauses on queries whose rows are not table rows (N-162).
-- Postgres refuses FOR UPDATE / FOR SHARE with an aggregate, GROUP BY,
-- HAVING, DISTINCT, a set operation, a window function or a
-- set-returning select item (CheckSelectLocking), on the block itself
-- or on a derived table, LATERAL subquery or view the clause reaches;
-- an OF list limits the reach. WITH queries, VALUES lists, functions
-- in FROM and expression subqueries are not reached.

-- @setup
create table lk (id int primary key, v int);
create index lk_v on lk (v);
insert into lk values (1, 10), (2, 20), (3, 10);
create view lk_agg as select count(*) c from lk;
create view lk_plain as select id, v from lk;
create view lk_nest as select * from lk_agg;
create view lk_bad as select * from lk_agg for update;

-- @queries
-- @error 0A000
select count(*) from lk for update;
-- @error 0A000
select v from lk group by v for share;
-- @error 0A000
select distinct v from lk for no key update;
-- @error 0A000
select v from lk union select v from lk for key share;
-- @error 0A000
select 1 from lk having count(*) > 0 for update;
-- @error 0A000
select count(*) over () from lk for update;
-- @error 0A000
select generate_series(1, 2) from lk for update;
-- @error 0A000
select count(*) from lk for update of lk;
-- @error 0A000
select * from (select count(*) from lk) s for update;
-- @error 0A000
select * from (select v from lk union select v from lk) s for update;
-- @error 0A000
select * from lk, lateral (select count(*) from lk l2 where l2.v = lk.v) s for update;
-- @error 0A000
select * from lk_agg for update;
-- @error 0A000
select * from lk_nest for update;
-- @error 0A000
select * from lk_bad;
-- @error 0A000
select * from lk where id in (select count(*) from lk for update);
-- @error 0A000
(select v from lk) union (select v from lk for update);
-- @error 0A000
values (1), (2) for share;
-- @error 0A000
with c as (select count(*) c from lk) select * from c for update of c;
-- @error 0A000
select * from generate_series(1, 2) g for update of g;
-- @error 42P01
select * from lk join lk_agg x on true for update of lk_agg;
-- @error 0A000
delete from lk where id in (select count(*) from lk for update);

-- What Postgres runs.
select * from lk, (select count(*) from lk) s for update of lk;
select * from lk join lk_agg on true for update of lk;
with c as (select count(*) c from lk) select * from c for update;
select (select count(*) from lk) n, id from lk for update;
select * from (values (1), (2)) v for update;
select lk.id, s.v from lk join (select v from lk) s on s.v = lk.v for update;
select * from lk_plain for update;
select * from lk for update of lk for share of lk;

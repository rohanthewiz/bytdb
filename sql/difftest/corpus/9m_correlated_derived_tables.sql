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

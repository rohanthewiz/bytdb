-- Subqueries (plan D-09, D-27, D-28, D-21).

-- @setup
create table o (id int primary key, cust int, amt int);
insert into o values (1, 1, 10), (2, 1, 50), (3, 2, 30), (4, 2, 5), (5, 3, 99);

-- @queries
select (select amt from o order by amt desc limit 1);
select id from o where id in (select id from o order by amt desc limit 2);
select exists (select 1 from o limit 0);
select (select amt from o order by amt limit 1 offset 1);
select coalesce((select sum(amt) from o where cust = 9), 0);
select (select coalesce(sum(amt), 0) from o where cust = 9);
select (select count(distinct cust) from o);
select (select count(*) + 1 from o);
select exists (select count(*) from o where false);
-- latest row per customer, correlated
select o1.cust, (select o2.amt from o o2 where o2.cust = o1.cust order by o2.id desc limit 1) from o o1 where o1.id in (1, 3, 5);
select id from o where cust in (select cust from o group by cust having count(*) > 1);
select id from o where amt in (select max(amt) from o);
select id from o where id in (select 1 union select 2);
select exists (select cust from o group by cust);
select id from o where amt > (select avg(amt) from o);
select count(*) from o where id not in (select cust from o);
-- A WITH body may be VALUES (N-071).
-- @ordered
with v(x) as (values (3), (1), (2)) select x from v order by x;
with v as (values (1, 'a'), (2.5, 'b')) select column1, column2 from v;

-- N-170: cardinality violations carry Postgres's code, whichever way the
-- subquery runs (the reduced runner, the executor, correlated).
-- @setup
create table cv (id int primary key, x int, y int);
insert into cv values (1, 1, 5), (2, 1, 6), (3, 2, 7);
-- @queries
-- @error 21000
select (select y from cv);
-- @error 21000
select (select y from cv order by y);
-- @error 21000
select a.id, (select b.y from cv b where b.x = a.x) from cv a;
-- @error 21000
select id from cv where y > (select y from cv where x = 1);
-- @error 21000
update cv set y = (select b.y from cv b where b.x = cv.x);
-- @error 21000
insert into cv values (9, 1, 1), (9, 2, 2) on conflict (id) do update set y = 5;
select a.id, (select b.y from cv b where b.x = a.x limit 1) from cv a where a.x = 2;

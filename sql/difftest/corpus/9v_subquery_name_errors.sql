-- A name inside a subquery that resolves in no enclosing scope is
-- refused when the statement starts, whatever the data (N-113): the
-- tables here are empty, or the subquery is never reached, so only
-- analysis can catch it, as Postgres does.

-- @setup
create table se (id int primary key, n int);
create table st (id int primary key, n int);
create table sz (id int primary key, m int);
insert into st values (1, 1);

-- @queries
-- @error 42703
select (select nosuch from se) from st;
-- @error 42703
select (select nosuch from se) from se;
-- @error 42703
select id from se where exists (select nosuch from sz);
-- @error 42703
select id from st where id in (select nosuch from se);
-- @error 42703
select array(select nosuch from se) from st;
-- @error 42703
select (select sum(nosuch) from se) from st;
-- @error 42703
select (select id from se where nosuch = 1) from st;
-- @error 42702
select (select n from se, st) from st;
-- @error 42703
select (select count(*) from (select nosuch from se) d) from st;
-- @error 42703
select * from se, lateral (select nosuch from sz) s;
-- @error 42703
update st set n = (select max(nosuch) from se where se.id = st.id) where false;
-- Correlated names keep resolving.
select (select se.n from se where se.n = st.n) from st;
select n, (select count(*) from se where se.n = st.n) from st group by n;
select (select count(*) from (select st.n from se) d) from st;
select (select m from sz order by m + st.n limit 1) from st;

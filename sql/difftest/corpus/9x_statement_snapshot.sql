-- A DML statement's subqueries read the database as of the statement's
-- start, never the rows the statement writes, even in the clauses
-- evaluated per row in between its writes: VALUES rows, ON CONFLICT DO
-- UPDATE, RETURNING (N-127).

-- @setup
create table ss (id int primary key, k int, v int);
create table su (id int primary key, k int);
create table sw (id int primary key, w int);
insert into su values (1, 1), (2, 1), (3, 1);
insert into ss values (1, 1, 0), (2, 1, 0);
insert into sw values (20, 100), (21, 200);

-- @queries
-- Row 3 is inserted between the two conflicts; row 2's update counts
-- the two rows of the snapshot, not three.
insert into ss values (1, 1, 0), (3, 1, 0), (2, 1, 0)
  on conflict (id) do update set v = (select count(*) from su join ss s2 on s2.k = su.k where su.id = excluded.id);
select id, v from ss;
insert into ss values (4, 1, 0), (1, 1, 0) on conflict (id) do update
  set v = 9 where (select count(*) from ss s2) = 3;
select id, v from ss;
insert into ss values (10, 5, 0), (11, 5, 0) returning id, (select count(*) from ss);
update ss set v = v + 1 where k = 5 returning id, (select sum(v) from ss where k = 5);
delete from ss where k = 5 returning id, (select count(*) from ss);
insert into ss values (12, 6, 0), (13, 6, 0) returning id, (select count(*) from ss s2 where s2.id = ss.id);
delete from ss where k = 6 returning id, (select count(*) from ss s2 where s2.id = ss.id);
insert into ss values (20, 7, (select count(*) from ss where k = 7)), (21, 7, (select count(*) from ss where k = 7));
select id, v from ss where k = 7;
update ss set v = sw.w from sw where sw.id = ss.id returning ss.id, (select sum(v) from ss where k = 7);
delete from ss using sw where sw.id = ss.id returning ss.id, (select count(*) from ss where k = 7);
select id, k, v from ss;

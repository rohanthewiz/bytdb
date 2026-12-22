-- The names of unnamed CHECK constraints (N-182): the one column the
-- expression reads, or none.

-- @setup
create table c1 (id int primary key, a int, b int, check (a > 0));
create table c2 (id int primary key, a int, b int, check (a > b));
create table c3 (id int primary key, a int check (a > b), b int);
create table c4 (id int primary key, a int check (b > 0), b int);
create table c5 (id int primary key, a int check (true), check (1 > 0));
create table c6 (id int primary key, a int check (a > 0), b int, check (a > 1 and a < 10), check (c6.a <> 5), check (a > b), check (b > a));
create table c7 (id int primary key, a int, b int);
alter table c7 add check (a > 0);
alter table c7 add check (a > 1 or a is null);
alter table c7 add check (a > b);
alter table c7 add check (coalesce(b, 1) in (1, 2));
alter table c7 add check (case when b > 0 then b::text else 'x' end <> 'y');
create table c8 (id int primary key, a int, constraint c8_a_check1 check (id > 0), check (a > 0), check (a > 1));

-- @queries
-- @ordered
select r.relname::text, c.conname::text from pg_constraint c join pg_class r on r.oid = c.conrelid
  where contype = 'c' and r.relname like 'c_' order by 1, 2;
-- @error 23514
insert into c1 values (1, 0, 0);

-- A bare * beside other select items (N-108): select *, count(*) over ()
-- as total is the usual "page plus total count" query. The star expands
-- over every FROM table, in place, wherever it sits in the list.

-- @setup
create table bsu (id int primary key, name text, age int);
create table bso (oid int primary key, uid int, amt int);
insert into bsu values (1, 'ann', 30), (2, 'bob', 40), (3, 'cy', 50);
insert into bso values (10, 1, 5), (11, 1, 7), (12, 2, 9);

-- @queries
-- @ordered
select *, count(*) over () as total from bsu order by id limit 2;
select *, 1 from bsu;
select 1, * from bsu;
select *, name from bsu;
select *, * from bsu;
select bsu.*, * from bsu join bso on bso.uid = bsu.id;
select *, count(*) from bsu group by id;
select *, row_number() over (order by name) from bsu group by id;
select distinct *, 1 as k from bsu;
select *, generate_series(1, 2) from bsu where id = 1;
-- @ordered
select *, age * 2 as dbl from bsu order by dbl desc;
-- @ordered
select *, 1 as k from bsu order by age desc;
-- @ordered
select *, count(*) over () as total from bsu order by bsu.name desc limit 2;
-- @ordered
select *, upper(name) as up from bsu order by up desc;
-- @ordered
select bso.*, * from bso join bsu on bso.uid = bsu.id order by amt desc;
select x, * from (select id as x from bsu) s, bso where bso.uid = s.x;
select *, id from bsu union all select *, id from bsu;
select (select count(*) from (select *, 1 from bsu) z);
select *, 2 from bsu where false;

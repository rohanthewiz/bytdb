-- SELECT * and t.* in an aggregate query (N-107): the star expands into
-- its columns before grouping is checked, so a grouped primary key
-- (N-106) makes the whole row readable, and any other column of the
-- expansion is the usual 42803.

-- @setup
create table spu (id int primary key, name text, age int);
create table spo (oid int primary key, uid int, amt int);
create table spc (a int, b int, v text, primary key (a, b));
insert into spu values (1, 'ann', 30), (2, 'bob', 40), (3, 'cy', 50);
insert into spo values (10, 1, 5), (11, 1, 7), (12, 2, 9);
insert into spc values (1, 1, 'x'), (1, 2, 'y'), (2, 1, 'z');

-- @queries
-- The ORM shape: the parent row and a count of its children.
select spu.*, count(spo.oid) from spu left join spo on spo.uid = spu.id group by spu.id;
select * from spu group by id;
select spu.*, spo.* from spu join spo on spo.uid = spu.id group by spu.id, spo.oid;
select distinct spu.* from spu group by id;
-- Positions count the expanded columns.
-- @ordered
select * from spu group by 1 order by 3 desc;
select * from spc group by a, b;
select spu.*, sum(amt), rank() over (order by sum(amt) desc) from spu join spo on spo.uid = spu.id group by spu.id;
select * from spu group by id, name, age having count(*) = 1;
select count(*), spu.* from spu group by id;
-- @ordered
select spu.* from spu group by id order by name desc;
select x.* from (select id, name from spu) x group by x.id, x.name;
select * from generate_series(1, 3) g group by g;
-- @error 42803
select * from spu group by name;
-- @error 42803
select * from spc group by a;
-- @error 42803
select spo.* from spu join spo on spo.uid = spu.id group by spu.id;
-- @error 42803
select * from spu join spo on spo.uid = spu.id group by spu.id;

-- GROUP BY a table's primary key makes the table's other columns
-- readable (N-106): they are functionally dependent on the key, so each
-- has one value per group. Postgres checks only a stored table's
-- primary key (not a UNIQUE constraint, not a view or derived table),
-- and only key columns grouped by themselves (not GROUP BY id+0).

-- @setup
create table pku (id int primary key, name text, age int);
create table pko (oid int primary key, uid int, amt int);
create table pkc (a int, b int, v text, primary key (a, b));
create table pkn (k int primary key, u int unique, v text);
insert into pku values (1, 'ann', 30), (2, 'bob', 40), (3, 'cy', 50);
insert into pko values (10, 1, 5), (11, 1, 7), (12, 2, 9);
insert into pkc values (1, 1, 'x'), (1, 2, 'y'), (2, 1, 'z');
insert into pkn values (1, 10, 'p'), (2, 20, 'q');

-- @queries
-- The ORM shape: the parent's columns beside a count over the children.
select pku.id, pku.name, count(pko.oid) from pku join pko on pko.uid = pku.id group by pku.id;
select pku.id, pku.name, pku.age, count(pko.oid) from pku left join pko on pko.uid = pku.id group by pku.id;
select id, name from pku group by id;
select name, sum(amt) from pku join pko on pko.uid = pku.id group by pku.id;
-- A composite key, every column of it grouped.
select a, b, v from pkc group by a, b;
-- HAVING, ORDER BY, an expression, a subquery's outer reference.
select id, name from pku group by id having age > 35;
-- @ordered
select id from pku group by id order by name desc;
select id, upper(name), age * 2 from pku group by id;
select id, (select pku.name) from pku group by id;
-- Windows over the groups read the dependent columns too.
select name, count(*) over () from pku group by id;
select id, name, row_number() over (order by name desc) from pku group by id;
-- Both tables' keys grouped: both tables' columns readable; a
-- NULL-extended group reads NULL.
select pku.id, pko.amt from pku join pko on pko.uid = pku.id group by pku.id, pko.oid;
select pku.name, pko.amt from pku left join pko on pko.uid = pku.id group by pko.oid, pku.id;
-- A column also named in GROUP BY stays an ordinary key.
select id, name from pku group by id, name;
-- Only part of a composite key: not readable.
-- @error 42803
select a, v from pkc group by a;
-- A UNIQUE column is not a primary key.
-- @error 42803
select u, v from pkn group by u;
-- A derived table has no primary key.
-- @error 42803
select x.id, x.name from (select * from pku) x group by x.id;
-- A key equal to the column through a join counts only for its own table.
-- @error 42803
select pko.uid, pku.name from pku join pko on pko.uid = pku.id group by pko.uid;
-- The other table's columns stay ungrouped.
-- @error 42803
select pku.id, pko.amt from pku join pko on pko.uid = pku.id group by pku.id;
-- An expression over the key groups by its value, not by the column.
-- @error 42803
select id + 0, name from pku group by id + 0;

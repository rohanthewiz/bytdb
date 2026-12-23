-- Parenthesised joins (N-176), USING chains, and what the names in an
-- ON condition may mean.

-- @setup
create table a (id int primary key, x int, y int);
create table b (id int primary key, x int, y int);
create table c (id int primary key, x int, z int);
create table d (id int primary key, x int, w int);
create index b_x on b (x);
create index c_x on c (x);
insert into a values (1,1,1), (2,2,null), (3,3,1), (4,null,2);
insert into b values (1,1,1), (2,2,2), (3,2,3), (4,9,1);
insert into c values (1,1,10), (2,2,20), (3,5,30), (4,2,1);
insert into d values (1,1,5), (2,20,6), (3,3,7);

-- @queries
-- @ordered
select a.id, b.id, c.id from a left join (b join c on b.x = c.x) on a.x = b.x order by 1,2,3;
-- @ordered
select a.id, b.id, c.id from a left join (b left join c on b.id = c.id) on a.x = b.x and c.z > 10 order by 1,2,3;
-- @ordered
select a.id, b.id, c.id, d.id from a left join (b join c on b.x = c.x) on a.x = b.x left join d on d.x = c.z order by 1,2,3,4;
-- @ordered
select a.id, b.id, c.id, d.id from a left join (b left join (c join d on c.z = d.x) on b.x = c.x) on a.id = b.id order by 1,2,3,4;
-- @ordered
select a.id, b.id, c.id from a join (b left join c on b.x = c.x and c.z > 15) on a.x = b.x order by 1,2,3;
-- @ordered
select a.id, b.id, c.id from a cross join (b join c on b.id = c.id) where a.id < 3 order by 1,2,3;
-- @ordered
select a.id, b.id from ((a join b on a.x = b.x)) order by 1,2;
-- @ordered
select a.id, b.id, c.id from (a join b on a.x = b.x) left join c on c.id = b.id order by 1,2,3;
-- @ordered
select x, a.id, b.id, c.id from a join b using (x) join c using (x) order by 1,2,3,4;
-- @ordered
select x, a.id, b.id, c.id from a left join (b join c using (x)) using (x) order by 1,2,3,4;
-- @error 42702
select x from a left join (b join c using (x)) on a.id = b.id;
-- @error 42703
select a.id from a join b on b.id = a.id and abs(z) = 10 join c on c.id = a.id;
select a.id from a join b on b.id = a.id join c on abs(z) = 10 and c.id = a.id join d on d.id = a.id;
-- @error 42P01
select a.id, b.id, c.id from a left join (b join c on abs(z) = 10 and a.id = 1) on true;
-- @error 42702
select a.id from a left join (b join c on x = 1) on true;
-- @ordered
select a.id, b.id, c.id from a left join (b join c on abs(b.y) = c.id) on a.id = b.id where c.id is null order by 1;
-- @ordered
select a.id, b.id, c.id from a left join (b join c on b.x = c.x) on a.id = b.id where b.id in (1,2) order by 1,2,3;
-- @ordered
select a.id, b.id, c.id from a left join (b join c on b.x = c.x) on a.id = b.id and c.id in (2,4) order by 1,2,3;
-- @ordered
select a.id, (select count(*) from b left join (c join d on c.id = d.id) on b.x = c.x and c.id = a.id) from a order by 1;
-- @ordered
select a.id, (select count(c.id) from b left join (c join d on c.id = d.id) on b.x = c.x where c.id = a.id) from a order by 1;
-- @ordered
select a.id, (select count(*) from b left join (c join d on c.id = d.id and d.id = a.id) on b.x = c.x) from a order by 1;
-- @ordered
select a.id, q.s from a left join (b join lateral (select b.x + a.id as s) q on true) on a.id = b.id order by 1;
-- @ordered
select a.id, g from a left join (b join generate_series(1, a.id) g on g = b.id) on a.x = b.x order by 1,2;
-- @ordered
select a.id, e.n from a left join ((select 1 as n) e join b on b.id = e.n) on a.id = b.id order by 1;
-- @ordered
select * from ((select 1 as n) union select 2) e order by 1;
-- @ordered
select e.n, b.id from (((select 1 as n) union (select 2)) e join b on b.id = e.n) order by 1;
-- @error 42601
select a.id from a join (b) on true;
-- @error 42601
select a.id from a join (b, c) on true;
-- @ordered
select a.id, b.id, c.id from a left join (b cross join c) on b.id = a.id and c.id = b.id order by 1,2,3;
-- @ordered
select a.id, b.id, c.id, d.id from a left join (b join c on b.x=c.x left join d on d.id=c.id) on a.id=b.id and d.id is null order by 1,2,3,4;
-- @ordered
select count(*) from a left join (b join c on b.x = c.x) on a.x = b.x group by a.id order by a.id;
-- @ordered
select * from a left join (b join c on b.x = c.x) on a.x = b.x order by 1,4,7;
-- @ordered
select a.id, exists(select 1 from (b join c on b.x=c.x) where b.id=a.id) from a order by 1;
-- A USING column beside the same name in a table it did not join (N-181).
-- @error 42702
select x from a join b using (x) join c on c.id = a.id;
-- @error 42702
select x from a join b using (x), c;
-- @error 42702
select x from c join (a join b using (x)) on c.id = a.id;
-- @error 42702
select x from a join b using (x) join d using (x) join c on c.id = a.id;
-- @error 42702
select a.id from a join b using (x) join c on c.id = a.id where x = 1;
-- @error 42702
select a.id from a join b using (x) join c on x = 1;
-- @error 42702
select count(*) from a join b using (x) join c on c.id = a.id group by x;
-- @error 42702
select a.id from a join b using (x) join c on c.id = a.id order by x;
-- @error 42702
select s.v from a join b using (x) join c on c.id = a.id, lateral (select x + 1 as v) s;
-- @error 42702
select (select x + 0) from a join b using (x) join c on c.id = a.id;
-- @error 42702
select d.id from d where exists (select 1 from a join b using (x) join c on c.id = a.id where x = d.w);
-- @ordered
select a.x from a join b using (x) join c on c.id = a.id order by x desc;
-- @ordered
select s.v, c.id from a join b using (x) cross join lateral (select x + 1 as v) s join c on c.id = a.id order by 1, b.id;
-- @ordered
select a.id, e.k from c join (a join b using (x) join (select id as k from d) e on x = e.k) on c.id = a.id order by 1, 2;
-- @ordered
select a.id, b.id, c.id from a left join (b join c on (select b.x) = c.x) on a.x = b.x order by 1,2,3;
-- @error 42702
select 1 from a join (b join c on b.id = c.id) using (x);
-- @error 42702
select 1 from (a join b on true) join c using (x);
-- @error 42703
select 1 from a join (b join c using (id)) using (nope);
-- @error 42703
select 1 from a join b using (z);
-- @bytdb: a parenthesised join takes no alias
select j.id from (a join d using (id)) j;

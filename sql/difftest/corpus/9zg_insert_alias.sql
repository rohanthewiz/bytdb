-- INSERT INTO t AS q: the target's alias, which ON CONFLICT DO UPDATE and
-- RETURNING name the row by (N-186).

-- @setup
create table f (id int primary key, x int, y int, check (f.y < 1000));
create table g (id int primary key, x int, y int);
create table excluded (id int primary key, x int, y int);
insert into f values (1, 1, 10), (2, 2, 20);
insert into g values (1, 7, 70), (9, 9, 90);
insert into excluded values (1, 1, 10);

-- @queries
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + 1 returning q.y;
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + excluded.y where q.y > excluded.y returning *;
insert into f as q (id, y) values (1, 500) on conflict (id) do update set y = 0 where q.y > excluded.y returning *;
insert into f as q (id, y) values (3, 5) on conflict (id) do nothing returning q.*, q.y + 1 as n;
insert into f as q values (4, 5) returning id, y;
insert into f as q (select 5, 6, 7) returning q.id;
insert into f as q (id) (select 6) returning q.id;
insert into f as q select id, x, y from g where id > 1 on conflict (id) do update set x = excluded.x returning q.*;
insert into f as "Q r" (id, y) values (1, 6) on conflict (id) do update set y = "Q r".y + 1 returning "Q r".y;
insert into f as f (id, y) values (1, 6) on conflict (id) do update set y = f.y + 1 returning f.y;
-- Words that start the rest of the statement are still an alias after AS.
insert into f as values values (11) returning values.id;
-- Subqueries reach the row by the alias. The table's own name is free for
-- their FROM.
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = (select max(f.y) from f where f.id <> q.id) returning q.y, (select count(*) from f where f.id < q.id + 1);
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + 1 where exists (select 1 from g where g.id = q.id) returning q.y;
-- The query that feeds the insert has names of its own.
insert into f as q select q.id + 100 from g q where q.id = 1 returning q.id;
-- @error 42P01
insert into f as q select q.id + 200 from g;
-- @error 42P01
insert into f as q (id, x) values (201, q.id);
-- The alias hides the table's name.
-- @error 42P01
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = f.y + 1;
-- @error 42P01
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + 1 where f.y = 1;
-- @error 42P01
insert into f as q (id, y) values (202, 5) returning f.y;
-- @error 42P01
insert into f as q (id, y) values (202, 5) returning f.*;
-- Errors about the table still name the table.
-- @error 42703
insert into f as q (id, nosuch) values (1, 2);
-- @error 42703
insert into f as q (id) values (1) on conflict (id) do update set nosuch = 2;
-- @error 42703
insert into f as q (id) values (1) on conflict (nosuch) do nothing;
-- @error 42703
insert into f as q (id) values (1) on conflict (id) do update set y = q.nosuch;
-- A CHECK written with the table's name holds under the alias.
-- @error 23514
insert into f as q (id, y) values (203, 1000);
-- @error 23514
insert into f as q (id, y) values (1, 5) on conflict (id) do update set y = q.y + 1000;
-- The AS is required, and so is a name after it.
-- @error 42601
insert into f q (id, y) values (204, 5);
-- @error 42601
insert into f q values (204, 5);
-- @error 42601
insert into f as (id) values (204);
-- A target called excluded: only the name that means two rows is refused.
insert into f as excluded (id, y) values (1, 5) on conflict (id) do update set y = 3 returning excluded.y;
insert into f as excluded (id, y) values (12, 5) returning excluded.y;
-- @error 42P09
insert into f as excluded (id, y) values (1, 5) on conflict (id) do update set y = excluded.y;
-- @error 42P09
insert into excluded (id, y) values (1, 6) on conflict (id) do update set y = excluded.y;
-- @error 42P09
insert into excluded (id, y) values (1, 6) on conflict (id) do update set y = (select excluded.y);
insert into excluded as t (id, y) values (1, 6) on conflict (id) do update set y = excluded.y + t.y returning t.y;
-- @ordered
select * from f order by id;
select * from excluded;

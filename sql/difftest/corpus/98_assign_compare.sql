-- Timestamp/integer mixes (N-080): Postgres has no operator comparing a
-- date or timestamp with an integer, and assigns any type to a text
-- column through the type's text output.

-- @setup
set timezone = 'UTC';
create table ac (id int primary key, s text, v varchar(40));

-- @queries
-- @error 42883
select now() > 5;
-- @error 42883
select current_date > 5;
-- @error 42883
select 5 < now();
-- @error 42883
select case current_date when 5 then 1 end;
insert into ac (id, s) values (1, 5), (2, true), (3, timestamptz '2024-01-02 03:04:05+00'), (4, date '2024-01-02'), (5, 1.5);
insert into ac (id, s) values (6, interval '1 day 02:00'), (7, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid), (8, '[]'::jsonb), (9, '\x01ff'::bytea), (10, B'101');
insert into ac (id, s) values (11, money '1.5'), (12, 2.5::float8), (13, array['a', 'b']), (14, interval '1 day' - interval '1 hour');
insert into ac (id, s) select 20 + x, date '2024-03-01' + x from generate_series(1, 2) x;
insert into ac (id, v) values (30, timestamptz '2024-01-02 03:04:05+00');
update ac set v = 7 where id = 1;
update ac set v = s::int + 1, s = id where id = 1;
-- @ordered
select id, s, v from ac order by id;

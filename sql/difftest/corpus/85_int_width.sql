-- Declared integer widths (N-072): smallint and integer columns (and
-- the serials) refuse a value outside int2 or int4 with 22003, from a
-- number, from text, from arithmetic in an UPDATE and in the primary
-- key; the catalogs report the declared type and its precision in
-- bits; ALTER COLUMN TYPE between widths checks the rows.

-- @setup
create table iw (id int primary key, a int, b smallint, c bigint, d int2, e int4, f int8, s serial, ss smallserial, bs bigserial);
insert into iw (id, a, b, c) values (1, 2147483647, 32767, 9223372036854775807), (2, -2147483648, -32768, -9223372036854775808);
create table nw (id int primary key, n bigint);
insert into nw values (1, 3000000000), (2, 5);
create table sw (id int primary key, n bigint, i int, s smallint);
insert into sw values (1, 9223372036854775807, 2147483647, 1), (2, 1, 2147483647, 2);

-- @queries
-- @ordered
select id, a, b, c from iw order by id;
-- @ordered
select a.attname::text, format_type(a.atttypid, a.atttypmod), a.attlen from pg_attribute a join pg_class c on c.oid = a.attrelid where c.relname = 'iw' and a.attnum > 0 order by a.attnum;
-- @ordered
select column_name::text, data_type::text, udt_name::text, numeric_precision, numeric_precision_radix, numeric_scale from information_schema.columns where table_name = 'iw' order by ordinal_position;
-- @error 22003
insert into iw (id, a) values (3, 3000000000);
-- @error 22003
insert into iw (id, a) values (3, '3000000000');
-- @error 22003
insert into iw (id, b) values (3, 40000);
-- @error 22003
insert into iw (id, b) values (3, '-40000');
-- @error 22003
insert into iw (id, d, e) values (3, 32768, 0);
-- @error 22003
insert into iw (id, d, e) values (3, 0, -2147483649);
-- @error 22003
update iw set a = a + 1 where id = 1;
-- @error 22003
update iw set b = b - 1 where id = 2;
-- @error 22003
insert into iw (id) values (2147483648);
-- @error 22P02
insert into iw (id, a) values (3, '1.5');
-- @ordered
select id, a, b from iw order by id;
-- Narrowing checks every row; USING can bring them into range.
-- @error 22003
alter table nw alter column n type integer;
alter table nw alter column n type integer using n / 2;
-- @ordered
select id, n from nw order by id;
-- @error 22003
insert into nw values (3, 2147483648);
alter table nw alter column n type bigint;
insert into nw values (3, 2147483648);
-- @ordered
select id, n from nw order by id;
-- @ordered
select column_name::text, data_type::text from information_schema.columns where table_name = 'nw' order by ordinal_position;

-- sum(bigint) is numeric, so it sums past 2^63-1; sum(int) and
-- sum(smallint) are bigint (N-094).
select sum(n), sum(i), sum(s) from sw;
select pg_typeof(sum(n))::text, pg_typeof(sum(i))::text, pg_typeof(sum(s))::text from sw;
select sum(i::bigint), sum(n - i), sum(3000000000), sum(1) from sw;
select sum(distinct n), sum(n) filter (where id > 0) from sw;
-- @ordered
select id, sum(n) over (order by id) from sw order by id;
select max(id) from sw having sum(n) > 9223372036854775807;
-- @bytdb: a CTE's columns carry no integer width, so sum over one keeps the bigint total
with c as (select n from sw) select sum(n) from c;

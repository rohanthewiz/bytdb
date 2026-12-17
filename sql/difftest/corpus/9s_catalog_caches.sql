-- Caches and catalog builds (NP-46): each keeps the answer and finds it
-- faster, so each is compared with Postgres on the inputs it changes.
--
-- pg_indexes over unique, descending, multi-column, quoted and
-- constraint indexes (each formatted from its descriptor now, not looked
-- up by oid), with pg_get_indexdef beside it. Catalog tables read inside
-- transaction blocks, which used to rebuild their rows on every
-- statement and now share the memo, and pg_settings in and out of a
-- read-only block (its live values are computed once per build). The
-- built-in catalogs (built once per process). CHECK constraints and
-- literal defaults through DDL that changes them (kept per descriptor:
-- each DDL publishes a new descriptor, which must miss). Views read
-- repeatedly, through another view and inside a block (their bodies come
-- from the parse cache). Oid and name columns are cast as in
-- 96_builtin_catalog.sql; view columns are compared by name only, since
-- bytdb types integer expressions as bigint by design. Postgres runs
-- each file in a schema of its own, so the queries name no schema and
-- strip it from index definitions.

-- @setup
create table ia (id int primary key, a text, b int, "Odd Col" text);
create index ia_a on ia (a);
create unique index ia_ab on ia (a, b desc);
create index "Ia Odd" on ia ("Odd Col" desc, id);
create table "Ib" (k1 int, k2 text, v int, primary key (k2, k1));
create unique index ib_v on "Ib" (v);
alter table ia add constraint ia_b_key unique (b);
create table dk (id int primary key,
  qty int not null default 1 check (qty > 0),
  price numeric(6,2) default 9.99 check (price >= 0),
  status text default 'new' check (status in ('new', 'paid', 'void')),
  day date default '2024-01-02' check (day >= '2000-01-01'),
  span interval default '1 day 2 hours',
  flag boolean default true,
  note varchar(5) default 'n/a');
create table vb (id int primary key, a int, s text);
insert into vb values (1, 10, 'x'), (2, 20, 'y'), (3, 30, 'x');
create view v1 as select id, a * 2 as a2, upper(s) as us from vb where a > 5;
create view v2 as select v1.id, v1.a2 + 1 as a3 from v1 where v1.us = 'X';

-- @queries
-- pg_indexes and pg_get_indexdef.
-- @ordered
select tablename::text, indexname::text, regexp_replace(indexdef, ' ON [a-z0-9_]+[.]', ' ON ') from pg_indexes
where tablename in ('ia', 'Ib') order by 1, 2;
-- @ordered
select c.relname::text, regexp_replace(pg_get_indexdef(c.oid)::text, ' ON [a-z0-9_]+[.]', ' ON ') from pg_class c
where c.relname in ('ia_ab', 'Ia Odd', 'Ib_pkey', 'ia_b_key', 'ia_pkey') order by 1;
select regexp_replace(pg_get_indexdef(c.oid), ' ON [a-z0-9_]+[.]', ' ON ') from pg_class c where c.relname = 'ia_ab';
select pg_get_indexdef(c.oid, 2, true) from pg_class c where c.relname = 'Ia Odd';
select pg_get_indexdef(c.oid, 1, true) from pg_class c where c.relname = 'Ia Odd';

-- Catalog tables inside a read-only block: twice (the second read is
-- the memo's), then pg_settings' live value for the block.
begin read only;
-- @ordered
select table_name::text, column_name::text, data_type::text from information_schema.columns
where table_name in ('ia', 'dk') order by 1, ordinal_position;
-- @ordered
select table_name::text, column_name::text, data_type::text from information_schema.columns
where table_name in ('ia', 'dk') order by 1, ordinal_position;
-- @ordered
select table_name::text, column_name::text from information_schema.columns
where table_name in ('v1', 'v2') order by 1, ordinal_position;
-- @ordered
select indexname::text from pg_indexes where tablename = 'ia' order by 1;
select a.attname::text from pg_attribute a join pg_class c on c.oid = a.attrelid
where c.relname = 'dk' and a.attnum > 0 order by a.attnum;
select current_setting('transaction_read_only');
select setting from pg_settings where name = 'transaction_read_only';
commit;
select setting from pg_settings where name = 'transaction_read_only';
select setting from pg_settings where name = 'default_transaction_read_only';
-- Three parameters are listed in mixed case (N-143); lookups by SHOW and
-- current_setting fold case.
select name::text, setting from pg_settings where name in ('DateStyle', 'IntervalStyle', 'TimeZone', 'datestyle')
order by lower(name);
select current_setting('DATESTYLE'), current_setting('timezone');

-- A writable block reads the catalog too.
begin;
-- @ordered
select indexname::text, regexp_replace(indexdef, ' ON [a-z0-9_]+[.]', ' ON ') from pg_indexes where tablename = 'Ib' order by 1;
commit;

-- The built-in catalogs.
-- @ordered
select oid::int8, typname::text from pg_type where oid in (16, 20, 25, 1700, 3802) order by 1;
select count(*) > 0 from pg_proc where proname = 'lower';
-- @ordered
select nspname::text from pg_namespace where nspname in ('pg_catalog', 'public', 'information_schema') order by 1;
select obj_description('lower(text)'::regprocedure, 'pg_proc');

-- Checks and literal defaults, through DDL that changes them.
insert into dk (id) values (1) returning qty, price, status, day, span, flag, note;
insert into dk (id, qty) values (2, 5), (3, 7) returning id, qty;
-- @error 23514
insert into dk (id, qty) values (5, 0);
-- @error 23514
insert into dk (id, status) values (6, 'lost');
-- @error 23514
insert into dk (id, day) values (7, '1999-12-31');
-- @error 23514
insert into dk (id, price) values (8, -1);
insert into dk (id) values (1) on conflict (id) do update set qty = dk.qty + 10 returning id, qty;
-- @error 23514
insert into dk (id) values (1) on conflict (id) do update set qty = -1;
update dk set qty = qty * 2 where id <= 3 returning id, qty;
-- @error 23514
update dk set qty = 0 where id = 2;
update dk set status = default, price = default where id = 2 returning status, price;
alter table dk alter column qty set default 42;
insert into dk (id) values (10) returning qty;
alter table dk add constraint dk_qty_small check (qty < 100);
-- @error 23514
insert into dk (id, qty) values (11, 150);
insert into dk (id) values (12) returning qty;
alter table dk drop constraint dk_qty_small;
insert into dk (id, qty) values (13, 150) returning qty;
alter table dk alter column status drop default;
insert into dk (id) values (14) returning status;
alter table dk add column extra int default 7;
alter table dk add constraint dk_extra check (extra <> 8);
-- @error 23514
insert into dk (id, extra) values (15, 8);
insert into dk (id) values (16) returning extra;
-- @ordered
select id, qty, price, status, extra from dk order by id;

-- String-literal defaults on uuid, bytea, timestamp and date columns
-- (N-140): uuid and bytea were stored as null, so inserts got NULL;
-- timestamp and date showed raw microseconds and days in the catalogs.
-- ADD COLUMN backfills existing rows from the same stored text. ts is
-- timestamptz; a timestamp column is its own type since N-124, and
-- 9y_timestamp_kinds covers it.
create table dl (id int primary key,
  u uuid default '00000000-0000-4000-8000-000000000001',
  b bytea default '\x0102',
  ts timestamptz default '2024-01-01 00:00:00+00',
  d date default '2024-02-03');
insert into dl (id) values (1) returning u, b, ts, d;
alter table dl add column b2 bytea default '\xff';
alter table dl add column u2 uuid default 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11';
alter table dl alter column b set default '\x03';
insert into dl (id) values (2);
-- @ordered
select id, u, b, ts, d, b2, u2 from dl order by id;

-- Views, read again and again, through another view and in a block.
-- @ordered
select * from v1 order by id;
-- @ordered
select * from v2 order by id;
-- @ordered
select * from v2 order by id;
select count(*) from v1 join v2 using (id);
begin;
-- @ordered
select * from v2 order by id;
select count(*) from v1 where us = 'X';
commit;

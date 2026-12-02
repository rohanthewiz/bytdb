-- The reg* types' text input and output (N-092): a name resolves
-- through pg_type, pg_namespace or pg_roles, and ::text prints the
-- name back ("-" for oid 0, the number for an oid naming nothing).
-- regclass did both directions already (D-51). A top-level reg* item
-- is text in bytdb and the reg* type in Postgres, hence @notype there.
-- pg_proc and pg_operator list nothing in bytdb (N-093), so regproc
-- and regoper names appear here only where Postgres misses them too.

-- @setup
create table rt (id bigint primary key, n integer, s text, ts timestamptz, f double precision, b boolean, tags text[]);

-- @queries
select 'integer'::regtype::text, 'int4'::regtype::text, 'INT'::regtype::text, 'pg_catalog.int4'::regtype::text, '"int4"'::regtype::text;
select 'double   precision'::regtype::text, 'float'::regtype::text, 'float(10)'::regtype::text, 'float(30)'::regtype::text, 'real'::regtype::text;
select 'varchar(10)'::regtype::text, 'character varying'::regtype::text, 'text[]'::regtype::text, '_text'::regtype::text, 'text[3]'::regtype::text;
select 'timestamp'::regtype::text, 'timestamptz'::regtype::text, 'timestamp(3) with time zone'::regtype::text, 'timestamp without time zone'::regtype::text, '"timestamp"'::regtype::text;
select 'numeric(10,2)'::regtype::text, 'decimal'::regtype::text, 'bit varying'::regtype::text, 'interval day to second'::regtype::text, 'boolean'::regtype::text;
select 23::regtype::text, 1043::regtype::text, 1009::regtype::text, 0::regtype::text, 99999::regtype::text;
select 'public'::regnamespace::text, 2200::regnamespace::text, 11::regnamespace::text, 'PUBLIC'::regnamespace::text, ' public '::regnamespace::text, 0::regnamespace::text;
select 0::regclass::text, 0::regproc::text, 0::regprocedure::text, 0::regoper::text, 0::regoperator::text, 0::regrole::text;
select 99999::regnamespace::text, 99999::regrole::text, 99999::regproc::text, 99999::regoper::text, 99999::regclass::text;
select '-'::regtype::text, '-'::regclass::text, '-'::regnamespace::text, '-'::regproc::text;
-- @ordered
select attname::text, atttypid::regtype::text from pg_attribute where attrelid = 'rt'::regclass and attnum > 0 order by attnum;
select count(*) from pg_attribute where attrelid = 'rt'::regclass and atttypid = 'integer'::regtype;
select to_regtype('nope') is null, to_regnamespace('nope') is null, to_regtype('nope.int4') is null, to_regnamespace('a.b') is null, to_regrole('nope') is null, to_regprocedure('f') is null, to_regoperator('+(int)') is null;
select to_regtype('int4')::text, to_regnamespace('pg_catalog')::text, to_regclass('rt')::text;
-- @notype
select 23::regtype, 'public'::regnamespace, to_regtype('int4'), to_regclass('rt'), 0::regproc;
-- @error 42704
select 'nope'::regtype;
-- @error 42704
select '"integer"'::regtype;
-- @error 42704
select 'pg_catalog.integer'::regtype;
-- @error 3F000
select 'nope'::regnamespace;
-- @error 3F000
select 'nope.int4'::regtype;
-- @error 42704
select 'nope'::regrole;
-- @error 42883
select 'nope'::regproc;
-- @error 42883
select '~~~~'::regoper;
-- @error 42883
select '~~~~(int,int)'::regoperator;
-- @error 42602
select 'a.b'::regnamespace;
-- @error 22P02
select 'nope'::regprocedure;
-- @error 22P02
select 'nope(int'::regprocedure;
-- @error 42P02
select '+(int)'::regoperator;
-- @error 54023
select '+(int,int,int)'::regoperator;
-- @error 0A000
select 'a.b.c'::regtype;
-- @error 42601
select 'a.b.c.d'::regtype;
-- @error 42601
select 'int4 garbage'::regtype;
-- @error 22023
select 'float(99)'::regtype;
-- @error 42601
select to_regtype('int4 garbage');

-- The built-in functions, operators and casts in pg_proc, pg_operator
-- and pg_cast (N-093), and function-style casts. bytdb lists the rows
-- of Postgres's catalogs that it accepts (sql/builtins.go), so each
-- query here picks rows both sides list: by signature, through
-- regprocedure/regoperator input, which is under test too. Oid
-- columns are bigint in bytdb and name and "char" columns text, so the
-- queries cast them for the type-class comparison.

-- @queries
-- psql's \df now, verbatim.
select n.nspname as "Schema", p.proname as "Name",
  pg_catalog.pg_get_function_result(p.oid) as "Result data type",
  pg_catalog.pg_get_function_arguments(p.oid) as "Argument data types",
  case p.prokind when 'a' then 'agg' when 'w' then 'window' when 'p' then 'proc' else 'func' end as "Type"
from pg_catalog.pg_proc p left join pg_catalog.pg_namespace n on n.oid = p.pronamespace
where p.proname operator(pg_catalog.~) '^(now)$' collate pg_catalog.default
  and pg_catalog.pg_function_is_visible(p.oid)
order by 1, 2, 4;

-- The rows and the renderers, over functions of each kind: plain,
-- overloaded, defaulted, variadic, polymorphic, set-returning, SQL
-- bodies, keyword names, function-style casts, window functions.
-- @ordered
select p.oid::int8, p.proname::text, p.prokind::text, p.provolatile::text, p.proparallel::text, p.proisstrict, p.proretset,
       p.pronargs, p.pronargdefaults, p.prorettype::int8, p.provariadic::int8, p.prolang::int8,
       pg_get_function_arguments(p.oid), pg_get_function_identity_arguments(p.oid),
       pg_get_function_result(p.oid), pg_get_functiondef(p.oid), obj_description(p.oid, 'pg_proc')
from pg_proc p
where p.oid in ('now()'::regprocedure, 'abs(integer)'::regprocedure, 'abs(numeric)'::regprocedure,
  '"left"(text,integer)'::regprocedure, 'lpad(text,integer)'::regprocedure,
  'make_interval(int,int,int,int,int,int,float8)'::regprocedure,
  'format(text,"any")'::regprocedure, 'concat("any")'::regprocedure,
  'array_append(anycompatiblearray,anycompatible)'::regprocedure,
  'generate_series(int,int)'::regprocedure, 'unnest(anyarray)'::regprocedure,
  '"overlay"(text,text,int)'::regprocedure, 'int8(integer)'::regprocedure,
  'date(timestamp with time zone)'::regprocedure, 'row_number()'::regprocedure,
  'lag(anycompatible,integer,anycompatible)'::regprocedure, 'regexp_replace(text,text,text)'::regprocedure,
  'quote_literal(anyelement)'::regprocedure, 'pg_get_functiondef(oid)'::regprocedure)
order by p.oid;

-- Aggregates: the rows, without pg_get_functiondef (which raises).
-- @ordered
select p.oid::int8, p.proname::text, p.prokind::text, pg_get_function_arguments(p.oid), pg_get_function_result(p.oid),
       obj_description(p.oid, 'pg_proc')
from pg_proc p
where p.oid in ('count()'::regprocedure, 'count("any")'::regprocedure, 'sum(integer)'::regprocedure,
  'avg(numeric)'::regprocedure, 'string_agg(text,text)'::regprocedure, 'max(date)'::regprocedure)
order by p.oid;

-- Every overload of these names: bytdb lists all of Postgres's
-- (pg_catalog's: the reference database has citext's in public).
-- @ordered
select p.proname::text, pg_get_function_identity_arguments(p.oid), pg_get_function_result(p.oid)
from pg_proc p where p.proname in ('abs', 'overlay', 'lpad', 'regexp_replace', 'round', 'count')
  and p.pronamespace = 'pg_catalog'::regnamespace
order by 1, 2;

-- Operators, and their regoperator text and descriptions.
-- @ordered
select o.oid::int8, o.oid::regoperator::text, o.oprname::text, o.oprkind::text, o.oprcanmerge, o.oprcanhash,
       format_type(o.oprleft, null), format_type(o.oprright, null), format_type(o.oprresult, null),
       o.oprcom::regoperator::text, o.oprnegate::regoperator::text, obj_description(o.oid, 'pg_operator')
from pg_operator o
where o.oid in ('+(integer,integer)'::regoperator, '-(NONE,integer)'::regoperator,
  '||(text,text)'::regoperator, '~(text,text)'::regoperator, '->>(jsonb,text)'::regoperator,
  '<(date,timestamp with time zone)'::regoperator, '=(text,text)'::regoperator,
  '*(money,double precision)'::regoperator, '?&(jsonb,text[])'::regoperator)
order by o.oid;

-- psql's \dC over the casts between bytdb's types, less the nine whose
-- cast function applies a typmod (below). Compared as a set: Postgres
-- sorts "timestamp without time zone" first under its en_US
-- collation, bytdb bytewise.
select pg_catalog.format_type(castsource, null) as "Source type",
       pg_catalog.format_type(casttarget, null) as "Target type",
       case when c.castmethod = 'b' then '(binary coercible)'
            when c.castmethod = 'i' then '(with inout)'
            else p.proname::text end as "Function",
       case when c.castcontext = 'e' then 'no' when c.castcontext = 'a' then 'in assignment' else 'yes' end as "Implicit?"
from pg_catalog.pg_cast c left join pg_catalog.pg_proc p on c.castfunc = p.oid
where c.castsource in (16, 17, 19, 20, 21, 23, 25, 26, 700, 701, 1043, 1082, 1114, 1184, 2950, 3802,
                       1700, 1186, 790, 1560, 1562, 24, 2202, 2203, 2204, 2205, 2206, 4089, 4096)
  and c.casttarget in (16, 17, 19, 20, 21, 23, 25, 26, 700, 701, 1043, 1082, 1114, 1184, 2950, 3802,
                       1700, 1186, 790, 1560, 1562, 24, 2202, 2203, 2204, 2205, 2206, 4089, 4096)
  and c.castsource <> c.casttarget and c.casttarget <> 'bit'::regtype
order by 1, 2;

-- The typmod-applying cast functions (numeric(numeric, integer), bit(
-- bigint, integer) ...) take two or three arguments, which no
-- function-style cast does, so bytdb cannot call them and pg_proc does
-- not list them: \dC's Function column is empty for these casts.
-- @bytdb: typmod cast functions are not catalogued
select pg_catalog.format_type(castsource, null), pg_catalog.format_type(casttarget, null), p.proname::text
from pg_catalog.pg_cast c left join pg_catalog.pg_proc p on c.castfunc = p.oid
where c.castsource in ('numeric'::regtype, 'bigint'::regtype) and c.casttarget in ('numeric'::regtype, 'bit'::regtype)
order by 1, 2;

-- reg* input and output over the catalogued names.
select 'now'::regproc::oid::int8, 'abs(int)'::regprocedure::oid::int8, 'pg_catalog.now'::regproc::oid::int8,
       '-(NONE,integer)'::regoperator::oid::int8, '+(integer,integer)'::regoperator::oid::int8, '?&'::regoper::oid::int8;
select 1397::regproc::text, 1299::regproc::text, 'left'::regproc::oid::regproc::text, 3539::regprocedure::text,
       551::regoper::text, 551::regoperator::text, 558::regoperator::text, 2803::regproc::text;
select to_regproc('abs') is null, to_regoper('+') is null, to_regproc('now')::oid::int8, to_regprocedure('abs(int)')::oid::int8;
select obj_description(1299), obj_description(551, 'pg_operator'), obj_description(1299, 'pg_operator');
select format_type('anyarray'::regtype, null), format_type(2276, null), 'regclass'::regtype::oid::int8;

-- Function-style casts.
select int8(5), date('2020-01-02 03:04'::timestamp), text(true), int4('7'), float8(1), "numeric"(5), name('x');
select pg_catalog.int8(5), "int8"(6), int8(1.9::float8), text(1.5), bool('t'), money(5);
select quote_ident('overlay'), quote_ident('time'), quote_ident('values'), quote_ident('name');

-- @error 42725
select 'abs'::regproc;
-- @error 42725
select '+'::regoper;
-- @error 42809
select pg_get_functiondef('count()'::regprocedure);
-- @error 42883
select 'public.now'::regproc;
-- @error 42883
select 'abs(text)'::regprocedure;
-- @error 42883
select '+(integer,text)'::regoperator;
-- @error 42883
select int4(1, 2);

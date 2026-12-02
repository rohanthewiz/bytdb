-- Array and vector subscripts (N-097): text[] is 1-based, an index out
-- of bounds or NULL gives NULL, and the catalog's oidvector/int2vector
-- columns are 0-based. Text has no subscripts.

-- @setup
create table sb (id int primary key, a text[], s text);
insert into sb values (1, '{x,y,NULL}', 'x'), (2, '{}', null), (3, null, null);

-- @queries
select (array['a','b'])[1], (array['a','b'])[3], (array['a'])[null], ('{x,y}'::text[])[2];
-- @ordered
select id, a[1], a[2], a[3], a[0], a[id] from sb order by id;
select (array[1, 2])[2] + 1, (array[date '2024-01-01'])[1] + 1;
select proargtypes[0]::int8, proargtypes[1]::int8, proargtypes[2] is null from pg_proc where proname = 'left';
select t.typname::text from pg_proc p join pg_type t on t.oid = p.proargtypes[0] where p.proname = 'left';
-- @error 42804
select s[1] from sb;
-- @error 42804
select a[true] from sb;

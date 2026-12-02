-- || over arrays (N-088): array || array is array_cat, array || element
-- array_append, element || array array_prepend, with their NULL rules
-- (a NULL array yields the other side; a NULL element is an entry). An
-- untyped literal beside an array reads as an array, so 'c' there is a
-- malformed array literal (22P02) and NULL a NULL array; only a typed
-- value is an element. It used to concatenate the arrays' text:
-- tags || tags was {a,b}{a,b}.
-- Over a text[] column the result is text[] on both sides. Over an
-- ARRAY[...] of another element type Postgres says integer[], numeric[]
-- ... where bytdb's one array type is text[], so those are @notype.

-- @setup
create extension if not exists citext;
create table ac (id int primary key, tags text[], s text, c citext);
insert into ac values (1, '{a,b}', 'x', 'Ci'), (2, null, null, null), (3, '{}', 'y', null);

-- @queries
-- array || array, and an untyped literal read as one.
select id, tags || tags, tags || array['c'], array['c'] || tags, tags || null::text[] from ac;
select id, tags || null, null || tags, tags || '{c,d}', tags || '{"a b",c}', tags || '{}' from ac;
select id, tags || array[null] from ac;
-- array || element and element || array, NULLs on either side.
select id, tags || s, s || tags, tags || null::text, null::text || tags from ac;
select id, tags || 'c'::text, tags || 'a'::varchar, tags || 'null'::text, tags || '"q"'::text from ac;
-- citext appends as text; CASE and coalesce over untyped literals are text.
select id, tags || c, tags || case when id > 1 then 'a' else 'b' end, tags || coalesce(null, 'q') from ac;
-- Chains decide each || from its own operands.
select id, 'z' || 'q' || tags, tags || (s || 'q'), tags || tags || s || tags from ac;
-- The result is a text[]: it compares, and functions see its elements.
select id, tags = tags || '{}', array_length(tags || s, 1), array_to_string(s || tags, '-') from ac;
select id from ac where tags || 'w'::text = '{a,b,w}';
-- ARRAY constructors.
select array['a'] || array['b'], array['a'] || null, array[null] || 'x'::text, null::text[] || null::text;
select array(select s from ac where s is not null order by id) || array['a'];
-- @notype
select array[1, 2] || 3, array[1, 2] || array[3], 1 || (2 || array[3]), array[1] || 2 || 3;
-- @notype
select array[true] || false, array[1] || null, array[1] || null::int, null::int || array[1], array[1] || '{2}';
-- Widening: the element or the constructor's elements join one type.
-- @notype
select array[1] || 2.5, array[2.5] || 1, array[1] || array[2.5], array[1.50] || 2::float8;
-- @notype
select array[date '2024-03-05'] || timestamptz '2024-03-06 10:00+00', array[timestamptz '2024-03-06 10:00+00'] || date '2024-03-05';
-- DML.
-- @ordered
update ac set tags = tags || s where id in (1, 3) returning id, tags;
-- @ordered
update ac set tags = tags || '{q}' where id = 2 returning id, tags;
-- An untyped non-array literal is malformed, wherever it sits.
-- @error 22P02
select tags || 'c' from ac;
-- @error 22P02
select 'c' || tags from ac;
-- @error 22P02
select tags || tags || 'z' from ac;
-- @error 22P02
select array['a'] || 'b';
-- @error 22P02
select array[1, 2] || '3';
-- A typed element of another type has no operator.
-- @error 42883
select tags || 1 from ac;
-- @error 42883
select 1 || tags from ac;
-- @error 42883
select tags || now() from ac;
-- @error 42883
select tags || array[1] from ac;
-- @error 42883
select array['x'] || 1;
-- @error 42883
select array[1] || 'x'::text;

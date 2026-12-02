-- The array functions (N-090): array_cat, array_append and
-- array_prepend (the functions behind || over arrays, N-088),
-- array_remove, array_position and cardinality. They were all 42883
-- before; psql's \sv calls array_remove. The concatenating three share
-- ||'s results and NULL rules, but an untyped argument in an element
-- position is an element: array_append(tags, 'c') is {a,b,c} where
-- tags || 'c' is a malformed array literal. array_remove and
-- array_position compare with the element type's equality and treat
-- NULL as equal to NULL. Over an ARRAY[...] of another element type
-- Postgres says integer[], numeric[] ... where bytdb's one array type
-- is text[], so those are @notype.

-- @setup
create extension if not exists citext;
create table af (id int primary key, tags text[], s text, c citext);
insert into af values (1, '{a,b}', 'x', 'Ci'), (2, null, null, null), (3, '{}', 'y', null);

-- @queries
-- array_cat: a NULL side returns the other; an untyped argument is an
-- array literal.
select id, array_cat(tags, tags), array_cat(tags, '{c}'), array_cat(tags, null), array_cat(null, tags) from af;
-- array_append / array_prepend: the untyped argument is an element.
select id, array_append(tags, 'c'), array_append(tags, null), array_append(tags, s), array_append(tags, c) from af;
select id, array_prepend('c', tags), array_prepend(null, tags), array_prepend(s, tags) from af;
select id, pg_catalog.array_append(tags, 'c') from af;
-- Two untyped arguments resolve to text.
select array_cat('{a}', '{b}'), array_append('{a}', 'x'), array_append(null, 'x'), array_cat(null, null);
-- array_remove and array_position over text.
select id, array_remove(tags, 'a'), array_remove(tags, s), array_remove(array_append(tags, null), null), array_remove(tags, 'A'::citext) from af;
select id, array_position(tags, 'b'), array_position(array_cat(tags, tags), 'a', 2), array_position(array_append(tags, null), null), array_position(tags, c) from af;
select array_remove('{a,b}', 'a'), array_remove(null, null), array_position(null::text[], 'a', null), array_position(null, null);
select array_position(array[1, 2], 2, -3), array_position(array[1, 2], 2, 0), array_position(array[1, 2], 2, 5), array_position(array['a', null], null);
-- cardinality: NULLs count, {} is 0, NULL is NULL.
select id, cardinality(tags), cardinality(array_append(tags, s)) from af;
select cardinality(array[]::text[]), cardinality('{a,b}'::text[]), cardinality(array_remove(array['a', null], null));
-- Typed elements: resolution, widening and the type's own equality.
-- @notype
select array_append(array[1, 2], '3'), array_append(array[1, 2], 2.5), array_prepend(1.5, array[1, 2]), array_append(array[1.50], 2::float8);
-- @notype
select array_cat(array[1], array[2.5]), array_cat(array[1, 2], array[3]), array_cat(array[1], '{2,3}');
-- @notype
select array_remove(array[1.50, 2.5, 1.5], 1.5), array_remove(array[1, 2, 1], 1), array_remove(array[1, 2, 3], 2.0), array_remove(array[1, 2], 1::numeric);
-- @notype
select array_remove(array[true, null, false], null), array_remove(array['A'::citext, 'b'], 'a');
select array_position(array[interval '1 day', interval '2 hours'], interval '24 hours'), array_position(array['2020-01-01'::date], '2020-01-01'::timestamptz), array_position(array[1.5, 2], 2);
-- Nesting, and the result as a text[] for the old functions.
select array_append(array_remove(array['a', 'b'], 'a'), 'z'), array_length(array_remove(array['a', 'b', 'a'], 'a'), 1), array_to_string(array_prepend('z', array['a', 'b']), '-');
-- DML.
-- @ordered
update af set tags = array_append(tags, s) where id in (1, 3) returning id, tags;
update af set tags = array_remove(tags, 'a') returning id, tags;
-- Wrong shapes and element types: 42883.
-- @error 42883
select array_append(tags, tags) from af;
-- @error 42883
select array_prepend(tags, tags) from af;
-- @error 42883
select array_cat(tags, s) from af;
-- @error 42883
select array_append(tags, 1) from af;
-- @error 42883
select array_append(s, 'x') from af;
-- @error 42883
select array_cat(array[1], array['a']);
-- @error 42883
select array_remove(tags, 1) from af;
-- @error 42883
select array_position(tags, 1) from af;
-- @error 42883
select array_position(array[1, 2, 3], 3, 2.5);
-- @error 42883
select cardinality(s) from af;
-- @error 42883
select array_remove(tags, 'a', 'b') from af;
-- A malformed literal in an array position, a bad one in an element
-- position.
-- @error 22P02
select array_cat(tags, 'c') from af;
-- @error 22P02
select array_append(array[1, 2], 'x');
-- anyarray has no default for an unknown.
-- @error 42804
select cardinality('{a,b}');
-- @error 42804
select cardinality(null);
-- @error 22004
select array_position(array['a'], 'a', null);

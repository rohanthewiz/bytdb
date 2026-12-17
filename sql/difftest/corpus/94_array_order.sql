-- text[] ordering (N-139): arrays compare element by element, as
-- Postgres's array_cmp does: a NULL element after every value and equal
-- to another NULL, and an array that is a prefix of another first. The
-- literal's text decided it before, so {"a b"} sorted before {a} (the
-- quote) and {NULL,a} before {a}. Every path that orders: the operators
-- (WHERE leaves, BETWEEN, joins), plain, top-N, DISTINCT, set operation,
-- grouped, window and in-aggregate sorts, min/max and greatest/least.
-- The index on v must not satisfy ORDER BY v: its stored order is the
-- literal text.

-- @setup
create table ao (id int primary key, v text[], g int);
create index ao_v on ao (v);
insert into ao values (1, '{"a b"}', 1), (2, '{a}', 1), (3, '{ac}', 2), (4, '{"i "}', 2),
  (5, '{NULL,a}', 1), (6, '{a,NULL}', 2), (7, '{}', 1), (8, null, 2);

-- @queries
select array['a b'] < array['a'], array['a', null] > array['a', 'b'], array[]::text[] < array['a'],
  array['a'] < array['a', 'b'], array[null]::text[] = array[null]::text[], array[null]::text[] < array['z'],
  '{a}'::text[] < '{"a b"}', array['b'] > '{a,c}', array['a', null] < array['a', null, 'x'], array['a'] >= array['a'];
-- @ordered
select id from ao order by v, id;
-- @ordered
select id from ao order by v limit 4;
-- @ordered
select id from ao order by v desc nulls last, id limit 3;
-- @ordered
select distinct v from ao order by v;
-- @ordered
select v from ao union select '{b}'::text[] order by 1;
-- @ordered
select g, max(v), min(v) from ao group by g order by g;
-- @ordered
select max(v) m from ao group by g order by m;
select string_agg(id::text, ',' order by v, id) from ao;
-- @ordered
select id, row_number() over (order by v, id) from ao order by id;
-- @ordered
select id, max(v) over (order by id rows between 1 preceding and 1 following) from ao order by id;
select greatest(array['a b'], array['a'], array['ac']), least(array['a b'], array['a']);
-- @ordered
select id from ao where v < '{b}' order by id;
-- @ordered
select id from ao where '{b}' > v order by id;
-- @ordered
select id from ao where v between '{a}' and '{ac}' order by id;
-- @ordered
select id from ao where not (v < '{b}') order by id;
-- @ordered
select b.id from ao a join ao b on a.v < b.v where a.id = 2 order by 1;
-- = keeps meaning element equality.
select id from ao where v = '{ a , NULL }';

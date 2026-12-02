-- ARRAY[...] and ARRAY(SELECT ...) over typed elements (N-079): each
-- element renders through its type's output function, as array_out
-- does (a date as 2024-03-05, not its day number; a boolean as t/f),
-- and the elements resolve to one common type first, as Postgres's
-- select_common_type does (date widens to timestamp, integer to
-- numeric; unrelated types are refused with 42804).
-- bytdb's only array type is text[], and it does not type the
-- constructor at all yet (N-084), so every array result is @notype:
-- Postgres says timestamptz[], date[], ... where bytdb says text.
-- Timestamps use timestamptz: bytdb has one timestamp type, which
-- renders with its zone.

-- @setup
set timezone = 'UTC';
create extension if not exists citext;
create table arr (id int primary key, ts timestamptz, d date, u uuid, b bool, iv interval, m money, by bytea, f float8, n numeric, c citext);
insert into arr values
  (1, '2024-03-05 10:30:00+00', '2024-03-05', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', true, '1 day 2 hours', 1.5, '\x0102', 1e20, 1.50, 'Ci'),
  (2, '2024-03-06 00:00:00+00', '2024-03-06', null, false, '-3 mons', 0, '\x', 0.5, 2, null);

-- @queries
-- Each element type's own text, from columns and from literals.
-- @notype
select id, array[ts, ts], array[d], array[u], array[b], array[iv], array[m], array[by], array[f], array[n] from arr;
-- @notype
select array[timestamptz '2024-03-05 10:30:00+00'], array[date '2024-03-05', null], array['a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid];
-- @notype
select array[true, false], array[money '1.5'], array[interval '1 day 2 hours'], array['\x0102'::bytea];
-- An untyped literal takes the typed element's type (and its input form).
-- @notype
select array[date '2024-03-05', '2024-3-6'];
-- @notype
select array[1, '5'];
-- Narrower elements widen to the common type.
-- @notype
select array[date '2024-03-05', timestamptz '2024-03-05 10:00+00'];
-- @notype
select array[1, 2.5], array[1.50::numeric, 2::float8];
-- @notype
select array[d, ts] from arr;
-- NULLs and all-untyped arrays are text[], as in Postgres (N-084).
select array[null, null], array['a b', 'c'];
-- No common type: Postgres's wording, SQLSTATE 42804.
-- @error 42804
select array[1, true];
-- @error 42804
select array[date '2024-03-05', 1];
-- @error 42804
select array['a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid, date '2024-03-05'];
-- @error 42804
select array[money '1', 2];
-- ARRAY(SELECT ...) renders its column's type the same way.
-- @notype
select array(select d from arr order by d), array(select b from arr order by id), array(select ts from arr order by id limit 1);
-- @notype
select array(select u from arr where u is not null);
-- A citext column inside ARRAY(SELECT ...) or EXISTS (SELECT ...).
-- @notype
select array(select c from arr where c is not null), exists (select c from arr);
-- Functions over the constructed array see the element text.
select array_to_string(array[d, d], ',') from arr order by id;
-- @notype
select unnest(array[date '2024-03-05', date '2024-03-06']);
select array_length(array[ts, ts, ts], 1) from arr where id = 1;
-- interval elements follow IntervalStyle, as interval_out does.
set intervalstyle = iso_8601;
-- @notype
select array[interval '1 day 2 hours'], array(select iv from arr order by id);
reset intervalstyle;

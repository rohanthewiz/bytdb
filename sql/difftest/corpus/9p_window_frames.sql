-- Window frames that move (NP-43): sliding, shrinking and skipping ROWS
-- frames, RANGE offsets over int / numeric / float / timestamp / date
-- keys (month arithmetic included), GROUPS frames, and every EXCLUDE
-- mode, over each aggregate that bytdb computes by retracting rows (count,
-- integer and numeric sum/avg, money, bool_and/or, every, bit_xor), by
-- a monotonic deque (min, max) or by recomputing each frame (float
-- sums, which Postgres also restarts per frame). The data carries the
-- inverse's hard cases: NULLs, numerics of mixed scales whose largest
-- leaves the frame, NaN and both infinities, bigints whose total
-- leaves int64, and min/max ties spelled differently (1.0 and 1.00).
-- Text values are lowercase so no collation enters.

-- @setup
create table wf (id int primary key, g int, k int, x int, xb bigint, n numeric, f float8, b bool, s text, m money, ts timestamp, d date);
insert into wf values
  (1, 1, 1, 5, 9223372036854775000, 1.000, 1.5, true, 'b', '1.25', '2024-01-31 00:00', '2024-01-31'),
  (2, 1, 2, null, 1, 2, 0.1, false, 'a', '2.50', '2024-02-29 12:00', '2024-02-29'),
  (3, 1, 2, 3, 9223372036854775000, 3.5, null, true, null, null, '2024-03-30 12:00', '2024-03-30'),
  (4, 1, 3, 6, -5, 'NaN', -2, true, 'bb', '100', '2024-03-31 00:00', '2024-03-31'),
  (5, 2, 3, null, 7, 4, 3, null, 'zz', '-3', '2024-04-30 00:00', '2024-04-30'),
  (6, 2, 5, 7, 12, 1.25, 1e30, true, '', '1.25', '2024-05-01 00:00', '2024-05-01'),
  (7, 2, 8, 0, 3, 'Infinity', 1.5, false, 'a', '0', null, null),
  (8, null, 8, 255, 256, 1.0, 'NaN', true, 'b', '5', '2024-05-31 00:00', '2024-05-31'),
  (9, null, null, 256, null, 1.00, 0.1, null, 'c', null, '2024-06-30 00:00', '2024-06-30'),
  (10, 3, 13, -7, 1000, '-Infinity', 2, false, 'a', '7.77', '2024-07-31 00:00', '2024-07-31'),
  (11, 3, 13, 1000, -9223372036854775000, 0.125, -0.5, true, 'd', '1', '2024-08-31 00:00', '2024-08-31'),
  (12, 3, 21, 9, 2, 2.25, 0.25, true, 'e', '2', '2024-09-30 00:00', '2024-09-30');

-- @queries
select id, sum(x) over (order by id rows between 1 preceding and 1 following), avg(x) over (order by id rows between 2 preceding and current row), count(x) over (order by id rows between current row and 2 following) from wf;
select id, sum(xb) over (order by id rows between 1 preceding and current row), avg(xb) over (order by id rows between 1 preceding and 1 following) from wf;
select id, sum(n) over (order by id rows between 1 preceding and current row), avg(n) over (order by id rows between 1 preceding and 1 following) from wf;
select id, sum(n) over (order by id rows between 3 preceding and 3 following), avg(n) over (order by id rows between 4 preceding and current row) from wf;
select id, sum(m) over (order by id rows between 2 preceding and current row) from wf;
select id, sum(f) over (order by id rows between 1 preceding and 1 following), avg(f) over (order by id rows between 1 preceding and current row) from wf;
select id, min(x) over w, max(x) over w, min(n) over w, max(n) over w, min(s) over w, max(s) over w, min(f) over w from wf window w as (order by id rows between 1 preceding and 1 following);
select id, bool_and(b) over w, bool_or(b) over w, every(b) over w from wf window w as (order by id rows between 1 preceding and current row);
select id, bit_xor(x) over (order by id rows between 1 preceding and 1 following), bit_xor(xb) over (order by id rows between current row and 2 following) from wf;
select id, count(*) filter (where b) over w, sum(x) filter (where x > 4) over w, min(n) filter (where g = 1) over w, avg(n) filter (where s <> 'a') over w from wf window w as (order by id rows between 2 preceding and 1 following);
select id, sum(x) over (partition by g order by id rows between 1 preceding and current row), max(f) over (partition by g order by k, id rows between current row and 1 following), sum(x * 2 + k) over (partition by b order by id rows 2 preceding) from wf;
select id, sum(x) over (order by id rows between current row and unbounded following), min(n) over (order by id rows between current row and unbounded following), count(*) over (order by id rows between 2 following and unbounded following) from wf;
select id, sum(x) over (order by id rows between 1 following and 3 following), max(s) over (order by id rows between 3 preceding and 1 preceding), avg(n) over (order by id rows between 2 following and 4 following) from wf;
select id, sum(x) over (order by k range between 1 preceding and 1 following), count(*) over (order by k range between 2 preceding and current row), max(x) over (order by k desc range between current row and 3 following) from wf;
select id, avg(x) over (order by n range between 1 preceding and 1 following), count(*) over (order by n desc range between 0.5 preceding and 2 following) from wf;
select id, sum(x) over (order by f range between 0.5 preceding and 0.5 following), min(n) over (order by f range between 1 preceding and current row) from wf;
select id, sum(x) over (order by ts range between '1 mon' preceding and current row), count(*) over (order by ts range between '1 mon' preceding and '1 mon' following exclude current row), max(x) over (order by ts range between '1 mon' preceding and current row) from wf;
select id, sum(x) over (order by d range between '30 days' preceding and current row), min(x) over (order by d range between '1 mon' preceding and '15 days' following), bool_or(b) over (order by d range between current row and '2 mons' following) from wf;
select id, sum(x) over (order by k groups between 1 preceding and 1 following), max(n) over (order by k groups between current row and 1 following), count(*) over (order by k groups between 2 preceding and 1 preceding) from wf;
select id, sum(x) over w, avg(x) over w, count(*) over w, bool_or(b) over w, sum(n) over w from wf window w as (order by id rows between unbounded preceding and unbounded following exclude current row);
-- A ROWS frame over tied keys depends on how the ties are ordered,
-- which each engine chooses for itself; aggregating the key alone, and
-- not naming the row, is the same under every tie order.
select k, sum(k) over w, count(k) over w, min(k) over w, max(k) over w from wf window w as (order by k rows between 2 preceding and 2 following exclude group);
select id, sum(n) over w, avg(xb) over w, sum(m) over w from wf window w as (order by k range between 1 preceding and 1 following exclude ties);
select id, bit_xor(x) over w, every(b) over w, count(*) over w from wf window w as (order by k groups between 1 preceding and 1 following exclude current row);
select k, sum(k) over w, count(*) over w, max(k) over w from wf window w as (order by k nulls first rows between 1 preceding and 2 following exclude ties);
select id, sum(x) over w, max(n) over w from wf window w as (order by k nulls first, id rows between 1 preceding and 2 following exclude ties);
select id, sum(x) over w from wf window w as (order by id rows between unbounded preceding and current row exclude current row);
-- The row whose 10 / x divides by zero is only ever its own frame's
-- excluded row, which Postgres never evaluates.
select id, sum(10 / x) over (order by id rows between current row and current row exclude current row) from wf;
-- @error 22012
select id, sum(10 / x) over (order by id rows between 1 preceding and current row exclude current row) from wf;
select id, row_number() over (partition by g order by k, id), rank() over (partition by g order by k), dense_rank() over (order by k nulls first), percent_rank() over (partition by b order by k) from wf;
select id, row_number() over (partition by g, b order by s desc nulls last, id), rank() over (partition by x % 2 order by f) from wf;
select g, sum(sum(x)) over (order by g nulls first rows between 1 preceding and current row), max(count(*)) over (order by g rows between current row and 1 following), avg(sum(n)) over (order by g rows between 1 preceding and 1 following) from wf group by g;

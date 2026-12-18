-- RANGE offset frames whose exact edges move backward (N-125).
-- `ts - interval '1 mon'` clamps the day to the shorter month, so a
-- later key can reach back further than an earlier one:
--
--   2024-03-29 22:00 - 1 mon = 2024-02-29 22:00
--   2024-03-30 00:00 - 1 mon = 2024-02-29 00:00   (earlier, for a later key)
--
-- Postgres's nodeWindowAgg resumes each frame edge from the previous
-- row's and only advances it, so the frames' heads and tails are the
-- running maxima of the edges the offsets define. b = 2^(id-1), so a
-- frame's sum names the rows in it. Each query covers one edge (head or
-- tail), one offset direction and one sort order. The value functions
-- return ts rather than id: the NULL keys are peers, which of them sorts
-- first is each engine's own choice, and every NULL ts reads the same
-- (the non-NULL ts are all distinct).
--
-- Under a zone with DST, Postgres's timestamptz - '1 day' steps back
-- the same way across the fall-back hour (01:15 EST is later than 01:30
-- EDT, but a day earlier it is the earlier local time). bytdb computes
-- timestamptz in UTC whatever TimeZone says (docs/gotchas.md), so day
-- offsets never step backward there and only months can be pinned.

-- @setup
create table mr (id int primary key, g int, ts timestamp, b int);
insert into mr values
  (1, 1, '2024-01-30 22:00', 1), (2, 1, '2024-01-31 00:00', 2),
  (3, 1, '2024-02-28 12:00', 4), (4, 1, '2024-02-29 00:00', 8),
  (5, 1, '2024-02-29 06:00', 16), (6, 1, '2024-02-29 22:00', 32),
  (7, 1, '2024-02-29 23:00', 64), (8, 1, '2024-03-29 22:00', 128),
  (9, 1, '2024-03-30 00:00', 256), (10, 1, '2024-03-31 12:00', 512),
  (11, 1, null, 1024), (12, 1, null, 2048),
  (21, 2, '2023-03-29 22:00', 1), (22, 2, '2023-03-30 00:00', 2),
  (23, 2, '2023-02-28 00:00', 4), (24, 2, '2023-02-28 23:00', 8),
  (25, 2, '2023-04-30 00:00', 16), (26, 2, '2023-05-30 23:00', 32),
  (27, 2, '2023-05-31 00:00', 64);

-- @queries
-- Head, PRECEDING: id 9's exact head is id 4, Postgres keeps id 6.
select id, sum(b) over w, first_value(ts) over w, count(*) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and current row);
-- Tail, PRECEDING: id 9's exact tail is id 4, Postgres keeps id 6.
select id, sum(b) over w, last_value(ts) over w from mr where g = 1 window w as (order by ts range between unbounded preceding and '1 mon' preceding);
select id, sum(b) over w, first_value(ts) over w, last_value(ts) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and '1 mon' preceding);
-- FOLLOWING: 01-30 22:00 + 1 mon = 02-29 22:00, 01-31 00:00 + 1 mon = 02-29 00:00.
select id, sum(b) over w, last_value(ts) over w from mr where g = 1 window w as (order by ts range between current row and '1 mon' following);
select id, sum(b) over w, first_value(ts) over w from mr where g = 1 window w as (order by ts range between '1 mon' following and unbounded following);
-- DESC: PRECEDING runs toward later keys, so the clamp hits the + side.
select id, sum(b) over w, first_value(ts) over w from mr where g = 1 window w as (order by ts desc range between '1 mon' preceding and current row);
select id, sum(b) over w, last_value(ts) over w from mr where g = 1 window w as (order by ts desc range between current row and '1 mon' following);
select id, sum(b) over w, first_value(ts) over w from mr where g = 1 window w as (order by ts desc nulls last range between '1 mon' preceding and '1 mon' following);
-- EXCLUDE, and aggregates with no inverse (the deque and recompute paths).
select id, sum(b) over w, first_value(ts) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and current row exclude current row);
select id, sum(b) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and '1 mon' following exclude group);
select id, max(b) over w, min(b) over w, string_agg(id::text, ',' order by id) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and current row);
select id, nth_value(ts, 2) over w, last_value(ts) over w from mr where g = 1 window w as (order by ts range between '1 mon' preceding and '1 mon' following);
-- Every partition starts its edges over: partition 2's 2023 dates are
-- earlier than partition 1's.
select id, g, sum(b) over w, first_value(ts) over w, last_value(ts) over w from mr window w as (partition by g order by ts range between '1 mon' preceding and '1 mon' preceding);
select id, g, sum(b) over w from mr window w as (partition by g order by ts nulls first range between '1 mon' preceding and current row);

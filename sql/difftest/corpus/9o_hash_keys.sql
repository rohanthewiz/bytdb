-- Hash keys (NP-42): GROUP BY over one int, text, float or date key and
-- over two keys, the ungrouped one-group path, hash joins (int = int and
-- date = date by int64, int = float on the float line, text = text, LEFT
-- JOIN, a catalog oid join), the per-row key probes (count DISTINCT, IN
-- lists and subqueries, DISTINCT, INTERSECT / EXCEPT ALL), and string_agg
-- streamed (no ORDER BY in the call) and held (ORDER BY, one key or two).
-- No join column is indexed, so every join here is a hash join in bytdb.
--
-- string_agg without ORDER BY concatenates in input order, which for a
-- grouped query depends on Postgres's plan (a sort below a GroupAggregate
-- is not stable), so the streamed path is compared where the order is
-- the scan's (one table, inserted in key order) or the window's.

-- @setup
create extension if not exists citext;
create table hk_g (id int primary key, k int, s text, f float8, dt date);
insert into hk_g values
  (1, 3, 'b', 1.5, '2024-01-02'), (2, null, 'a', 2, '2024-01-01'), (3, 1, null, 1.5, null),
  (4, 3, 'b', null, '2024-01-02'), (5, 1, 'a', 3, '2024-01-03'), (6, null, null, 2, '2024-01-01'),
  (7, -2, '', 0, '2024-01-03');
create table hk_h (hk int, hs text, hf float8, hdt date, hid int primary key);
insert into hk_h values (3, 'b', 3, '2024-01-02', 10), (1, 'a', 1.5, '2024-01-03', 11),
  (3, 'x', 2, null, 12), (null, null, null, '2024-01-01', 13), (7, '', 0, '2024-01-01', 14);
create table hk_sa (id int primary key, g int, s text, sep text, c citext);
insert into hk_sa values
  (1, 1, 'x', '-', 'Ab'), (2, 1, null, '+', null), (3, 1, '', null, 'cD'), (4, 1, 'y', '/', 'Ab'),
  (5, 2, null, ',', null), (6, 3, '', ',', ''), (7, 4, 'z', ',', 'Q'), (8, 4, 'x', ';', 'q');

-- @queries
-- GROUP BY: one key of each kind, NULL keys, an expression, two keys,
-- a grouped primary key's other columns, and no GROUP BY at all.
select k, count(*), sum(id) from hk_g group by k;
select s, count(*) from hk_g group by s;
select f, count(*) from hk_g group by f;
select dt, count(*) from hk_g group by dt;
select k * 2, count(*) from hk_g group by k * 2;
select k, s, count(*) from hk_g group by k, s;
-- @ordered
select k, count(*) from hk_g group by k order by k nulls first;
select id, k, s from hk_g where id < 3 group by id;
select count(*), sum(k), string_agg(s, ',') from hk_g where id > 100;
select count(*), sum(k) from hk_g;

-- Hash joins.
select g.id, h.hid from hk_g g join hk_h h on h.hk = g.k;
select g.id, h.hid from hk_g g join hk_h h on h.hdt = g.dt;
select g.id, h.hid from hk_g g join hk_h h on h.hf = g.k;
select g.id, h.hid from hk_g g join hk_h h on h.hk = g.f;
select g.id, h.hid from hk_g g join hk_h h on h.hs = g.s;
select g.id, h.hid from hk_g g left join hk_h h on h.hk = g.k;
select count(*) from hk_g g join hk_h h on h.hk = g.k join hk_h h2 on h2.hs = h.hs;
select g.k, count(h.hid) from hk_g g left join hk_h h on h.hk = g.k group by g.k;
-- @ordered
-- @notype
select a.attname from pg_attribute a join pg_class c on c.oid = a.attrelid
  where c.relname = 'hk_h' and a.attnum > 0 order by a.attnum;

-- The per-row key probes.
select count(distinct k), count(distinct s), count(distinct f) from hk_g;
select id from hk_g where k in (1, 3);
select id from hk_g where k in (select hk from hk_h);
select id from hk_g where s in (select hs from hk_h);
select distinct k from hk_g;
select distinct s, k from hk_g;
select k from hk_g intersect select hk from hk_h;
select k from hk_g except all select hk from hk_h;
select k from hk_g union select hk from hk_h;
select array(select distinct s from hk_g order by 1);

-- string_agg, streamed: input order is the scan's here.
select string_agg(s, ',') from hk_sa;
select string_agg(s, sep) from hk_sa;
select string_agg(s, ',') filter (where id <> 1) from hk_sa;
select string_agg(c, '.') from hk_sa;
select string_agg(s, c) from hk_sa where g = 1;
select string_agg(s, ',') from hk_sa where g = 2;
select string_agg(s, ',') from hk_sa where g = 3;
-- string_agg, held: one ORDER BY key, two, NULLS FIRST.
-- @ordered
select g, string_agg(s, ',' order by s) from hk_sa group by g order by g;
-- @ordered
select g, string_agg(s, sep order by id desc) from hk_sa group by g order by g;
select string_agg(s, ',' order by g desc, s) from hk_sa;
select string_agg(s, ',' order by sep nulls first, id) from hk_sa;
-- Windows: a running frame reads the aggregate after every row; a
-- partitioned one; a sliding frame recomputes per row.
-- @ordered
select id, string_agg(s, ',') over (order by id) from hk_sa order by id;
-- @ordered
select id, string_agg(s, sep) over (partition by g order by id) from hk_sa order by id;
-- @ordered
select id, string_agg(s, ',') over (order by id rows between 1 preceding and current row) from hk_sa order by id;

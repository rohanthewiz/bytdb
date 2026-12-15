-- Planner and join strategies (NP-44): none of these may change an
-- answer, so each shape is compared with Postgres on rows that reach
-- the edges.
--
-- Typed literals (col = 'x'::type) on a primary key or an index column
-- of every pushable type, with each operator and both ways round.
-- IS NULL on index columns: ascending, descending first column, unique
-- (repeated NULLs), and before an equality on the next column; under
-- ORDER BY and LIMIT. Several bounds on one column, and a LIKE prefix
-- beside a bound. bytea primary keys and indexes: point gets, ranges,
-- order, and a join probing by key. Hash joins between numeric and
-- int, float and numeric keys (exact ints above 2^53, 1.0 / 1.00, NaN,
-- ±Infinity, -0, NULL), also against an indexed int column. Two-table
-- joins written small table first, which bytdb builds on the left
-- (the right holds five times the rows, past 1024). Correlated
-- subqueries whose inner join's build is kept across outer rows.

-- @setup
create extension if not exists citext;
create table pp_c (id int primary key, i int, i2 smallint, b8 bigint, s text, v varchar(10),
  n numeric, n2 numeric(6,2), f float8, f4 real, bo boolean, by bytea, ci citext,
  m money, iv interval, bt bit(4), vb varbit(8), u uuid, d date, ts timestamp);
create index pp_c_i on pp_c (i);
create index pp_c_i2 on pp_c (i2);
create index pp_c_s on pp_c (s);
create index pp_c_n on pp_c (n);
create index pp_c_n2 on pp_c (n2);
create index pp_c_f on pp_c (f);
create index pp_c_f4 on pp_c (f4);
create index pp_c_by on pp_c (by);
create index pp_c_ci on pp_c (ci);
create index pp_c_m on pp_c (m);
create index pp_c_iv on pp_c (iv);
create index pp_c_bt on pp_c (bt);
create index pp_c_vb on pp_c (vb);
insert into pp_c values
  (1, 5, 5, 9007199254740993, 'abc', 'ab', 1.50, 1.56, 0.1, 0.1, true, '\x01', 'ABC', 1.25, '1 day',
   B'1010', B'101', '00000000-0000-4000-8000-000000000001', '2024-01-31', '2024-01-31 10:00'),
  (2, -3, -3, 9007199254740992, 'ab', 'abc', 1.5, 1.55, 'NaN', 'NaN', false, '\x0102', 'abc', 2,
   '24 hours', B'0110', B'1', '00000000-0000-4000-8000-000000000002', '2024-02-29', '2024-02-29 00:00'),
  (3, 7, 7, -1, '', '', 'NaN', -1.00, 'Infinity', 1.5, true, '', 'Abd', -1.25, '1 mon',
   B'1111', B'', null, '2024-03-01', '2024-03-01 23:59:59.999999'),
  (4, null, null, null, null, null, null, null, null, null, null, null, null, null, null,
   null, null, null, null, null),
  (5, 9, 9, 0, 'b', 'b', 1e20, 9999.99, '-Infinity', 3.4e38, false, 'abc', 'B', 0, '30 days',
   B'0000', B'11111111', '00000000-0000-4000-8000-000000000005', '1999-12-31', '2000-01-01');
create table pp_n (id int primary key, a int, c int, s text, b bytea);
create index pp_n_ac on pp_n (a, c);
create index pp_n_s on pp_n (s);
create index pp_n_b on pp_n (b);
create table pp_d (id int primary key, a int, c int, b bytea);
create index pp_d_ac on pp_d (a desc, c);
create index pp_d_b on pp_d (b desc);
create table pp_u (id int primary key, c int);
create unique index pp_u_c on pp_u (c);
insert into pp_n select g, case when g % 4 = 0 then null else g % 9 - 2 end,
  case when g % 3 = 0 then null else g % 5 end,
  case when g % 5 = 0 then null else chr(97 + g % 4) || (g % 3)::text end,
  case when g % 6 = 0 then null
    else ('\x0' || (g % 7)::text || case g % 3 when 0 then '00' when 1 then '7f' else 'fe' end)::bytea end
  from generate_series(1, 200) g;
insert into pp_d select id, a, c, b from pp_n;
insert into pp_u select g, case when g % 3 = 0 then null else g * 3 end from generate_series(1, 60) g;
create table pp_bk (k bytea primary key, v int);
insert into pp_bk select ('\x' || lpad((g * 37 % 4096)::text, 4, '0'))::bytea, g from generate_series(1, 300) g
  on conflict do nothing;
insert into pp_bk values ('\x01', -1), ('', -2), ('\x0100', -3), ('\xff', -4);
create table pp_probe (id int primary key, k bytea);
insert into pp_probe select g, ('\x' || lpad((g * 41 % 4096)::text, 4, '0'))::bytea from generate_series(1, 100) g;
insert into pp_probe values (101, '\x01'), (102, null), (103, '\x0100');
create table pp_x (id int primary key, n numeric, i bigint, f float8);
create table pp_y (id int primary key, n numeric, i bigint, f float8);
create index pp_y_i on pp_y (i);
insert into pp_x values (1, null, null, null), (2, 0, 0, 0), (3, -0.0, 1, '-0'), (4, 1, 2, 1),
  (5, 1.0, 9007199254740993, 2.5), (6, 1.00, 9007199254740992, 'NaN'), (7, 2.5, -7, 'Infinity'),
  (8, 'NaN', 12345678901234567, 0.1), (9, 'Infinity', 1, 9007199254740992), (10, '-Infinity', 0, -7),
  (11, 9007199254740993, null, 1), (12, 9007199254740992, 2, '-Infinity'), (13, 0.1, 1, 0.1),
  (14, -7, -7, 'NaN'), (15, 12345678901234567.0, 12345678901234567, null);
insert into pp_y select id + 100, n, i, f from pp_x;
insert into pp_y values (201, 2.50, 3, 2.5), (202, 1, 1, 1), (203, 'NaN', 9007199254740993, 'NaN');
create table pp_sm (id int primary key, k int, t text, g int);
create table pp_bg (w float8, t text, id int primary key, k int);
insert into pp_sm select g, case when g % 37 = 0 then null else g % 450 end, 'k' || (g % 450), g % 7
  from generate_series(1, 600) g;
insert into pp_bg select g % 11 + 0.5, 'k' || (g % 900), g, case when g % 53 = 0 then null else g % 900 end
  from generate_series(1, 3000) g;
create table pp_o (id int primary key, k int);
insert into pp_o select id, k from pp_sm where id <= 120;

-- @queries
-- Typed literals: each type, operators, both ways round.
select id from pp_c where id = 5::int4;
select id from pp_c where id = '3'::int8;
select id from pp_c where i = 5::int2;
select id from pp_c where i > '-3'::int8;
select id from pp_c where 7::int4 <= i;
select id from pp_c where i2 = 9::bigint;
select id from pp_c where b8 = 9007199254740993::int8;
select id from pp_c where s = 'ab'::text;
select id from pp_c where s >= 'ab'::text;
select id from pp_c where ''::text = s;
select id from pp_c where s < 'b'::varchar;
select id from pp_c where v = 'abc'::varchar(10);
select id from pp_c where n = 1.5::numeric;
select id from pp_c where n = 'NaN'::numeric;
select id from pp_c where n > 1.5::numeric(4,1);
select id from pp_c where n2 = 1.555::numeric(4,2);
select id from pp_c where n2 < 1.56::numeric;
select id from pp_c where f = 0.1::float8;
select id from pp_c where f = 'NaN'::float8;
select id from pp_c where f > 'Infinity'::float8;
select id from pp_c where f < 0.1::double precision;
select id from pp_c where f4 = 0.1::real;
select id from pp_c where f4 = 0.1::float4;
select id from pp_c where f4 >= 1.5::float4;
select id from pp_c where bo = 't'::boolean;
select id from pp_c where by = '\x01'::bytea;
select id from pp_c where by > '\x01'::bytea;
select id from pp_c where by <= ''::bytea;
select id from pp_c where ci = 'abc'::citext;
select id from pp_c where ci > 'ABC'::citext;
select id from pp_c where m = '$1.25'::money;
select id from pp_c where m < 1.25::money;
select id from pp_c where iv = '1 day'::interval;
select id from pp_c where iv = '720 hours'::interval;
select id from pp_c where iv > '24 hours'::interval;
select id from pp_c where bt = '1010'::bit(4);
select id from pp_c where bt > B'0110'::bit(4);
select id from pp_c where vb = '101'::varbit;
select id from pp_c where vb < B'1'::varbit(8);
select id from pp_c where u = '00000000-0000-4000-8000-000000000002'::uuid;
select id from pp_c where d = '2024-02-29'::date;
select id from pp_c where ts >= '2024-02-29'::timestamp;

-- IS NULL on index columns, alone, before an equality, ordered, limited.
select id from pp_n where a is null;
select id from pp_n where a is null and c = 2;
select id from pp_n where a is null and c is null;
select id from pp_n where a = 3 and c is null;
select id from pp_n where s is null;
select id from pp_n where b is null;
select id from pp_d where a is null;
select id from pp_d where a is null and c = 4;
select id from pp_d where b is null and id > 100;
select id from pp_u where c is null;
-- @ordered
select id, c from pp_n where a is null order by c, id;
-- @ordered
select id, c from pp_n where a is null order by c desc nulls last, id limit 7;
-- @ordered
select id, a from pp_d where a is null or a > 5 order by a desc, id;
select id from pp_n where id is null;

-- Several bounds on one column; a LIKE prefix beside a bound.
select id from pp_n where a > 1 and a > 4;
select id from pp_n where a >= 4 and a > 4;
select id from pp_n where a < 6 and a <= 3 and a < 3;
select id from pp_n where a between 1 and 5 and a between 3 and 9;
select id from pp_n where a > 2 and a >= 2 and c < 4 and c < 2;
select id from pp_d where a > 1 and a > 4 and a <= 6;
select id from pp_n where s like 'b%' and s >= 'b1';
select id from pp_n where s like 'a%' and s < 'a1';
select id from pp_n where s >= 'c' and s like 'b%';
-- @ordered
select id, a from pp_n where a > 0 and a > 3 order by a, c, id;
-- @ordered
select id, a from pp_d where a < 4 and a < 2 order by a desc, c, id limit 9;

-- bytea keys and indexes.
select v from pp_bk where k = '\x0100';
select v from pp_bk where k = '';
select v from pp_bk where k = '\x01';
select count(*) from pp_bk where k >= '\x02' and k < '\x05';
-- @ordered
select k, v from pp_bk where k > '\x0e' order by k;
-- @ordered
select k, v from pp_bk where k < '\x0102' order by k desc limit 6;
select id from pp_n where b = '\x057f';
select id from pp_n where b > '\x05' and b < '\x06';
select id from pp_d where b >= '\x03fe';
select p.id, b.v from pp_probe p join pp_bk b on b.k = p.k;
select p.id, b.v from pp_probe p left join pp_bk b on b.k = p.k;

-- Hash joins on numeric keys, and numeric against an indexed int.
select x.id, y.id from pp_x x join pp_y y on x.n = y.n;
select x.id, y.id from pp_x x join pp_y y on x.n = y.i;
select x.id, y.id from pp_x x join pp_y y on x.i = y.n;
select x.id, y.id from pp_x x join pp_y y on x.f = y.n;
select x.id, y.id from pp_x x join pp_y y on x.n = y.f;
select x.id, y.id from pp_x x join pp_y y on x.i = y.f;
select x.id, y.id from pp_x x left join pp_y y on x.n = y.i;
select x.id, y.id from pp_x x, pp_y y where x.n = y.n and x.f = y.f;
select x.id, y.id from pp_x x join pp_y y on x.n = y.n and x.i = y.i;

-- Joins written small table first (built on the left in bytdb).
select s.id, b.id, s.t, b.w from pp_sm s join pp_bg b on s.k = b.k;
select s.id, b.id from pp_sm s join pp_bg b on s.t = b.t;
select s.id, b.id from pp_sm s join pp_bg b on s.k = b.k and s.g < b.w;
select s.id, b.id from pp_sm s join pp_bg b on s.k = b.k and (s.id + b.id) % 3 = 0;
select s.id, b.id from pp_sm s join pp_bg b on s.k = b.k where s.g = 2;
select s.id, b.id from pp_sm s, pp_bg b where s.k = b.k and b.w + s.g > 9;
select count(*), sum(b.w), min(s.t), max(b.id) from pp_sm s join pp_bg b on s.k = b.k;
select s.g, count(*), sum(b.w) from pp_sm s join pp_bg b on s.k = b.k group by s.g;
select s.g, string_agg(b.t, ',' order by b.id) from pp_sm s join pp_bg b on s.k = b.k where s.id < 40 group by s.g;
select s.id, b.id, rank() over (partition by s.g order by b.id) from pp_sm s join pp_bg b on s.k = b.k where s.id < 100;
-- @ordered
select s.id, b.id from pp_sm s join pp_bg b on s.k = b.k order by b.id desc, s.id limit 25;

-- Correlated subqueries over a hash join whose build is kept.
select o.id, (select count(*) from pp_sm s join pp_bg b on b.k = s.k where s.id = o.id) from pp_o o;
select o.id, (select sum(b.w) from pp_sm s join pp_bg b on b.t = s.t where s.k = o.k) from pp_o o;
select o.id from pp_o o where exists (select 1 from pp_sm s join pp_bg b on b.k = s.k where s.id = o.id and b.w > 5);
select o.id from pp_o o where o.k in (select b.k from pp_sm s join pp_bg b on b.k = s.k where s.g = o.id % 7);
select o.id from pp_o o where o.k not in (select b.k from pp_sm s join pp_bg b on b.t = s.t where s.g = o.id % 7 and b.k is not null);
select o.id, (select count(b.id) from pp_sm s left join pp_bg b on b.k = s.k where s.id = o.id) from pp_o o;
select o.id, (select count(*) from pp_sm s join pp_bg b on b.t = s.t where b.k = o.k) from pp_o o;
select o.id, (select count(*) from pp_sm s join pp_bg b on b.k = s.k and b.id > o.id * 20 where s.g = 1) from pp_o o;

-- Expression and built-in function fast paths (NP-45): each keeps the
-- answer and finds it faster, so each is compared with Postgres on
-- inputs that reach the fast path's edges.
--
-- Column references through joins, USING, correlated subqueries and
-- grouped queries (the per-scope column memo). LIKE, ILIKE and NOT LIKE
-- shapes the segment matcher answers without a regex (exact, prefix,
-- suffix, contains, several segments, escaped % and _, empty) and the
-- one it hands back (_), on text, citext, NULL, and patterns read from
-- rows. citext replace and split_part with regex metacharacters in the
-- needle. regexp functions with an occurrence N (the limited match
-- loop) and a start offset (the lazily compiled shifted form), on
-- multibyte text. AT TIME ZONE through to_char, named zones across DST
-- changes and POSIX offsets, on every row (the zone cache). jsonb
-- accessors alone and chained, on escaped and empty keys and negative
-- indexes; jsonb_typeof; the existence and containment operators on
-- objects, arrays and scalars. length, translate, to_char templates,
-- and string literals with doubled quotes (the lexer).

-- @setup
create extension if not exists citext;
create table xf (id int primary key, a int, s text, ci citext, ts timestamptz, doc jsonb);
insert into xf values
  (1, 3, 'note number 12', 'Note Number 12', '2024-01-15 12:34:56+00',
   '{"a":{"b":[1,{"c":"deep"}],"k":"v"},"n":1,"tags":["a","b"]}'),
  (2, 7, 'Note 2', 'NOTE 2', '2024-07-01 00:00:00+00',
   '{"a":[1,2,3],"q\"t":"x\ny","n":2.5,"tags":[]}'),
  (3, 0, '50% off_now', '50% OFF_now', '1999-12-31 23:59:59.5+00',
   '[1,"two",{"three":3},null,true]'),
  (4, null, null, null, null, null),
  (5, -2, '', '', '2024-03-10 07:30:00+00', '"just a string"'),
  (6, 12, 'héllo wörld', 'HÉLLO', '2024-11-03 05:59:59+00', '{"":0,"a":null,"é":"ü","n":7}');
create table xg (id int primary key, xid int, b int, s text);
insert into xg select g, g % 7, g % 5, 'g' || (g % 3) from generate_series(1, 40) g;

-- @queries
-- Column references: joins, USING, correlated and grouped.
select xf.id, xf.a + xg.b, xg.s from xf join xg on xg.xid = xf.id where xf.a + xg.b > 3;
select id, (select count(*) from xg where xg.xid = xf.id and xg.b > xf.a) from xf;
select a, (select count(*) from xg where xg.b > xf.a) from xf group by a;
select xid, sum(b), (select min(id) from xf where xf.a > xg.xid) from xg group by xid;
select id, s from xf join (select id, b from xg) g using (id);
select x.id, coalesce(g.b, -1) * x.a from xf x left join xg g on g.xid = x.id and g.b > 2;

-- LIKE shapes: segments, escapes, underscore, case, NULL, citext.
select id from xf where s like 'note%';
select id from xf where s like '%12';
select id from xf where s like '%number%';
select id from xf where s like '%o%e%r%';
select id from xf where s like '%';
select id from xf where s like '';
select id from xf where s like '50\%%';
select id from xf where s like '%\_now';
select id from xf where s like '%_now';
select id from xf where s like 'N_te%';
select id from xf where s not like '%o%';
select id from xf where s like '%ö%';
select id from xf where s ilike 'NOTE%';
select id from xf where s ilike '%NUMBER 1_';
select id from xf where ci like 'note%';
select id from xf where ci like '%off\_%';
select id, s like s, s ilike upper(s), s like s || '%' from xf;
select a.id, b.id from xf a join xf b on a.s like '%' || b.s || '%';
select a.id, b.id from xf a join xf b on a.s ilike b.s || '%';
-- @error 22025
select 'abc' like 'a\';
-- ESCAPE with any one character, or none, rewrites the pattern through
-- like_escape as Postgres's grammar does (N-136).
select 'a%c' like 'a#%c' escape '#', 'abc' like 'a#%c' escape '#', 'a\c' like 'a\c' escape '',
  'a#c' like 'a##c' escape '#', 'a\c' like 'a#\c' escape '#', 'AB_' ilike 'ab!_' escape '!',
  'ab' not like 'a!b' escape '!', like_escape('a#%b\c', '#'), like_escape('a\b', ''), 'é_x' like 'éé_x' escape 'é';
select id, s like '%!%%' escape '!', s like 'note%' escape '' from xf order by id;
-- @error 22025
select 'abc' like 'a#' escape '#';
-- @error 22025
select 'a' like 'a' escape 'ab';
-- A column ambiguous inside a call is reported as itself.
-- @error 42702
select split_part('a.b', c.n, n) from (values ('.')) c(n), generate_series(1, 2) n;

-- citext replace and split_part: the needle is quoted, matched without case.
select id, replace(ci, '.', '*'), replace(ci, 'n', '[N]'), replace(ci, '%', '\&\&'), split_part(ci, ' ', 2) from xf;

-- regexp functions with N and a start offset.
select id, regexp_substr(s, '[a-z]+', 1, 2), regexp_instr(s, '[a-z]+', 1, 3), regexp_count(s, 'o'),
  regexp_replace(s, 'o', '0', 1, 2), regexp_replace(s, '[aeiou]', '*', 3, 0) from xf;
select regexp_substr('a1b22c333', '[0-9]+', 1, 2), regexp_instr('a1b22c333', '[0-9]+', 1, 4),
  regexp_substr('a1b22c333', '[0-9]+', 4, 1), regexp_count('a1b22c333', '[0-9]', 5);
select regexp_instr('abcabc', 'b', 1, 2, 1), regexp_substr('ABCabc', 'b', 1, 2, 'i'),
  regexp_replace('ABCabc', 'b', 'X', 1, 2, 'i');
-- Character classes on non-ASCII text, by the locale as Postgres reads
-- them (N-134): \w, \s and the POSIX classes, [:upper:]/[:lower:] as
-- [:alpha:] under case-insensitivity, and the \m \M \y \Y \Z escapes.
select regexp_match('héllo wörld', '(\w+) (\w+)'), 'ωΩ' ~ '[[:upper:]]', 'ǅ' ~ '[[:lower:]]',
  '٣' ~ '[[:alpha:]]', '٣' ~ '\d', '²' ~ '[[:punct:]]', 'Ⅷ' ~ '[[:upper:]]', 'ª' ~ '[[:lower:]]',
  regexp_replace('a b' || chr(12288) || 'c' || chr(160) || 'd', '\s', '_', 'g'), '中' ~* '[[:upper:]]';
select regexp_replace('foo bar baz', '\mba', 'X', 'g'), regexp_replace('foo bar baz', 'o\M', '0', 'g'),
  regexp_replace('one two', '\y', '|', 'g'), regexp_replace('one two', '\Y', '.', 'g'), 'abc' ~ 'c\Z',
  regexp_replace('ÀÉ ü', '[[:lower:]]', '_', 'gi'), regexp_replace('x-y_z é', '[\w-]+', '#', 'g');

-- AT TIME ZONE on every row: named zones (across DST changes) and POSIX offsets.
-- @ordered
select id, to_char(ts at time zone 'UTC', 'YYYY-MM-DD HH24:MI:SS'),
  to_char(ts at time zone 'America/New_York', 'YYYY-MM-DD HH24:MI'),
  to_char(ts at time zone 'Asia/Kolkata', 'HH24:MI'), to_char(ts at time zone '+05:30', 'HH24:MI'),
  to_char(ts at time zone '-08', 'HH24:MI'), to_char(timezone('Europe/Berlin', ts), 'YYYY-MM-DD HH24:MI')
  from xf order by id;
-- @error 22023
select now() at time zone 'Nowhere/Land';
-- Postgres's zone abbreviations before tzdata: CET is a fixed +01 even in
-- July, MSK a dynamic one read in Moscow's history (+04 in 2012), and
-- POSIX strings, whose offsets count west (N-135).
-- @ordered
select id, to_char(ts at time zone 'CET', 'YYYY-MM-DD HH24:MI'), to_char(ts at time zone 'pst', 'HH24:MI'),
  to_char(ts at time zone 'MSK', 'HH24:MI'), to_char(ts at time zone 'UTC+3', 'HH24:MI'),
  to_char(ts at time zone '<+0330>-03:30', 'HH24:MI'), to_char(ts at time zone 'EST5EDT,M3.2.0,M11.1.0', 'MM-DD HH24:MI'),
  to_char(ts at time zone 'NZST-12NZDT,M9.5.0,M4.1.0/3', 'MM-DD HH24:MI'), to_char(ts at time zone 'XYZ+3junk', 'HH24:MI')
  from xf order by id;
select to_char(timestamptz '2012-07-01 12:00+00' at time zone 'MSK', 'HH24:MI'),
  to_char(timestamptz '1990-07-01 12:00+00' at time zone 'msk', 'HH24:MI'),
  to_char(timestamptz '2024-07-01 12:00+00' at time zone 'IRKT', 'HH24:MI'),
  to_char(timestamptz '2024-01-15 12:00+00' at time zone 'LHDT', 'HH24:MI'),
  to_char(timestamptz '2024-07-01 12:00+00' at time zone '5', 'HH24:MI'),
  to_char(timestamptz '2024-07-01 12:00+00' at time zone 'XYZ+167', 'MM-DD HH24:MI');
-- @error 22023
select now() at time zone '+0530';
-- @error 22023
select now() at time zone 'XYZ';
-- Timestamp text ending in a zone: an abbreviation, and a wall time a DST
-- change repeated (the later reading, standard time) or skipped (the
-- offset from before the change).
select '2024-01-02 03:04 PST'::timestamptz, '2024-07-02 03:04 cet'::timestamptz, '2012-07-01 12:00 MSK'::timestamptz,
  '2024-11-03 01:30 America/New_York'::timestamptz, '2024-03-10 02:30 America/New_York'::timestamptz,
  '2024-10-27 02:30 Europe/Berlin'::timestamptz, '2024-03-31 02:30 Europe/Berlin'::timestamptz,
  '2024-04-07 02:30 Australia/Sydney'::timestamptz, '2014-10-26 01:30 Europe/Moscow'::timestamptz,
  '2050-03-13 02:30 America/New_York'::timestamptz, '2024-11-03 01:30:00 EDT'::timestamptz;
-- tzdata names match in any case (N-151), on Linux too.
select to_char('2024-07-01 12:00+00'::timestamptz at time zone 'america/new_york', 'YYYY-MM-DD HH24:MI'),
  to_char('2024-07-01 12:00+00'::timestamptz at time zone 'EUROPE/BERLIN', 'YYYY-MM-DD HH24:MI'),
  '2024-07-01 12:00 asia/TOKYO'::timestamptz;

-- jsonb accessors, alone and chained.
-- @ordered
select id, doc->'a', doc->>'a', doc->'a'->'b', doc->'a'->'b'->1->>'c', doc#>'{a,b,1}', doc#>>'{a,k}',
  doc->'a' ->> -1 from xf order by id;
-- @ordered
select id, doc->0, doc->-1, doc->>1, doc->2->>'three', doc->'q"t', doc->>'q"t', doc->>'é', doc->'' from xf
  where id <> 5 order by id;
-- An integer subscript of a scalar: Postgres stores a scalar as a one-element
-- array, so 0 and -1 return the scalar itself ('"s"'::jsonb -> 0 is "s").
select doc->0, doc->-1, doc->>0, doc->>-1, doc->1 from xf where id = 5;
select '"s"'::jsonb -> 0, 'null'::jsonb -> 0, ('null'::jsonb ->> 0) is null, '{"a":"s"}'::jsonb -> 'a' -> 0,
  '5'::jsonb -> -2, '{"a":1}'::jsonb -> 0, '"s"'::jsonb #> '{0}', jsonb_array_element('[1,2]', 1),
  jsonb_array_element_text('["x",2]', 0), jsonb_array_element('"s"', -1), jsonb_array_element_text('{}', 0);
-- @ordered
select id, jsonb_typeof(doc), jsonb_typeof(doc->'a'), jsonb_typeof(doc->'n'), jsonb_array_length(doc->'tags')
  from xf where id <> 3 and id <> 5 order by id;

-- jsonb existence and containment.
select id from xf where doc @> '{"a":{"k":"v"}}';
select id from xf where doc @> '{"tags":["b"]}';
select id from xf where doc @> '{"tags":[]}';
select id from xf where doc @> '[{"three":3}]';
select id from xf where doc @> '[1, null]';
select id from xf where doc @> '{"n":2.50}';
select id from xf where doc @> '1';
select id from xf where doc @> '"just a string"';
select id from xf where doc ? 'a';
select id from xf where doc ? 'two';
select id from xf where doc ? 'just a string';
select id from xf where doc ?| '{n,missing}';
select id from xf where doc ?& '{a,n}';
select id from xf where doc <@ '{"a":[1,2,3],"q\"t":"x\ny","n":2.5,"tags":[],"z":1}';

-- length, translate, to_char templates, quoted literals.
select id, length(s), char_length(ci), octet_length(s), translate(s, 'oe', '0'), translate(s, 'öé', 'oe') from xf;
-- @ordered
select id, to_char(ts at time zone 'UTC', 'Day, DD Month YYYY'), to_char(ts at time zone 'UTC', 'DY dy Dy MON mon Q DDD D'),
  to_char(ts at time zone 'UTC', 'HH12:MI:SS.MS am "at" YY'), to_char(ts at time zone 'UTC', 'US') from xf order by id;
-- Postgres's whole template table (N-133): lowercase patterns, FM, TM and
-- TH/th modifiers, ISO weeks and years, Y,YYY, CC, J, RM, SSSS, FF1..FF6,
-- a.m./A.D. forms, zone fields, quoting and escapes. The values are
-- timestamptz, shown in UTC.
-- @ordered
select id, to_char(ts, 'yyyy-mm-dd hh24:mi:ss'), to_char(ts, 'FMDay, FMDDth "of" FMMonth YYYY'),
  to_char(ts, 'IYYY-IW-ID IDDD WW W J CC Y,YYY YYY Y'), to_char(ts, 'RM rm FMRM SSSS SSSSS FF1 FF3 FF6'),
  to_char(ts, 'A.M. p.m. AD b.c. TZ tz OF TZH:TZM'), to_char(ts, 'TMMonth TMDy DDTH ddth MMSP'),
  to_char(ts, '"quo\"ted" \"YYYY FMx Dd YYYYY') from xf order by id;
select to_char(ts, f) from (values (timestamptz '2021-01-03 00:00:00+00'), (timestamptz '2020-12-31 23:59:59.999999+00'),
  (timestamptz '0001-03-01 12:00:00+00' - interval '50 years')) v(ts),
  (values ('IYYY IW IDDD Iy i'), ('CC cc FMCC CCth'), ('YYYY FMYYYY y,yyy AD bc'), ('Month|FMMonth|month|MON')) f(f);
select to_char(i, f) from (values (interval '-1 year -2 mons 3 days 04:05:06.789'), (interval '14 mons 40 days 100:00:00.5'),
  (interval '-13 hours')) v(i),
  (values ('FMDD FMHH24 FMMI DDth'), ('J W WW IW IDDD IYYY'), ('CC Y,YYY YYY YY Y'), ('RM rm SSSS FF2 FF4'), ('HH a.m. PM Q')) f(f);
-- @error
select to_char(interval '1 day', 'AD');
-- @error
select to_char(interval '1 day', 'TZ');
select 'it''s', 'plain', '''', '', 'a''''b';

-- encode / decode (hex, base64 wrapped at 76, escape) and to_hex at the
-- argument's width (N-126).
select to_hex(-1), to_hex(-1::bigint), to_hex(2147483648), to_hex(255), to_hex(-5::int4), to_hex(0),
  encode('\x00ff41'::bytea, 'hex'), encode('\x68656c6c6f015c80ff00'::bytea, 'escape'),
  decode('00FF41', 'hex'), decode('aGVs bG8=', 'base64'), decode('aGVsbA==aGVs', 'base64'),
  decode('a\\b\001c\377', 'escape'), decode(E'00 ff\n41', 'hex'), encode('\x00'::bytea, 'BASE64'),
  encode(repeat('a', 58)::bytea, 'base64'), encode(repeat('a', 57)::bytea, 'base64'), encode('abc', 'hex');
-- @ordered
select id, to_hex(a), encode(s::bytea, 'base64'), decode(encode(s::bytea, 'hex'), 'hex') from xf order by id;
-- @error 22023
select encode('\x00'::bytea, 'foo');
-- @error 22023
select decode('0', 'hex');
-- @error 22023
select decode('aG!s', 'base64');
-- @error 22023
select decode('a', 'base64');
-- @error 22P02
select decode('a\', 'escape');

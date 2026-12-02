-- format(), quote_literal and quote_nullable (N-091), which psql 17's
-- \dX and \dA* listings call, and the catalog encoding functions
-- \dO calls. format follows Postgres's text_format: %s %I %L and %%,
-- n$ positions, the - flag, literal and * widths; every argument
-- renders through its type's output function, as concat does. The
-- Postgres documentation's examples come first. Money in concat
-- rendered its cent count (150 for $1.50) until the same change.

-- @setup
set timezone = 'UTC';
create extension if not exists citext;
create table fmt (id int primary key, s text, n int, b boolean, ts timestamptz, m money, f float8, x numeric, ci citext, tags text[]);
insert into fmt values (1, 'O''Reilly', 42, true, '2024-01-02 03:04:05+00', '1.5', 2.5, 1.50, 'Mixed', '{a,b}'), (2, null, null, null, null, null, null, null, null, null);

-- @queries
-- The documentation's examples.
select format('Hello %s', 'World'), format('Testing %s, %s, %s, %%', 'one', 'two', 'three');
select format('INSERT INTO %I VALUES(%L)', 'Foo bar', E'O\'Reilly'), format('INSERT INTO %I VALUES(%L)', 'locations', E'C:\\Program Files');
select format('|%10s|', 'foo'), format('|%-10s|', 'foo'), format('|%*s|', 10, 'foo'), format('|%*s|', -10, 'foo'), format('|%-*s|', 10, 'foo'), format('|%-*s|', -10, 'foo');
select format('%1$s %2$s %1$s', 'Hello', 'World'), format('|%*2$s|', 'foo', 10, 'bar'), format('|%1$*2$s|', 'foo', 10, 'bar'), format('Testing %3$s, %2$s, %s', 'one', 'two', 'three');
-- NULLs: a NULL format string is NULL; %s renders '', %L the word NULL;
-- a NULL width is 0. A format string with no specifiers takes no
-- arguments, and extra arguments are ignored.
select format(null), format(null, 'a'), format('%s|%L|', null, null), format('x'), format('x', 1, 2), format('%*s|', null, 'x');
-- %I quotes only what needs it.
select format('%I', 'simple'), format('%I', 'Mixed'), format('%I', 'select'), format('%I.%I', 'public', 'my table'), format('%I', 'a"b');
-- Typed arguments render as their output functions print them.
select id, format('%s/%s/%s/%s/%s/%s/%s/%s/%s', s, n, b, ts, m, f, x, ci, tags) from fmt;
select id, format('%L/%L/%L/%L', s, n, b, ts) from fmt;
-- Width counts characters, a width argument may be text, and a
-- position followed by a width argument.
select format('%5s|', 'äöü'), format('%*s|', '3', 'x'), format('%2$-*1$s|', 4, 'ab'), format('%3$s %1$s %s', 'a', 'b', 'c');
select format('%-3s|%-s|%s', 'abcdef', 'x', 'y');
select pg_catalog.format('%s FROM %s', 'a, b', 't');
-- Malformed specifiers and missing arguments.
-- @error 22023
select format('%');
-- @error 22023
select format('abc%1$');
-- @error 22023
select format('%s %s', 'a');
-- @error 22023
select format('%2$s', 'a');
-- @error 22023
select format('%0$s', 'a');
-- @error 22023
select format('%x', 'a');
-- @error 22023
select format('%*1s', 1, 'a');
-- @error 22023
select format('%*s', 1);
-- @error 22004
select format('%I', null);
-- @error 22003
select format('%9999999999s', 'a');
-- @error 22P02
select format('%*s', 'x', 'a');

-- quote_literal doubles quotes and backslashes (E'' when there is a
-- backslash); quote_nullable spells NULL.
select quote_literal('abc'), quote_literal('O''Reilly'), quote_literal(E'a\\b'), quote_literal(42), quote_literal(null);
select quote_nullable('x'), quote_nullable(null), quote_nullable(1.5);
select id, quote_literal(b), quote_literal(m), quote_nullable(s) from fmt;

-- Money renders as money in concat and concat_ws, as in format.
select id, concat(m, '|', n), concat_ws(',', m, f) from fmt;

-- Encodings: Postgres's numbering and name cleaning.
select getdatabaseencoding(), pg_char_to_encoding(getdatabaseencoding());
select pg_char_to_encoding('UTF8'), pg_char_to_encoding('utf-8'), pg_char_to_encoding('Unicode'), pg_char_to_encoding('latin1'), pg_char_to_encoding('ISO-8859-1'), pg_char_to_encoding('nope'), pg_char_to_encoding('');
select pg_char_to_encoding('SQL_ASCII'), pg_char_to_encoding('win1251'), pg_char_to_encoding('windows-1252'), pg_char_to_encoding('koi8'), pg_char_to_encoding('mskanji'), pg_char_to_encoding('iso_8859_15'), pg_char_to_encoding('shift_jis_2004'), pg_char_to_encoding('cp936');
select i, pg_encoding_to_char(i), pg_char_to_encoding(pg_encoding_to_char(i)) from generate_series(-1, 43) i;

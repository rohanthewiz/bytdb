-- The regexp_* functions (N-074): regexp_like, regexp_match,
-- regexp_replace (both forms), regexp_split_to_array, regexp_count,
-- regexp_instr, regexp_substr; their flags, positions, empty-match
-- iteration and errors; the citext versions; and the ~ operator's
-- default flags (. matches a newline).

-- @setup
create extension if not exists citext;
create table rx (id int primary key, s text, c citext);
insert into rx values (1, 'Hello World', 'Hello World'), (2, 'foobarbequebaz', 'FooBarBaz'), (3, '', 'x'), (4, null, null), (5, E'line1\nline2', 'éxÉ');

-- @queries
select regexp_match('foobarbequebaz', '(bar)(beque)'), regexp_match('foobarbequebaz', 'barbeque'), regexp_match('abc', 'x'), regexp_match('ab', '(a)(x)?(b)');
select regexp_match('ab', 'a|ab'), regexp_match('abc', '(?:a)(b)'), regexp_match('abc', ''), regexp_match('ABC', 'b', 'i');
select regexp_replace('foobarbaz', 'b..', 'X'), regexp_replace('foobarbaz', 'b..', 'X', 'g'), regexp_replace('foobarbaz', 'b(..)', 'X\1Y', 'g');
select regexp_replace('foobarbaz', 'b(..)', '[\&] \\ \0 \9 \q', 'g');
select regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 1, 0, 'i'), regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 1, 3, 'i'), regexp_replace('A PostgreSQL function', 'a|e|i|o|u', 'X', 4);
select regexp_replace('abcabc', 'b', 'X', 3, 1), regexp_replace('abcabc', 'b', 'X', 3, 2), regexp_replace('abcabc', 'b', 'X', 10), regexp_replace('abc', 'b', 'x', 1, 1, 'g');
select regexp_replace('aaa', 'a*', 'X', 'g'), regexp_replace('xxyxx', 'x*', '-', 'g'), regexp_replace('baaac', 'a*', 'X', 'g'), regexp_replace('aaa', '^a', 'X', 'g');
select regexp_replace('a b c', ' # comment', 'X', 'x'), regexp_replace('abc', 'b', 'x', 'gx');
select regexp_split_to_array('hello world', '\s+'), regexp_split_to_array('hello world', '\s*'), regexp_split_to_array('', 'x'), regexp_split_to_array('abc', '');
select regexp_split_to_array(',a,,b,', ','), regexp_split_to_array('baaac', 'a*'), regexp_split_to_array('abc', 'x*'), regexp_split_to_array('aXbxc', 'x', 'i');
select regexp_like('Hello World', 'world'), regexp_like('Hello World', 'world', 'i'), regexp_like('ABC', 'abc', 'ic'), regexp_like('ABC', 'abc', 'ci');
select regexp_like(E'a\nb', 'a.b'), regexp_like(E'a\nb', 'a.b', 'n'), regexp_like(E'a\nb', '^b', 'n'), regexp_like(E'a\nb', '^b'), regexp_like(E'a\nb', '^b', 'w'), regexp_like(E'a\nb', 'a.b', 'p'), regexp_like(E'a\nb', 'a.b', 'm');
select regexp_like('a.c', 'a.c', 'q'), regexp_like('abc', 'a.c', 'q'), regexp_like('ab', 'a[ ]b', 'x'), regexp_like('a b', 'a\ b', 'x'), regexp_like('a b', 'a[ ]b', 'x'), regexp_like('ab', 'a b', 'x');
select regexp_count('ABCABCAXYaxy', 'A.'), regexp_count('ABCABCAXYaxy', 'A.', 1, 'i'), regexp_count('ABCABCAXYaxy', 'A.', 4), regexp_count('aaa', '^a', 2);
select regexp_count('aaa', 'a*'), regexp_count('', 'x*'), regexp_count('abc', ''), regexp_count('xxyxx', 'x*'), regexp_count('baaac', 'a*'), regexp_count('abc', 'b', 4), regexp_count('abc', '', 4), regexp_count('abc', 'b', 9);
select regexp_instr('number of your street, town zip, FR', '[^,]+', 1, 2), regexp_instr('ABCDEFGHI', '(c..)(...)', 1, 1, 0, 'i', 2), regexp_instr('ABCDEF', 'C', 1, 1, 1);
select regexp_instr('abc', 'x'), regexp_instr('abc', ''), regexp_instr('aaa', 'a*', 1, 2), regexp_instr('abc', '(b)(x)?', 1, 1, 0, '', 2), regexp_instr('abc', '(b)', 1, 1, 0, '', 3);
select regexp_substr('number of your street, town zip, FR', '[^,]+', 1, 2), regexp_substr('ABCDEFGHI', '(c..)(...)', 1, 1, 'i', 2), regexp_substr('ABC', 'x'), regexp_substr('abc', ''), regexp_substr('abc', '(b)', 1, 1, '', 5);
select regexp_replace('éxé', 'x', 'y', 2), regexp_instr('éxé', 'x'), regexp_substr('ééxx', 'x', 3), regexp_count('ééxx', 'x', 4), regexp_instr('ééxx', 'x', 1, 2, 1);
select regexp_match(null, 'a'), regexp_replace('a', 'a', null), regexp_like('a', null), regexp_count('a', 'a', null), regexp_split_to_array(null, ',');
-- @ordered
select id, regexp_replace(s, 'o', '0', 'g'), regexp_match(s, '(\w+) (\w+)'), regexp_count(s, 'l') from rx order by id;
-- The citext versions ignore case unless the flags say c.
-- @ordered
select id, regexp_match(c, 'b(a)'), regexp_replace(c, 'b', '_', 'g'), regexp_split_to_array(c, 'b'), regexp_match(c, 'B', 'c') from rx order by id;
select regexp_replace('ABab'::citext, 'a', 'x', 'g'), regexp_replace('ABab'::citext, 'a', 'x', 'gc'), regexp_like('ABC'::citext, 'b');
-- The ~ operators read . as matching a newline, Postgres's default.
select E'a\nb' ~ 'a.b', E'a\nb' ~* 'A.B', E'a\nb' !~ 'a.b';
-- Errors.
-- @error 22023
select regexp_match('aXbX', 'x', 'g');
-- @error 22023
select regexp_like('a', 'a', 'z');
-- @error 22023
select regexp_count('abc', 'b', 0);
-- @error 22023
select regexp_instr('abc', 'b', 1, 0);
-- @error 22023
select regexp_instr('abc', 'b', 1, 1, 2);
-- @error 22023
select regexp_instr('abc', 'b', 1, 1, 0, '', -1);
-- @error 22023
select regexp_split_to_array('abc', 'b', 'g');
-- @error 22023
select regexp_replace('abc', 'b', 'x', 0);
-- @error 22023
select regexp_replace('abc', 'b', 'x', 1, -1);
-- @error 22023
select regexp_count('abc', 'b', 1, 'g');
-- @error 2201B
select regexp_like('abc', '(a');
-- @error 2201B
select 'abc' ~ '(a';
-- @error 42883
select regexp_like(1, 'a');
-- @error 22P02
select regexp_count('a', 'a', 'x', 'y');

-- Lexer and parser divergences (plan D-22).

-- @setup
create table i (id int primary key, v int);
insert into i values (1, 10), (2, null);

-- @queries
select 0x1F;
select 0o17;
select 0b101;
select 1_000;
-- @error
select 1a;
select E'\x41';
select E'\101';
select E'é';
select E'\U000000e9';
select -1::int;
select - - 1;
select 1+-+1;
select -9223372036854775808;
select 2 || 3 + 4;
select 'a' || 3 + 4;
select 'x' || 1 || 2;
select id from i where v = null;
select 1 = any(null::int[]);
select 'a' || 1 || 'b';
select 3 - -2;
select -(2 + 3);
select 2 ^ 3;
select 2 ^ 3 ^ 2;
select 2 * 3 ^ 2;
select -2 ^ 2;
select 2.5 ^ 2;
select 2 ^ 0.5;
select 2::float8 ^ 0.5;
select 2 ^ -1;
-- @error
select 0 ^ -1;
-- @error
select (-8) ^ 0.5;
select 0x7FFF_FFFF_FFFF_FFFF;
select 1_000.000_5;
select 0x_ff;
-- @error
select 1__000;
-- @error
select 0x;
-- @error
select 1_;
select E'café';
-- @error
select E'\xff';
select -0x10;
select 10 - -0b11;
-- LIKE's operator spellings are one operator each (N-096).
select 'a' ~~ 'a', 'abc' !~~ 'a%', 'ABC' ~~* 'a%', 'ABC' !~~* 'a%', 'abc'~~'a_c';
select 'a' || 'b' ~~ 'ab', 'x' ~~ any (array['a%', 'x%']), 'x' !~~ all (array['a%', 'b%']);
select null ~~ 'a', 'a' ~~ null;
-- Unicode-escape literals (N-137): U&'...' strings and U&"..."
-- identifiers, \XXXX and \+XXXXXX escapes, surrogate pairs, a doubled
-- escape character, UESCAPE after whitespace or a comment, and string
-- continuation joined before the escapes are read.
select U&'d\0061t\+000061', u&'d!0061t' uescape '!', U&'d#0061t' /* c */ UESCAPE '#', U&'\\', U&'it''s';
select U&'\D83D\DE00', U&'\d83d\de00', U&'\+00D83D\+00DE00', length(U&'\00e9'), U&'\0041' || 'b';
select U&'a'
'\0062', u&'x' uescape '\', U&'\0041' uescape E'\\';
select 1 as U&"d\0061t";
select U&"d!0061t" UESCAPE '!' from (select 1 as dat) s;
-- @error 42601
select U&'\0000';
-- @error 42601
select U&'\XYZW';
-- @error 42601
select U&'a\';
-- @error 42601
select U&'\D83Dx';
-- @error 42601
select U&'\DE00';
-- @error 42601
select U&'\+110000';
-- @error 42601
select U&'x' UESCAPE 'ab';
-- @error 42601
select U&'x' UESCAPE '+';
-- @error 42601
select U&'x' UESCAPE;
-- @error 42601
select U&"";
-- @error 42703
select U&"\0041";
-- @error 42703
select U & 'x';
-- An empty select list (N-150): a zero-column query that yields its rows.
select from i;
select from i where v is null;
select;
select where false;
select from i order by v desc limit 2;
select from i union all select from i;
select exists (select from i where id = 1), exists (select from i where id = -1);
select count(*) from (select from i) s;
-- @error 42601
select distinct from i;
-- @error 42601
select id, from i;

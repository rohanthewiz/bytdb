-- Identifiers over 63 bytes are truncated (N-063), quoted or not, after
-- case folding, at a UTF-8 character boundary: a long name written
-- twice is the same name, its 63-byte form names the object too, and
-- the catalogs show the stored, truncated name. A string naming a
-- relation ('...'::regclass) is truncated the same way. (The NOTICE
-- itself, 42622, is checked by pgwire's TestTruncationNotice.)

-- @setup
create table tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx (id int primary key, COL_XXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX text);
insert into tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx values (1, 'a'), (2, 'b');
create table "QUOTED_ééééééééééééééééééééééééééééééééééééé" (id int primary key);
insert into "QUOTED_ééééééééééééééééééééééééééééééééééééé" values (7);

-- @queries
-- @ordered
select col_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx from tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx order by id;
-- @ordered
select col_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx from tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx order by id;
-- @ordered
select tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx.col_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx from tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx order by id;
select relname::text, octet_length(relname::text) from pg_class where relkind = 'r' and relname::text like 'tbl%';
select relname::text, octet_length(relname::text) from pg_class where relkind = 'r' and relname::text like 'QUOTED%';
select attname::text, octet_length(attname::text) from pg_attribute a join pg_class c on c.oid = a.attrelid where c.relname::text like 'tbl%' and a.attnum = 2;
select id from "QUOTED_éééééééééééééééééééééééééééééééééééééééééééééé";
select 'tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'::regclass::text;
select 1 as alias_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx;
-- @error 42P07
create table tbl_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx (id int primary key);

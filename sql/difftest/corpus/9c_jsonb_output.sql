-- jsonb output form (N-098): Postgres prints a jsonb with a space after
-- each ':' and ',', object keys by length then bytes, numbers as numeric
-- prints them (1e3 is 1000, -0.0 is 0.0) and strings escaped only where
-- JSON requires it. bytdb stores the compact canonical text and renders
-- this form wherever a jsonb becomes text: on the wire, through ::text,
-- ->> of a container, concat/format and assignment to a text column.
-- Multi-key documents were kept out of the corpus before this.

-- @setup
create table jo (id int primary key, doc jsonb, s text);
insert into jo (id, doc) values
  (1, '{"bb": 1, "a": [2, 1e3], "c": {"yy": true, "x": null}}'),
  (2, '{"k": -0.0, "é": "x\u2028y", "ab": "\t\u0001", "z": 1.50}'),
  (3, '[[], {}, -1.50e1, 2E-3, "q\"b\\", 12345678901234567890]'),
  (4, '"str"'),
  (5, 'null'),
  (6, '{"aa": {"aa": {"aa": 1, "b": 2}, "b": 3}, "b": {"aa": 4, "b": 5}}');

-- @queries
select id, doc from jo order by id;
select id, doc::text from jo order by id;
select id, doc::varchar, length(doc::text) from jo order by id;
select doc -> 'c', doc ->> 'c', doc #> '{c}', doc #>> '{a}', doc -> 'a' ->> 1 from jo where id = 1;
select doc -> 'aa', doc ->> 'aa', doc #>> '{aa,aa}' from jo where id = 6;
select doc ->> 2, doc -> 2, doc ->> 4 from jo where id = 3;
select concat('d=', doc), format('%s %L', doc, doc) from jo where id = 2;
select string_agg(doc::text, ' | ' order by id) from jo;
select id from jo where doc::text = '{"a": [2, 1000], "c": {"x": null, "yy": true}, "bb": 1}';
select id from jo where doc::text like '%"bb": 1}' order by id;
select '{"b": 1, "a": 2}'::jsonb, '{"b": 1, "a": 2}'::jsonb::text, '[1,2]'::jsonb || '[3]'::jsonb;
select '{"a": 1, "b": 2}'::jsonb - 'a', '{"a": 1}'::jsonb || '{"ccc": 3, "bb": 2}'::jsonb;
insert into jo (id, s) select id + 10, doc from jo where id <= 3;
update jo set s = doc where id = 6;
select id, s from jo where s is not null order by id;

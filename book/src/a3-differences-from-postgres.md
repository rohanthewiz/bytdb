<!-- seed -->
# Appendix C. Differences from Postgres

bytdb follows Postgres 17 closely, down to the wording of its errors. Where it does
not support something, it says so instead of guessing.

## Things that behave differently

- **Every table needs a primary key.** There are no tables without one.
- **`CREATE`, `ALTER` and `DROP` cannot run inside a transaction.** Each commits by
  itself. (Chapter 16)
- **One writer at a time**, unless you ask for concurrent writes. (Chapter 17)
- **Times are always in UTC.** `SET time zone` is accepted, but does not change what
  is printed. (Chapter 14)
- **`serial` numbers have no gaps by default**, since a number drawn by a transaction
  that fails is given back. After inserting an explicit id, the counter moves past it.
- **Index names belong to their table**, so two tables may each have an index called
  `by_date`.
- **`json` is another name for `jsonb`.**
- **There are no roles or permissions.** Whoever can connect can do everything.

## Things that are missing

| Missing | Instead |
|---|---|
| `RIGHT`, `FULL` and `NATURAL` joins | turn the tables round and use `LEFT JOIN` |
| Joins grouped in parentheses, `a LEFT JOIN (b JOIN c …)` | join a subquery: `LEFT JOIN (SELECT … FROM b JOIN c …) AS x` |
| `WITH RECURSIVE` | loop in your program |
| `INSERT`, `UPDATE` or `DELETE` inside `WITH` | separate statements in one transaction |
| `SELECT DISTINCT ON` | `row_number()` in a subquery (chapter 13) |
| `CREATE TABLE … AS SELECT` | `CREATE TABLE`, then `INSERT … SELECT` |
| `ON DELETE SET NULL`, `ON UPDATE CASCADE` | update the children yourself, in the same transaction |
| Defaults that are expressions | constants, `now()` and `current_date` work; compute others in Go |
| `GENERATED ALWAYS` columns | a view, or a value computed on writing |
| Triggers and stored procedures | Go code |
| Materialized views, writing through views | a table that you refresh |
| `time` columns | `text`, or minutes as an `int` |
| Arrays other than `text[]` | a second table, or `jsonb` |
| `jsonb_set`, `jsonb_build_object`, `jsonb_agg`, JSON paths | `\|\|` and `-`, or build the JSON in Go |
| Indexes on expressions, on part of a table or inside `jsonb` | an ordinary column that holds the value |
| `EXPLAIN ANALYZE` | `EXPLAIN` and `.timer on` |
| `COPY` | `.import` in the shell, or many rows per `INSERT` |
| `MERGE` | `INSERT … ON CONFLICT` |

The workaround for a parenthesised join, written out:

```sql run
SELECT m.name, x.tool
FROM members m
LEFT JOIN (SELECT l.member_id, t.name AS tool
           FROM loans l JOIN tools t ON t.id = l.tool_id
           WHERE t.category = 'garden') AS x ON x.member_id = m.id
ORDER BY m.name;
```

```sql refused
SELECT count(*) FROM members m LEFT JOIN (loans l JOIN tools t ON t.id = l.tool_id) ON l.member_id = m.id;
WITH RECURSIVE r AS (SELECT 1) SELECT * FROM r;
SELECT DISTINCT ON (category) * FROM tools;
CREATE TABLE x AS SELECT 1;
CREATE TABLE y (id int PRIMARY KEY, t int REFERENCES tools (id) ON DELETE SET NULL);
CREATE TABLE z (id int PRIMARY KEY, a time);
SELECT jsonb_build_object('a', 1);
CREATE INDEX q ON tools (lower(name));
EXPLAIN ANALYZE SELECT 1;
SELECT * FROM members RIGHT JOIN loans ON true;
CREATE TABLE g (id int PRIMARY KEY, a int GENERATED ALWAYS AS (id * 2) STORED);
MERGE INTO tools USING loans ON true WHEN MATCHED THEN DELETE;
CREATE INDEX q2 ON tools (name) WHERE fee > 1;
COPY tools FROM STDIN;
SELECT * FROM loans NATURAL JOIN tools;
SELECT * FROM members FULL JOIN loans ON true;
WITH d AS (DELETE FROM loans RETURNING *) SELECT * FROM d;
CREATE TABLE q3 (id int PRIMARY KEY, a int[]);
CREATE TABLE q4 (id int PRIMARY KEY, a text DEFAULT upper('x'));
CREATE TABLE q5 (id int PRIMARY KEY, t int REFERENCES tools (id) ON UPDATE CASCADE);
CREATE MATERIALIZED VIEW v AS SELECT 1;
CREATE TABLE nopk (a int);
```

The [gotchas page](../gotchas.md) has the complete list, with the fine points.

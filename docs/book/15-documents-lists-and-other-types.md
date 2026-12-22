<!-- Generated from book/src/15-documents-lists-and-other-types.md, which is the file to edit; then: cd book && go test -update -->

# 15. Documents, lists and other types

Not everything fits neat columns. A drill has a voltage, a ladder has a height,
and a hammer has neither. This chapter covers `jsonb` for loose data, `text[]` for
short lists, and a few types for special jobs.

## jsonb

A `jsonb` column holds a JSON document:

```sql
ALTER TABLE tools ADD COLUMN specs jsonb;
UPDATE tools SET specs = '{"volts": 18, "battery": {"type": "li-ion", "ah": 4}}' WHERE id = 3;
UPDATE tools SET specs = '{"height_m": 3.2, "steps": 11}' WHERE id = 8;
UPDATE tools SET specs = '{"volts": 230, "blade_mm": 190}' WHERE id = 4;
SELECT name, specs FROM tools WHERE specs IS NOT NULL;
```

```text
ALTER TABLE
UPDATE 1
UPDATE 1
UPDATE 1
┌──────────────┬─────────────────────────────────────────────────┐
│     name     │                      specs                      │
├──────────────┼─────────────────────────────────────────────────┤
│ Drill        │ {"battery":{"ah":4,"type":"li-ion"},"volts":18} │
│ Circular saw │ {"blade_mm":190,"volts":230}                    │
│ Ladder       │ {"height_m":3.2,"steps":11}                     │
└──────────────┴─────────────────────────────────────────────────┘
```

A document that is not valid JSON is refused. Look closely at the drill: the keys
came back in a different order. bytdb keeps what the document means, not how you
typed it.

### Reading parts

`->` takes a part out as JSON. `->>` takes it out as text:

```sql
SELECT specs -> 'battery' AS j, specs -> 'battery' ->> 'type' AS t,
       specs #>> '{battery,ah}' AS by_path
FROM tools WHERE id = 3;
```

```text
┌──────────────────────────┬────────┬─────────┐
│            j             │   t    │ by_path │
├──────────────────────────┼────────┼─────────┤
│ {"ah":4,"type":"li-ion"} │ li-ion │ 4       │
└──────────────────────────┴────────┴─────────┘
```

`#>>` follows a whole path in one go. If a key is missing you get `NULL`, not an
error, so you can ask every tool for its voltage:

```sql
SELECT name, (specs ->> 'volts')::int AS volts
FROM tools
WHERE (specs ->> 'volts')::int > 100;
```

```text
┌──────────────┬───────┐
│     name     │ volts │
├──────────────┼───────┤
│ Circular saw │   230 │
└──────────────┴───────┘
```

`->>` always gives text, so cast it before comparing numbers.

### Searching

`@>` asks whether one document contains another, and `?` whether a key is present:

```sql
SELECT name FROM tools WHERE specs @> '{"battery": {"type": "li-ion"}}';
SELECT name FROM tools WHERE specs ? 'volts';
```

```text
┌───────┐
│ name  │
├───────┤
│ Drill │
└───────┘
┌──────────────┐
│     name     │
├──────────────┤
│ Drill        │
│ Circular saw │
└──────────────┘
```

### Changing

`||` merges two documents, and the right-hand side wins. `-` removes a key:

```sql
UPDATE tools SET specs = specs || '{"volts": 20, "colour": "red"}' WHERE id = 3
    RETURNING specs;
UPDATE tools SET specs = specs - 'colour' WHERE id = 3 RETURNING specs;
```

```text
┌────────────────────────────────────────────────────────────────┐
│                             specs                              │
├────────────────────────────────────────────────────────────────┤
│ {"battery":{"ah":4,"type":"li-ion"},"colour":"red","volts":20} │
└────────────────────────────────────────────────────────────────┘
UPDATE 1
┌─────────────────────────────────────────────────┐
│                      specs                      │
├─────────────────────────────────────────────────┤
│ {"battery":{"ah":4,"type":"li-ion"},"volts":20} │
└─────────────────────────────────────────────────┘
UPDATE 1
```

### When to use it

Use `jsonb` for data whose shape varies, or that you only store and hand back. If
you find yourself filtering on the same key again and again, give it a column of
its own. A column has a type and constraints, and it can have an index. bytdb
cannot index the inside of a document, so the searches above read every row.

bytdb has the everyday operators but not all of Postgres's JSON functions. In
particular `jsonb_set`, `jsonb_build_object`, `jsonb_agg` and JSON path queries
are missing.

## Lists of text

`text[]` is a list of strings:

```sql
ALTER TABLE tools ADD COLUMN tags text[];
UPDATE tools SET tags = ARRAY['loud', 'indoor'] WHERE id = 3;
UPDATE tools SET tags = '{loud,outdoor,sharp}'  WHERE id = 7;
UPDATE tools SET tags = '{outdoor}'             WHERE id = 6;
SELECT name, tags, tags[1] AS first, cardinality(tags) AS n
FROM tools WHERE tags IS NOT NULL;
```

```text
ALTER TABLE
UPDATE 1
UPDATE 1
UPDATE 1
┌───────────────┬──────────────────────┬─────────┬───┐
│     name      │         tags         │  first  │ n │
├───────────────┼──────────────────────┼─────────┼───┤
│ Drill         │ {loud,indoor}        │ loud    │ 2 │
│ Wheelbarrow   │ {outdoor}            │ outdoor │ 1 │
│ Hedge trimmer │ {loud,outdoor,sharp} │ loud    │ 3 │
└───────────────┴──────────────────────┴─────────┴───┘
```

You can write one with `ARRAY[…]` or as text in braces. Counting starts at 1.

`= ANY` looks inside a list:

```sql
SELECT name FROM tools WHERE 'outdoor' = ANY(tags);
```

```text
┌───────────────┐
│     name      │
├───────────────┤
│ Wheelbarrow   │
│ Hedge trimmer │
└───────────────┘
```

Change a list with functions:

```sql
UPDATE tools SET tags = array_append(tags, 'heavy') WHERE id = 3 RETURNING tags;
UPDATE tools SET tags = array_remove(tags, 'heavy') WHERE id = 3 RETURNING tags;
```

```text
┌─────────────────────┐
│        tags         │
├─────────────────────┤
│ {loud,indoor,heavy} │
└─────────────────────┘
UPDATE 1
┌───────────────┐
│     tags      │
├───────────────┤
│ {loud,indoor} │
└───────────────┘
UPDATE 1
```

`unnest` goes the other way and turns a list into rows. That answers "how often is
each tag used?":

```sql
SELECT tag, count(*) AS tools
FROM tools, unnest(tags) AS tag
GROUP BY tag
ORDER BY tools DESC, tag;
```

```text
┌─────────┬───────┐
│   tag   │ tools │
├─────────┼───────┤
│ loud    │     2 │
│ outdoor │     2 │
│ indoor  │     1 │
│ sharp   │     1 │
└─────────┴───────┘
```

From Go, pass a `[]string`:

```go
_, err = db.Exec(`UPDATE tools SET tags = $1 WHERE id = $2`, []string{"steel", "indoor"}, 1)
check(err)

var n int
check(db.QueryRow(`SELECT count(*) FROM tools WHERE $1 = ANY(tags)`, "indoor").Scan(&n))
fmt.Println(n, "indoor tools")
```

```text
2 indoor tools
```

`text[]` is the only array type. If the items have details of their own, or you
search by them often, a second table is a better home.

## citext: text that ignores case

Is `Ada@Example.com` the same address as `ada@example.com`? With `citext` it is:

```sql
CREATE TABLE logins (email citext PRIMARY KEY);
INSERT INTO logins VALUES ('Ada@Example.com');
INSERT INTO logins VALUES ('ada@example.com');
SELECT * FROM logins WHERE email = 'ADA@EXAMPLE.COM';
```

```text
CREATE TABLE
INSERT 0 1
Error: duplicate key value violates unique constraint "logins_pkey" (detail: Key (email)=(ada@example.com) already exists., table: logins, constraint: logins_pkey, op: insert, table: logins)
┌─────────────────┐
│      email      │
├─────────────────┤
│ Ada@Example.com │
└─────────────────┘
```

The value keeps the capitals it was given. Only comparisons ignore them.

## money

`money` prints with a dollar sign and rounds to cents:

```sql
SELECT '1234.5'::money AS a, '1234.5'::money * 3 AS b, 100::money / 3 AS c;
```

```text
┌───────────┬───────────┬────────┐
│     a     │     b     │   c    │
├───────────┼───────────┼────────┤
│ $1,234.50 │ $3,703.50 │ $33.33 │
└───────────┴───────────┴────────┘
```

`numeric(12,2)` is the more flexible choice, since it works for any currency and
leaves the formatting to you.

## bit strings and bytes

`bit(n)` holds a fixed number of ones and zeros, for sets of flags. `bytea` holds
raw bytes:

```sql
SELECT B'1010' & B'0110' AS both, B'1010' | B'0110' AS either;
SELECT encode('shed'::bytea, 'hex') AS hex, length('\x00ff10'::bytea) AS bytes;
```

```text
┌──────┬────────┐
│ both │ either │
├──────┼────────┤
│ 0010 │ 1110   │
└──────┴────────┘
┌──────────┬───────┐
│   hex    │ bytes │
├──────────┼───────┤
│ 73686564 │     3 │
└──────────┴───────┘
```

Keep large files on disk or in an object store, and put the path in the database.
Everything in bytdb takes up memory, and a photograph takes up a lot.

## Try it yourself

1. Give the tile cutter the specs `{"volts": 230, "disc_mm": 110}`.
2. List the names and voltages of all tools that have a voltage, highest first.
3. Which tools are tagged both `loud` and `outdoor`?

<details markdown="1">
<summary>Answers</summary>

```sql
UPDATE tools SET specs = '{"volts": 230, "disc_mm": 110}' WHERE name = 'Tile cutter';
SELECT name, (specs ->> 'volts')::int AS volts FROM tools
WHERE specs ? 'volts' ORDER BY volts DESC, name;
SELECT name FROM tools WHERE 'loud' = ANY(tags) AND 'outdoor' = ANY(tags);
```

```text
UPDATE 1
┌──────────────┬───────┐
│     name     │ volts │
├──────────────┼───────┤
│ Circular saw │   230 │
│ Tile cutter  │   230 │
│ Drill        │    20 │
└──────────────┴───────┘
┌───────────────┐
│     name      │
├───────────────┤
│ Hedge trimmer │
└───────────────┘
```

</details>

## Summary

- `jsonb` holds documents. Read with `->` and `->>`, search with `@>` and `?`,
  merge with `||`.
- `text[]` holds short lists. Search with `= ANY`, expand with `unnest`.
- Data you search by often belongs in a column.
- `citext` ignores case, and `bytea` holds bytes.

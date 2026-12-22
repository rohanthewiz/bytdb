<!-- Generated from book/src/19-changing-the-schema.md, which is the file to edit; then: cd book && go test -update -->

# 19. Changing the schema

Programs grow, and their tables have to change while holding data that matters.
`ALTER TABLE` is the tool.

## Adding a column

```sql
ALTER TABLE members ADD COLUMN phone text;
SELECT name, phone FROM members LIMIT 2;
```

```text
ALTER TABLE
┌──────┬───────┐
│ name │ phone │
├──────┼───────┤
│ Ada  │ NULL  │
│ Ben  │ NULL  │
└──────┴───────┘
```

This is instant, whatever the size of the table. bytdb records that the column
exists and touches no rows. Old rows read as `NULL`.

With a default, existing rows get the value too:

```sql
ALTER TABLE members ADD COLUMN level text NOT NULL DEFAULT 'basic';
SELECT name, level FROM members LIMIT 2;
```

```text
ALTER TABLE
┌──────┬───────┐
│ name │ level │
├──────┼───────┤
│ Ada  │ basic │
│ Ben  │ basic │
└──────┴───────┘
```

That one writes to every row. `NOT NULL` works because no row is left without a
value. On a table that already has rows, `NOT NULL` without a default is refused:

```sql
ALTER TABLE members ADD COLUMN town text NOT NULL;
```

```text
Error: column "town" of relation "members" contains null values (op: add column, table: members, column: town)
```

## Renaming and dropping

```sql
ALTER TABLE members RENAME COLUMN level TO plan;
ALTER TABLE members DROP COLUMN phone;
ALTER TABLE loans RENAME TO lendings;
ALTER TABLE lendings RENAME TO loans;
```

```text
ALTER TABLE
ALTER TABLE
ALTER TABLE
ALTER TABLE
```

All of these are instant. Renaming moves no data, because bytdb stores rows under
numbers, not names. Dropping hides the column and leaves the old bytes until each
row is next written.

Some changes are refused because something else would break:

```sql
ALTER TABLE tools DROP COLUMN id;
ALTER TABLE tools RENAME TO equipment;
DROP TABLE tools;
```

```text
Error: cannot drop a primary key column (table: tools, column: id, op: drop column, table: tools, column: id)
Error: cannot rename a table referenced by a foreign key (table: tools, constraint: loans_tool_id_fkey, referencing_table: loans, op: rename table, table: tools, to: equipment)
Error: cannot drop table tools because other objects depend on it (detail: constraint loans_tool_id_fkey on table loans depends on table tools, hint: Use DROP ... CASCADE to drop the dependent objects too., op: drop table, table: tools)
```

A bytdb table always keeps its primary key, and `loans` refers to `tools`.
`DROP TABLE tools CASCADE` would go ahead and remove the foreign key from `loans`.
Think before you add `CASCADE`.

## Changing defaults and rules

```sql
ALTER TABLE members ALTER COLUMN plan SET DEFAULT 'full';
ALTER TABLE loans ALTER COLUMN lent SET DEFAULT current_date;
ALTER TABLE members ALTER COLUMN email SET NOT NULL;
```

```text
ALTER TABLE
ALTER TABLE
Error: column "email" of relation "members" contains null values (op: set not null, table: members, column: email)
```

A new default affects future inserts only. The last statement was refused because
Dev has no address. Fix the data first, then set the rule:

```sql
UPDATE members SET email = lower(name) || '@example.com' WHERE email IS NULL;
ALTER TABLE members ALTER COLUMN email SET NOT NULL;
```

```text
UPDATE 1
ALTER TABLE
```

## Changing a type

Where a conversion is always safe, just ask for it. Otherwise say how to convert,
with `USING`:

```sql
ALTER TABLE tools ADD COLUMN weight text DEFAULT '2.5';
ALTER TABLE tools ALTER COLUMN weight TYPE numeric;
ALTER TABLE tools ALTER COLUMN weight DROP DEFAULT;
ALTER TABLE tools ALTER COLUMN weight TYPE numeric USING weight::numeric;
SELECT name, weight + 1 AS heavier FROM tools LIMIT 1;
```

```text
ALTER TABLE
Error: column "weight" cannot be cast automatically to type numeric (hint: You might need to specify "USING weight::numeric"., op: alter column type, table: tools, column: weight)
ALTER TABLE
ALTER TABLE
┌────────┬─────────┐
│  name  │ heavier │
├────────┼─────────┤
│ Hammer │     3.5 │
└────────┴─────────┘
```

Changing a type rewrites every row and every index that uses the column, in one
transaction. If a single value cannot be converted, nothing changes.

## Large tables

Two kinds of change rewrite the whole table: a new column with a default, and a
change of type. While they run, bytdb holds the old and the new version of every
row in memory. For a table of thousands that is nothing. To protect you, bytdb
refuses to do it in one step beyond a million rows.

For a large table, add the column in four small steps:

```sql
ALTER TABLE loans ADD COLUMN paid bool;
ALTER TABLE loans ALTER COLUMN paid SET DEFAULT false;
UPDATE loans SET paid = false WHERE paid IS NULL AND id BETWEEN 1 AND 5;
UPDATE loans SET paid = false WHERE paid IS NULL AND id BETWEEN 6 AND 10;
ALTER TABLE loans ALTER COLUMN paid SET NOT NULL;
```

```text
ALTER TABLE
ALTER TABLE
UPDATE 5
UPDATE 5
ALTER TABLE
```

New rows are covered from the second step on. The updates fill in old rows in
batches, so other writers get a turn in between. The last step only checks.

## Migrations

You need the same changes on your laptop, on the test server and in production,
once each and in the same order. The usual answer is to number them and to record
in the database which ones have run. Each numbered change is a **migration**.

Tools such as goose and golang-migrate do this, and they work with bytdb. But an
embedded database can also migrate itself when the program starts, and the code is
short:

```go
package main

import (
	"database/sql"
	"fmt"
	"log"

	_ "github.com/rohanthewiz/bytdb/stdlib"
)

// Add to the end of this list. Never edit an entry that has been released.
var migrations = []string{
	1: `CREATE TABLE IF NOT EXISTS sheds (id serial PRIMARY KEY, street text NOT NULL)`,
	2: `ALTER TABLE sheds ADD COLUMN IF NOT EXISTS keyholder text`,
	3: `CREATE UNIQUE INDEX IF NOT EXISTS sheds_street ON sheds (street)`,
}

func migrate(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY, applied timestamptz NOT NULL DEFAULT now())`)
	if err != nil {
		return err
	}
	var done int
	if err := db.QueryRow(`SELECT coalesce(max(version), 0) FROM schema_migrations`).Scan(&done); err != nil {
		return err
	}
	for v := done + 1; v < len(migrations); v++ {
		if _, err := db.Exec(migrations[v]); err != nil {
			return fmt.Errorf("migration %d: %w", v, err)
		}
		if _, err := db.Exec(`INSERT INTO schema_migrations (version) VALUES ($1)`, v); err != nil {
			return err
		}
		fmt.Println("applied", v)
	}
	return nil
}

func main() {
	db, err := sql.Open("bytdb", "app.db")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	for range 2 { // the second time, there is nothing to do
		if err := migrate(db); err != nil {
			log.Fatal(err)
		}
		fmt.Println("schema is up to date")
	}
}
```

```text
applied 1
applied 2
applied 3
schema is up to date
schema is up to date
```

Notice `IF NOT EXISTS`. In bytdb a change to a table commits by itself, so the
change and the note that it was made are two steps. If the program stops between
them, the migration runs again next time. `IF NOT EXISTS` makes that harmless.

For the same reason, keep each migration to one change. If you hand several
statements to `Exec` in one string, a `CREATE` or `ALTER` among them commits
whatever came before it.

## Before you try it on real data

`.backup` makes a consistent copy while the database is in use:

```sh
bytdb shed.db ".backup before-change.db"
bytdb -box before-change.db "SELECT count(*) FROM members"
```

```text
┌───────┐
│ count │
├───────┤
│     5 │
└───────┘
```

Run the change on the copy first. Then run it for real.

## Summary

- Adding a plain column, renaming and dropping are instant.
- Defaults and type changes rewrite the table. Do large ones in steps.
- Number your migrations, record them, and make each one safe to repeat.
- Copy the database before a change that worries you.

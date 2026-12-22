<!-- Generated from book/src/02-your-first-database.md, which is the file to edit; then: cd book && go test -update -->

# 2. Your first database

In this chapter you will create a database, put three rows in it, close it, and
find them again.

## Install the shell

The shell is a single program called `bytdb`. With Go installed:

```sh
go install github.com/rohanthewiz/bytdb/pgwire/cmd/bytdb@latest
```

Go puts it in `$(go env GOPATH)/bin`. If your terminal cannot find `bytdb`
afterwards, add that directory to your `PATH`.

## Open a file

```sh
bytdb shed.db
```

You get a prompt:

```text
Enter ".help" for usage hints.
bytdb>
```

`shed.db` did not exist, so bytdb created it. If you leave the name out, you
get a temporary database that disappears when you quit. That is handy for
experiments.

## Make a table

Our running example is a neighbourhood tool shed: people borrow tools and bring
them back. It starts with a list of tools. Type this at the prompt. A statement
may run over several lines, and it ends at the semicolon.

```sql
CREATE TABLE tools (
    id   serial PRIMARY KEY,
    name text,
    fee  numeric
);
```

```text
CREATE TABLE
```

`CREATE TABLE` is the shell telling you it worked. The table has three columns:

- `id` is a number that identifies the row. `serial` means bytdb will number
  the rows for you: 1, 2, 3 and so on. `PRIMARY KEY` means no two rows may
  share one.
- `name` is text of any length.
- `fee` is an exact decimal number, which is what you want for money.

## Add some rows

```sql
INSERT INTO tools (name, fee) VALUES ('Hammer', 1.00);
INSERT INTO tools (name, fee) VALUES ('Drill', 5.50), ('Ladder', 4.00);
```

```text
INSERT 0 1
INSERT 0 2
```

Text goes in single quotes. We listed only `name` and `fee`, so `id` was filled
in automatically. The second statement added two rows at once, and the last
number in `INSERT 0 2` is how many. (The `0` is a leftover from old versions of
Postgres. It is always zero.)

## Look at them

```sql
SELECT * FROM tools;
```

```text
┌────────┬────────┬─────────┐
│   id   │  name  │   fee   │
│ bigint │  text  │ numeric │
├────────┼────────┼─────────┤
│      1 │ Hammer │    1.00 │
│      2 │ Drill  │    5.50 │
│      3 │ Ladder │    4.00 │
└────────┴────────┴─────────┘
```

`SELECT *` means "every column". The shell shows each column's type under its
name.

You can ask for particular columns, and for particular rows:

```sql
SELECT name FROM tools WHERE fee > 3;
```

```text
┌────────┐
│  name  │
│  text  │
├────────┤
│ Drill  │
│ Ladder │
└────────┘
```

## Leave, and come back

Type `.quit`, or press Ctrl-D. Then open the file again and count:

```sql
SELECT count(*) FROM tools;
```

```text
┌────────┐
│ count  │
│ bigint │
├────────┤
│      3 │
└────────┘
```

The rows survived. In fact they were safe before you quit. When the shell
printed `INSERT 0 2`, those rows had already been written to the file and
flushed to the disk itself.

## Look around

Commands that start with a dot are instructions to the shell, not SQL. They
need no semicolon.

```sql
.tables
.describe tools
```

```text
tools
┌─────────────┬─────────────┬──────┬──────┬─────────┬──────────┐
│ column_name │ column_type │ null │ key  │ default │  extra   │
│    text     │    text     │ text │ text │  text   │   text   │
├─────────────┼─────────────┼──────┼──────┼─────────┼──────────┤
│ id          │ integer     │ NO   │ PRI  │ NULL    │ identity │
│ name        │ text        │ YES  │ NULL │ NULL    │ NULL     │
│ fee         │ numeric     │ YES  │ NULL │ NULL    │ NULL     │
└─────────────┴─────────────┴──────┴──────┴─────────┴──────────┘
```

If you come from Postgres, your fingers may type `\d tools` or `\dt` instead.
Those work too.

A few more to know now:

| Command | What it does |
|---|---|
| `.help` | lists every command |
| `.schema` | prints the `CREATE` statements for everything |
| `.mode box` | changes how results are drawn (`csv`, `json`, `markdown` and others) |
| `.read file.sql` | runs a file of SQL |
| `.quit` | leaves |

## When you make a mistake

You will, and bytdb tries to point at it:

```sql
SELECT * FROM tools WHERE;
```

```text
Error: syntax error at end of input (want: an expression, got: end of input, pos: 25)
LINE 1: SELECT * FROM tools WHERE
                                 ^
```

The caret marks the spot where bytdb gave up reading. Here something should
have followed `WHERE`. Nothing was changed, so you can press the up arrow, fix
the line, and run it again.

## Without the prompt

The shell also works in scripts. Give it a command after the file name, and it
runs that and exits:

```sh
bytdb shed.db "SELECT name, fee FROM tools ORDER BY fee"
```

```text
┌────────┬─────────┐
│  name  │   fee   │
│  text  │ numeric │
├────────┼─────────┤
│ Hammer │    1.00 │
│ Ladder │    4.00 │
│ Drill  │    5.50 │
└────────┴─────────┘
```

Ask for CSV and you have an export:

```sh
bytdb -csv shed.db "SELECT * FROM tools" > tools.csv
cat tools.csv
```

```text
id,name,fee
1,Hammer,1.00
2,Drill,5.50
3,Ladder,4.00
```

Reading a CSV file is just as short. `.import` makes the table for you and works
out the column types from the data:

```sh
bytdb new.db ".import tools.csv tools" "SELECT * FROM tools"
```

```text
imported 3 rows into tools (created; primary key id)
┌────────┬────────┬────────┐
│   id   │  name  │  fee   │
│ bigint │  text  │ double │
├────────┼────────┼────────┤
│      1 │ Hammer │      1 │
│      2 │ Drill  │    5.5 │
│      3 │ Ladder │      4 │
└────────┴────────┴────────┘
```

`1.00` came back as `1` because the import guessed `double precision` for that
column. When you care about the types, and with money you should, create the
table yourself first. `.import` then fits the file to it.

And `.dump` writes the whole database as SQL. You can read it, keep it, or feed
it to another file:

```sh
bytdb shed.db .dump > shed.sql
bytdb copy.db < shed.sql
bytdb copy.db "SELECT count(*) FROM tools"
```

```text
┌────────┐
│ count  │
│ bigint │
├────────┤
│      3 │
└────────┘
```

## How this book prints results

From here on, the book prints results in `box` mode, which leaves out the row of
types to save space. To match it on your screen, type `.mode box`, or put that
line in a file called `~/.bytdbrc`, which the shell reads when it starts.

## Try it yourself

1. Add a `Wheelbarrow` with a fee of 3.
2. Show the names of all tools that cost less than 5.

<details markdown="1">
<summary>Answers</summary>

```sql
INSERT INTO tools (name, fee) VALUES ('Wheelbarrow', 3);
SELECT name FROM tools WHERE fee < 5;
```

```text
INSERT 0 1
┌─────────────┐
│    name     │
├─────────────┤
│ Hammer      │
│ Ladder      │
│ Wheelbarrow │
└─────────────┘
```

</details>

## Summary

- `bytdb file.db` opens a database, creating it if needed.
- SQL statements end with `;`. Shell commands start with `.` and do not.
- A row is on disk by the time the shell says `INSERT`.
- `.dump` and `.import` move data out and in.

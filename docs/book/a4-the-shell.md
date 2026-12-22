<!-- Generated from book/src/a4-the-shell.md, which is the file to edit; then: cd book && go test -update -->

# Appendix D. The shell

```sh
bytdb                          # a temporary database in memory
bytdb shed.db                  # open or create a file
bytdb shed.db "SELECT …"       # run one query and leave
bytdb shed.db < script.sql     # run a file
bytdb -box shed.db             # choose how results look
```

## Commands you will use most

| Command | Does |
|---|---|
| `.help` | lists every command |
| `.tables` | lists tables and views |
| `.describe tools` | shows a table's columns |
| `.schema tools` | shows the `CREATE` statements |
| `.indexes tools` | shows a table's indexes |
| `.mode box` | changes how results look; `.mode` alone lists the choices |
| `.timer on` | shows how long each statement takes |
| `.nullvalue TEXT` | changes how `NULL` is shown |
| `.read file.sql` | runs a file |
| `.import file.csv tools` | loads a CSV or TSV file |
| `.once file.csv` | sends the next result to a file |
| `.dump` | writes the whole database as SQL |
| `.backup copy.db` | makes a safe copy, even while in use |
| `.stats` | shows the size of the data, the log and the memory |
| `.edit` | opens the last statement in your editor |
| `.exit` | leaves; so does Ctrl-D |

Ctrl-C cancels a statement that is running. If you are used to psql, `\d`, `\dt`,
`\x`, `\i` and `\q` work too.

## Two small recipes

Export a query as CSV:

```sh
bytdb -csv shed.db "SELECT name, fee FROM tools WHERE fee > 6" > dear.csv
cat dear.csv
```

```text
name,fee
Circular saw,7.25
Tile cutter,8.00
```

Copy a database by way of SQL, which also makes a readable backup:

```sh
bytdb shed.db .dump > shed.sql
bytdb copy.db < shed.sql
bytdb -box copy.db "SELECT count(*) AS loans FROM loans"
```

```text
┌───────┐
│ loans │
├───────┤
│    10 │
└───────┘
```

The [shell page](../cli.md) describes every command and option.

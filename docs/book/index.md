<!-- Generated from book/src/index.md, which is the file to edit; then: cd book && go test -update -->

# The bytdb Book

A gentle introduction to bytdb, from a first query to a small finished application.

bytdb is a SQL database that lives inside your Go program. It keeps its data in memory
for speed and in one file for safety, and it speaks the dialect of PostgreSQL.

## Who this book is for

You should be able to read a little Go. You need not know any SQL, since the book
teaches it as it goes. If you know SQL well, read chapters 1 and 2, skim Part III for
what is particular to bytdb, and slow down again at Part IV.

## How it works

Each chapter adds a few ideas to the ones before, with many small examples. Nearly all
of them use the same data: a **tool shed** whose neighbours lend each other drills and
ladders. From chapter 4 on, you can load it from [toolshed.sql](toolshed.sql) into a
fresh file and follow along:

```sh
bytdb shed.db < toolshed.sql
```

Each chapter starts from a fresh copy, so you can begin anywhere.

The results under the examples are real. They were produced by running the examples
against bytdb v0.28.0.

## Part I. First steps

- [1. What bytdb is](01-what-bytdb-is.md)
- [2. Your first database](02-your-first-database.md)
- [3. Tables and types](03-tables-and-types.md)
- [4. Asking questions](04-asking-questions.md)
- [5. Changing data](05-changing-data.md)

## Part II. From Go

- [6. bytdb in a Go program](06-bytdb-in-a-go-program.md)
- [7. The sql package](07-the-sql-package.md)

## Part III. Modelling and querying

- [8. Keeping data honest](08-keeping-data-honest.md)
- [9. Choosing keys](09-choosing-keys.md)
- [10. Joining tables](10-joining-tables.md)
- [11. Summing up](11-summing-up.md)
- [12. Queries inside queries](12-queries-inside-queries.md)
- [13. Window functions](13-window-functions.md)
- [14. Dates and times](14-dates-and-times.md)
- [15. Documents, lists and other types](15-documents-lists-and-other-types.md)

## Part IV. Making it solid

- [16. Transactions](16-transactions.md)
- [17. Many writers](17-many-writers.md)
- [18. Going faster with indexes](18-going-faster-with-indexes.md)
- [19. Changing the schema](19-changing-the-schema.md)

## Part V. Beneath and beside

- [20. The engine API](20-the-engine-api.md)
- [21. How it works](21-how-it-works.md)
- [22. Serving over the wire](22-serving-over-the-wire.md)
- [23. Keeping data safe](23-keeping-data-safe.md)
- [24. Running it for real](24-running-it-for-real.md)
- [25. A small application](25-a-small-application.md)

## Appendices

- [A. SQL at a glance](a1-sql-at-a-glance.md)
- [B. Errors](a2-errors.md)
- [C. Differences from Postgres](a3-differences-from-postgres.md)
- [D. The shell](a4-the-shell.md)

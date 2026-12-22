<!-- seed -->
# Appendix B. Errors

Inside Go, compare errors with `errors.Is`. Over the wire, clients see the code in the
second column, which is the same one that Postgres uses.

| Go | Code | What happened | What to do |
|---|---|---|---|
| `bytdb.ErrUniqueViolation` | `23505` | a duplicate in a key or unique column | tell the user, or use `ON CONFLICT` |
| `bytdb.ErrForeignKey` | `23503` | a reference to a missing row, or a row still in use | fix the reference |
| `bytdb.ErrNotNull` | `23502` | a required value is missing | supply it |
| `bytdb.ErrCheck` | `23514` | a `CHECK` rule was broken | fix the value |
| `bytdb.ErrNoSuchTable` | `42P01` | no table or view of that name | check the name, or run your migrations |
| `bytdb.ErrNoSuchColumn` | `42703` | no column of that name | check the name |
| `bytdb.ErrRelationExists` | `42P07` | the name is taken | use `IF NOT EXISTS` |
| `stdlib.ErrCommitRolledBack` | – | `Commit` after a failed statement | run the transaction again |
| `bytdb.ErrTxConflict` | `40001` | another writer got there first (chapter 17) | retry; see `stdlib.IsRetryable` |
| `bytdb.ErrOutOfMemory` | `53200` | the memory ceiling is reached (chapter 24) | delete data or add memory |
| `bytdb.ErrTxnTooLarge` | `54000` | too many changes in one transaction | use batches |
| `bytdb.ErrLocked` | – | another process has the file open | stop it, or connect to its server |
| `sql.ErrNoRows` | – | `QueryRow` found nothing | often not an error at all |

Some codes have no Go name of their own. You will meet these in psql or in a
Postgres driver:

| Code | Meaning |
|---|---|
| `42601` | syntax error |
| `25P02` | the transaction has failed; send `ROLLBACK` |
| `22P02` | text that cannot be read as the type wanted |
| `22003` | a number too large for its column |
| `57014` | canceled, or out of time |
| `0A000` | bytdb does not support this |
| `53300` | too many clients |

```go frag=std hidden
is := func(q string, want error) {
	_, err := db.Exec(q)
	if !errors.Is(err, want) {
		fmt.Println("MISMATCH", q, err)
	}
}
is(`INSERT INTO members (id, name, joined) VALUES (1, 'x', '2026-01-01')`, bytdb.ErrUniqueViolation)
is(`INSERT INTO members (name, email, joined) VALUES ('x', 'ada@example.com', '2026-01-01')`, bytdb.ErrUniqueViolation)
is(`DELETE FROM tools WHERE id = 1`, bytdb.ErrForeignKey)
is(`INSERT INTO members (name) VALUES (NULL)`, bytdb.ErrNotNull)
is(`UPDATE tools SET fee = -1`, bytdb.ErrCheck)
is(`SELECT * FROM nope`, bytdb.ErrNoSuchTable)
is(`SELECT nope FROM tools`, bytdb.ErrNoSuchColumn)
is(`CREATE TABLE tools (id int PRIMARY KEY)`, bytdb.ErrRelationExists)
```

To see an error with all its details, print `bytdb.ErrText(err)`:

```go frag=std
_, err = db.Exec(`DELETE FROM tools WHERE id = 1`)
fmt.Println(err)
fmt.Println(bytdb.ErrText(err))
```

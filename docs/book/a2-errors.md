<!-- Generated from book/src/a2-errors.md, which is the file to edit; then: cd book && go test -update -->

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

To see an error with all its details, print `bytdb.ErrText(err)`:

```go
_, err = db.Exec(`DELETE FROM tools WHERE id = 1`)
fmt.Println(err)
fmt.Println(bytdb.ErrText(err))
```

```text
update or delete on table "tools" violates foreign key constraint "loans_tool_id_fkey" on table "loans"
update or delete on table "tools" violates foreign key constraint "loans_tool_id_fkey" on table "loans" (detail: Key (id)=(1) is still referenced from table "loans"., table: loans, constraint: loans_tool_id_fkey, db: shed.db, stmt: DELETE FROM tools WHERE id = 1)
```

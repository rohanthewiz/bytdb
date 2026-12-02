# N-063: identifiers truncated to 63 bytes, legacy long names kept reachable

Session: `bae9c6e8-97e9-4da2-87ec-3a4b9ca7d5b8`. A single-item session.
The user pasted N-063 from the Next list. Its open half needed a
decision, and the user picked **(a)**: truncate in the lexer like
Postgres, and resolve a name that matches nothing against stored names
by their 63-byte prefix, so objects stored with longer names stay
reachable.

Feature commit: `5857784`.

## What Postgres does (checked on PG16, `bytdb-numeric-pg`)

- `NOTICE: 42622: identifier "<folded full name>" will be truncated to
  "<first 63 bytes>"`, raised by the scanner (`truncate_identifier`,
  scansup.c) for every identifier, quoted or not.
- The message shows the **folded** name: unquoted names are downcased
  first, then truncated.
- The cut is at a character boundary: 40 `é` (80 bytes) keep 31 (62
  bytes).
- A string naming a relation (`'…'::regclass`, `nextval('…')`) is
  truncated silently.

## The lexer and the notice path

- `sql/lexer.go`: `lexNoticed` returns tokens plus notices, and
  `truncateIdent` clips `tIdent` (after `ToLower`) and `tQIdent`. `lex`
  drops the notices; it is used for stored text (CHECK, views,
  literals), which Postgres would not re-notice either.
- `Parse` stays; `parseNoticed` returns the notices too. The parse
  cache stores them in `parseEntry`, so a cached hit raises them again,
  as Postgres re-lexes each text it receives.
- `DB.Exec`, `DB.ExecCtx` and `Session.ExecCtx` prepend them to
  `Result.Notice` (`withNotices`).
- New **`Stmt.Notice()`**: a prepared statement reports them once.
  `Stmt.Exec` leaves them out, matching Postgres (PREPARE/Parse
  notices, not EXECUTE).
- pgwire sends `st.Notice()` before a simple-protocol statement runs,
  and at Parse, before Describe can raise an analysis error.
  `noticeBody` maps the wording to NOTICE 42622. One difference from
  Postgres: it lexes a whole multi-statement Query first, so a later
  statement's notices come before an earlier one's results there.
- Test hook `testKeepLongIdents` (atomic, read only for names over 63
  bytes) turns truncation off, so tests can build a pre-N-063 schema
  through SQL.

## Resolving legacy long names (`ident.go`)

`resolveIdent(name, n, nameAt)` works in three steps, each tried only
if the one before found nothing:

1. The exact name.
2. If the name is over 63 bytes (Go API, string arguments), its
   truncation.
3. The **one** stored name over 63 bytes whose truncation equals the
   name's. Two such names resolve to neither: SQL cannot tell them
   apart.

A name under 60 bytes (`minTruncatedLen` = 63 − 3, the most a UTF-8
clip can lose) cannot be a truncation, so it skips steps 2–3, and
everyday lookups pay only a length check.

- **Within a table:** `ColIndex` / `ColIndexUnique` (`colTruncated`),
  `Index`, and the CHECK+FK constraint namespace (`constraintName`,
  `checkIndex`, `foreignKeyIndex`, `hasConstraint`). The two
  constraint kinds are searched as one list, so an exact name of one
  kind beats a legacy match of the other.
- **Relations:** `resolveCatalogName(v, name, relKeys...)` searches
  tables, views and sequences as **one namespace**. An exact name in
  any of them wins: first written without that, a view named exactly
  `<63 bytes>` would have lost to a legacy table. Step 3 doesn't scan:
  tuple-encoded keys keep string order, so it ascends from
  `key(truncation)` while the decoded name keeps the prefix, and
  re-encodes each name to stay inside the keyspace.
- `storedRelName` (in a txn) and `storedRelNameNow` (opens a View only
  for names of 60 bytes or more) map a name to its stored spelling.

## Engine audit: key and compare by the stored spelling

Lookups found a legacy object, but code that went on to use the
*given* name broke. These now use the stored one:

- `tableFromView` / `descForDDL` fall back on a miss.
- `alterDesc` writes under `old.Name`.
- `RenameTable`, `RenameColumn` and `RenameIndex` use stored names. A
  rename to the object's own truncation is allowed (that is the
  migration path); an exact self-rename of a column is still refused.
- `DropTables` (dropSet, view roots, cache eviction), `DropColumnWith`
  (CHECK reads are compared by `ColIndex(c) == ord`), `DropIndexWith`,
  `DropViewWith`, `DropCheck`, `DropForeignKey`.
- `viewDependents` maps a view's re-lexed (truncated) reads through
  `storedRelName`.
- `referencingFKs` resolves its table first. Without that, a written
  name finds no children and **FK enforcement is skipped**: the risk
  that made the audit necessary.
- `AddForeignKey` compares by stored names and records the parent's
  stored `RefTable` and `RefCols`.
- Sequences: `seqDescIn`, `DropSequence`, `AlterSequence`, and the OCC
  allocator (`allocSeqObj` / `setValDirect` key it by the stored name,
  so DDL invalidation still reaches it).
- `CreateTable`, `RenameTable`, `CreateView` and `CreateSequence`
  refuse (42P07) a name a legacy relation answers to: the new object
  would hide the old one from SQL for good. `CreateTable` also dedupes
  columns and CHECKs by their truncation.

SQL layer:

- `colneed.go` column masks now match a stored name's truncation
  (`hasStored`). **Bug found by the battery:** legacy columns read back
  as NULL.
- `identityBySeqName` truncates its string argument.
- `clipUTF8` backs up at most 3 bytes, so a quoted identifier of
  invalid UTF-8 no longer clips to "". SQL text is not validated.

## Docs

- `docs/features.md`: new identifier bullet. It replaces "Identifiers
  you write are kept at full length".
- `docs/gotchas.md`: a schema-change bullet on names stored before the
  rule (how they resolve, the 42P07 guard, ambiguity, how to migrate).
  bytdb has no `RENAME CONSTRAINT`, so a long constraint name can only
  be dropped and re-added.

## Checks

- `go vet` and gofmt are clean. Root, sql, stdlib, replicate, pgwire
  and its cmds are green.
- The PG16 corpus passes all 25 files, including the new
  `87_ident_truncation.sql`.
- `FuzzExec` ran 45 s with no failures.
- **`/verify` did a real upgrade.** A `git worktree` of the previous
  commit built an old `bytdbd`, which created 70-byte tables, columns,
  index, constraints, view and sequence. The new `bytdbd` then served
  the same file. 17 pgx checks pass:
  - truncated names reach everything, on the simple and extended
    protocols;
  - 42622 notices arrive in order, at Parse, and are not re-raised by a
    cached statement;
  - CHECK and FK (23503) are enforced, and DROP is refused while a view
    depends on the table;
  - the shadowing create gets 42P07, and `nextval` takes the long name
    as a parameter;
  - the full migration leaves every relname and attname at 63 bytes.
- Teeth check: reverting the colneed fix makes the differential test
  fail.

## Gotchas for the next session

- **GOWORK=off pgwire** now also needs `sql.Stmt.Notice` from the next
  release (it already needed N-069's interval API). N-076 is still the
  release item.
- The engine's Go API still stores names whole. Only SQL truncates.

## Files

- **New:** `sql/ident_trunc_test.go`,
  `sql/difftest/corpus/87_ident_truncation.sql`
- **Changed:**
  - `ident.go`, `ident_test.go`, `engine.go`, `ddl.go`, `drop.go`,
    `fk.go`, `index.go`, `view.go`, `embed_api.go`, `seqobj.go`,
    `seqalloc.go`
  - `sql/{lexer,parser,parsecache,sql,session,colneed,seqfuncs}.go`,
    `sql/parsecache_test.go`
  - `pgwire/conn.go`, `pgwire/errors.go`, `pgwire/notice_test.go`
  - `docs/{features,gotchas}.md`
  - `ai_docs/todo/next-list.md`

## Next

Closed: N-063. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

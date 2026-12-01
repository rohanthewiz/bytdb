# N-073 integrity DETAIL, N-074 regexp_* functions, and the run's wrap-up

Session: `a1a18860-5d16-4b43-bc49-4370c72976e5`. This is the second
and last batch of the unattended `/work-next-list` run of 2026-12-01.
The first batch is `2026-1201-1133-n055-n069-n072-sqlstd-interval-input-int-widths`
(N-055 to Roadmap, N-069 part 2, N-072).

## N-073: class-23 DETAIL is Postgres's sentence (`d479603`)

The texts are PG16's, probed on the `bytdb-numeric-pg` container:

| Violation | DETAIL |
|---|---|
| Unique | `Key (id)=(1) already exists.` |
| Not-null and check | `Failing row contains (2, x, null).` |
| FK | `Key (pid)=(99) is not present in table "p".` |
| FK, parent side | `… is still referenced from table "c".` |
| Unique index built over duplicates | `Key (a)=(x) is duplicated.` |

- **Rendering.** Values print as their type's output function prints
  them (`t`/`f`, `\x..`, `$5.00`, `null`). A failing row clips each
  value at 64 bytes on a UTF-8 boundary and adds `...`
  (ExecBuildSlotValueDescription). A key is never clipped.
- **New `detail.go` (root).** It holds `ValueOutText`, `KeyDetail`,
  `keyDetailOrds` and `FailingRowDetail`.
  - `errUniqueViolation` now takes `(desc, constraint, primary, ords,
    row)`.
  - `notNullErr` now takes the row.
  - `duplicateKeyErr` is now a `KindErr` with ErrUniqueViolation plus
    table and constraint, as Postgres's error is.
  - CREATE UNIQUE INDEX / ADD UNIQUE over duplicates uses it. It was
    "existing rows violate unique index". `index_test` and `orm_ddl_test`
    were updated.
- **Ordering change.** `coerceRow` coerces the whole row before
  checking NOT NULL, in column order, as Postgres's ExecConstraints
  does. The update loop collects nulled ordinals and checks them sorted.
  Before this, two nulled columns in a SET map gave a random column in
  the error.
- **SQL layer.**
  - `checkRow` takes the descriptor and adds the failing row.
  - The FK details gained the trailing period and typed values. They
    used `fmt.Sprint`, so a date printed as a day count.
  - `fkKeyDetail` was removed, since nothing used it any more.
- **pgwire.** For class 23, DETAIL is the explicit sentence or nothing,
  so the leftover `op: insert` is gone, and ADD CHECK has none, as in
  PG.
- **jsonb** keeps bytdb's compact text in DETAIL (`{"k":[1,2]}`), which
  is a documented difference. The test pins it.
- **Tests.**
  - `detail_test.go`: the renderer per type, the clip edges including
    multi-byte characters, and the engine's details and ordering.
  - `pgwire/error_fields_test.go`: every case of `TestErrorObjectFields`
    plus a new `TestIntegrityDetailText` over rich types, each DETAIL
    copied from PG16.

## N-074: regexp_* functions (`7225808`)

- **Functions.** `regexp_like`, `regexp_match`, `regexp_replace` (the
  flags form, and the `start [, N [, flags]]` form; an integer fourth
  argument means start), `regexp_split_to_array`, `regexp_count`,
  `regexp_instr` and `regexp_substr`.
  - The citext versions of match, replace and split are `~ci`
    evaluators. They add `i` unless the flags contain `c`. `citextCall`
    routes them, and for regexp_replace only when there are at most 4
    arguments and the fourth isn't an integer.
- **Reproduced from Postgres, not taken from Go** (`sql/regexp_funcs.go`):
  - **The match loop is `setup_regexp_matches`.** After an empty match
    the next search advances one character. An empty match right after
    a non-empty one counts, which Go's FindAll drops (`'baaac'`, `a*` →
    `XbXXcX`, count 4). Split additionally skips degenerate empty
    matches.
  - **Offset search with left context.** Go has no offset search with
    context, so for pos > 0 the code matches `prefix + (?s:.)(P)`
    against `s[pos-1rune:]` and takes group 1. The consumed character
    is the context, so `^` never matches mid-text and `\b` sees the real
    previous character.
  - **Leftmost-longest** (`re.Longest()`) applies when `hasNonGreedy`
    finds no non-greedy quantifier, which is PG's rule for all-greedy
    REs (`a|ab` → `ab`). Otherwise RE2's Perl preference applies, and
    the gotchas row documents where PG differs.
  - **Flags** follow parse_re_flags: i c g n m s p w q x e t. `x` is
    stripped by `stripExpanded`. `b` (basic syntax) is refused with
    0A000.
  - **The replacement** goes through `expandPGRepl` (`\1`..`\9`, `\&`,
    `\\`; any other `\x` is kept).
- **Shared pattern cache.** `patKey` gained `fn/prefix/longest/shifted`.
  The `~` operators now prefix `(?s)`, Postgres's default, so `E'a\nb'
  ~ 'a.b'` is true (it was false). Compile errors read `invalid regular
  expression: <why>` and mention the lack of backreferences and
  lookaround.
- **pgwire codes.** 2201B for a pattern RE2 refuses. 22023 for a bad
  flag, for `g` where the function has none, and for bad
  start/N/endoption/subexpr. 0A000 for `b`. All of these were XX000.
- **Typing.** `regexpTyp` casts untyped or NULL integer positions to
  integer. Without that, the result description re-types a NULL as
  text, and `regexp_count(…, null)` was described as text.
- **Not done:** `regexp_matches` and `regexp_split_to_table`. bytdb has
  no set-returning functions: a call in FROM parses but errors when
  scanned. Raised as N-077, which N-055's atlas queries also need.
- **Tests.**
  - `sql/regexp_funcs_test.go`: ~45 calls with PG16's answers, errors,
    Describe types, and the `hasNonGreedy` / `stripExpanded` tables.
  - `sql/difftest/corpus/86_regexp.sql`: ~60 calls, matching PG16 live.
  - Rows added to the mapping table in `pgwire/errors_state_test.go`.

## Checks

- Root, pgwire and `cmd` tests are green.
- gofmt, vet, and staticcheck v0.8.2 (via `go run`) are clean.
- The full PG16 corpus passes: 24 files, including the new
  `85_int_width.sql` and `86_regexp.sql`.

## The run as a whole

- **Done (5):**
  - N-055, moved to Roadmap.
  - N-069 part (2): sql_standard interval input.
  - N-072: declared integer widths.
  - N-073: DETAIL sentences.
  - N-074: regexp_*.
  - The prelude ran the PG16 corpus for the first time since
    2026-11-28. All ~50 previously unrun cases match.
- **Need the user:**
  - **N-063:** truncating *written* identifiers to 63 bytes would
    strand existing longer names. Choose (a), (b) or (c) in the item.
  - **N-065:** EXTRACT → numeric changes the Go type embedded callers
    read (the same trade as N-052's round(int)).
  - **N-069 (1):** adopt Postgres 17's `'infinity'::interval`? That
    also decides the corpus's PG version.
  - **N-075:** name unaliased aggregates `sum`/`count` as PG does, or
    keep `sum(id)`/`count(*)`.
  - **N-076:** say when to cut v0.26.0. The steps are to tag btypedb
    v0.11.1 first and bump all four go.mod pins. main now also carries
    N-072's `Column.IntBytes` / `IntTypeName` and N-073's `KeyDetail` /
    `FailingRowDetail` / `ValueOutText` API, all still minor-bump
    material.
  - **N-033:** a hand check on a Windows terminal.
- **Raised and not started:** N-077, set-returning functions. It is
  large, and nobody has asked for it.

## Gotchas for the next session

- **PG16 is reachable:** the docker container `bytdb-numeric-pg` on
  55432. Run the corpus with `BYTDB_DIFF_PG_URL` set before closing any
  item that touches SQL behaviour.
- **pgwire's GOWORK=off build** still needs the next release. pgwire now
  also uses `interval.ParseTypmodStyle`.

## Files

- **New:**
  - `detail.go`, `detail_test.go`
  - `sql/regexp_funcs.go`, `sql/regexp_funcs_test.go`
  - `sql/difftest/corpus/86_regexp.sql`
- **Changed:**
  - `err.go`, `dml.go`, `alter.go`, `index.go`, `fk.go`, `index_test.go`
  - `sql/{check,exec,upsert,fk,expr,funcs,typecheck}.go`,
    `sql/orm_ddl_test.go`
  - `pgwire/errors.go`, `pgwire/error_fields_test.go`,
    `pgwire/errors_state_test.go`
  - `docs/{features,gotchas}.md`
  - `ai_docs/todo/next-list.md`

## Next

Closed: N-073, N-074. Declined: None. Raised: N-077. Deferred: None.
Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.

# N-063 (part), N-067: generated names, bit aggregates, overlay

Session: `9dfe0b51-d960-4ae5-aa1e-3bae21f2f8c3`. This is the fourth batch
of the unattended `/work-next-list` run. The run's triage is in
`2026-1128-2124-n070-n057-n058-setop-types-caret-int-casts`. Commits:
`23fe8d4` (N-063's generated names) and `9f5f4be` (N-067).

## N-063: generated names via makeObjectName (half done)

`ident.go` now has the following:

- **`MaxIdentLen`** is 63.
- **`TruncateIdent`** clips a name at a UTF-8 boundary, as
  pg_mbcliplen does.
- **`MakeObjectName(name1, name2, label)`** is Postgres's loop. It
  shrinks the longer part a byte at a time until the parts fit
  `63 - overhead`, clips both to character boundaries, and keeps the
  label whole. Each part is first truncated to 63 bytes, as the scanner
  would have done, so a stored over-long name still gives Postgres's
  answer.
- **`NameAddition(cols)`** joins column names with `_` and stops at 64
  bytes, as ChooseIndexNameAddition does.

Every generated name goes through MakeObjectName:

- `PKConstraintName`, which is computed, not stored, so all of its
  readers follow.
- `freeIndexName`: plain indexes and UNIQUE keys. CREATE TABLE's
  uniques now use it too, so two that shorten alike become `key` and
  `key1`.
- Column and table CHECKs, FKs, and `identitySeqName`.

A collision numbers the **label** (`idx1`, `check2`), as
ChooseRelationName does, so the parts shrink to make room for the
digits. `identityBySeqName`'s filter (`HasPrefix(name, table+"_")`)
couldn't match a shortened table part, so it now checks only the first
byte.

**Left open (the user's call), written into N-063.** Truncating
identifiers in the lexer would make existing objects whose names are
over 63 bytes unreachable. bytdb has always stored such names whole,
and once the lexer truncates, not even DROP or RENAME can name them.
The item now offers three options (truncate with prefix-match
fallback; truncate only in CREATE and RENAME; leave it), with (a)
recommended. It also notes that the NOTICE needs a parse-to-Result
path; the parse cache entry can carry it.

**Known limit.** The pkey name is derived, not stored. Two tables whose
names agree in their first 58 bytes therefore share a `_pkey` name,
where Postgres would number the second. This is documented in
`docs/features.md`.

Tests: `ident_test.go` and `sql/ident_names_test.go`. Expected names
were worked out by hand, and the hand slip on `fkey` (4 letters, not 3)
was caught by the test. A wire check showed 63-byte names in
pg_constraint and pg_get_serial_sequence.

## N-067: bit_and / bit_or / bit_xor and overlay()

**Aggregates.**

- `AggBitAnd`, `AggBitOr` and `AggBitXor`, with `bitOp()` giving `&`,
  `|` and `#`.
- `accum.bits` holds the running value. The first value seeds it, and
  later ones fold through int64 operators or `bitEval`. Unequal
  bit-string lengths are 22026, from the operator.
- The type is the argument's (`sumAvgType`, `typer.aggType`), and
  `bit` for bit or varbit input. `aggArgCheck` refuses other types with
  42883.
- They are not window aggregates. The parser allows only the classic
  five over OVER, as it already did for bool_and and string_agg.

**overlay().**

- Parsed beside SUBSTRING and TRIM: `PLACING … FROM … [FOR …]`, or the
  plain call form.
- `overlayType` picks bytea, bit or text. The evaluator lives inline in
  the function table, because `intArg`, `str` and `runes` are local
  closures there.
- `spliceOverlay[T]` is text_overlay: `s[:n-1] + r + s[n-1+m:]`,
  clamped. Runes serve both text and bit strings ('0'/'1' text), and
  bytes serve bytea.
- A start before 1 is "negative substring length not allowed", now
  mapped to 22011 in pgwire.

**`::bytea` cast.** Added: it reads bytea text input through
coerceLit; before, it was "unsupported cast". overlay's untyped
replacement beside a bytea needed it.

**Tests.**

- `sql/bit_agg_overlay_test.go` checks Postgres's documented examples
  (`Thomas`, `0111110101010101010`, `\x12020390`), negative and
  past-the-end positions, and two's-complement folds. The `-1 | x` slip
  in the hand math was caught by the test.
- `TestBitAggOverlayOverWire` covers binary bit results and the
  22011/22026/42883 codes.
- `/verify` confirmed OID 1560 with the right bits.
- The difftest corpus gained 13 cases in `84_bit.sql`. They are unrun,
  because no Postgres is reachable here.

## Verification

- `go test ./...` passes on root and pgwire, and the difftest corpus
  parses.
- gofmt, vet and staticcheck are clean on sql and pgwire.

## Files

- New: `ident_test.go`, `sql/ident_names_test.go`,
  `sql/bit_agg_overlay_test.go`.
- Changed:
  - Root package: `ident.go`, `alter.go`.
  - sql: `check.go`, `expr.go`, `syscat.go`, `fk.go`, `seqfuncs.go`,
    `sql.go`, `ast.go`, `agg.go`, `typecheck.go`, `parser.go`,
    `funcs.go`.
  - pgwire: `errors.go`, `bit_test.go`.
  - Corpus: `sql/difftest/corpus/84_bit.sql`.
  - Docs and list: `docs/features.md`, `docs/gotchas.md`,
    `ai_docs/todo/next-list.md`.

## Next

Closed: N-067. Declined: None. Raised: None. Deferred: None. Promoted:
None. Moved: None. Updated: N-063 (generated names done; written-name
truncation left as a question for the user). Full list:
`ai_docs/todo/next-list.md`.

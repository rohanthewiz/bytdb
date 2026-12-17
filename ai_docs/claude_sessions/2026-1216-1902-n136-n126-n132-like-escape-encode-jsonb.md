# Session: /work-next-list, batch 4: N-136, N-126, N-132; N-124 needs the user

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `868327c` (batch 3's session doc)
- **Machine:** Apple M1 Pro. The throwaway PG17 container (17.11) still
  runs on 127.0.0.1:55434.
- **Commits:**
  - `9294ce8` (N-136)
  - `ce85fc5` (N-124's question)
  - `aad6e3d` (N-126)
  - `3f57e5a` (N-132)
  - then this doc

## Summary

This batch continues the unattended `/work-next-list` run.

- **N-136:** finished.
  - LIKE's `ESCAPE` now works with any character, by Postgres's own
    route: the pattern goes through `like_escape`.
  - The two LIKE errors go out as 22025.
  - A column that resolves nowhere inside a function call now reports
    itself (42702/42703) instead of 42883.
- **N-126:** added `encode`/`decode` (hex, base64, escape) and `to_hex`.
- **N-132:** jsonb `->`/`->>` with 0 or -1 now return a scalar, and
  `jsonb_array_element[_text]` exist.
- **N-124:** turned out to need a second timestamp type. The question
  is written into the item, and it stays Open.

## Changes

### N-136 (`9294ce8`)

- **ESCAPE support.** New file `sql/like_escape.go`.
  - `likeEscape` ports `do_like_escape`:
    - `''` doubles each backslash.
    - `\` keeps the pattern.
    - Any other single character becomes `\`, and backslashes double
      unless they were escaped.
    - More than one character is `invalid escape string`, with PG's
      hint.
  - `likeEscapeExpr` decides what the pattern becomes:
    - the default `\`: unchanged
    - two literals: folded at parse time
    - anything else: `ExFunc{like_escape}`
- **Parser.** `likeTail` now parses the escape as an expression
  (`exprOther`). Before, it refused any escape but the default.
- **Builtins and catalog.**
  - `like_escape` is a builtin.
  - `TestGenerateBuiltins` regenerated `builtins_gen.go` against the
    PG17 container. The diff was one row.
- **Column errors inside calls.** `typer.funcExpr` now wraps
  `funcExprTyped`. When the call fails as "function … does not exist",
  `tscope.unresolvedIn` returns the first argument column's own
  resolution error instead (ambiguous, or missing). An ambiguity wins
  at the innermost scope, as in `resolveOuter`. Calls that already
  type are not touched.
- **Error codes.** pgwire maps both LIKE errors to 22025.
- **Tests and corpus.**
  - New `TestN136LikeEscape`.
  - `like_array_test.go`'s old assertion that the default escape was
    the only one accepted is updated.
  - New `9r_expr_funcs.sql` lines: ESCAPE cases, three coded errors,
    and split_part's 42702.
- **Docs.** The `docs/features.md` text is updated, and the gotchas
  bullet on ESCAPE is removed.
- **gofmt pitfall.** gofmt's doc-comment rewrite turned a `''` into
  `”`, so that comment was reworded.

### N-124: left Open with a question (`ce85fc5`)

The item's premise does not hold.

- It assumed a bare `timestamp` column already describes as 1114.
- Over the wire, a `ts timestamp` column is described as 1184 and
  renders `+00`. difftest compares OID classes, so it would flag one.
- `bytdb.Column` has no without-time-zone flag, and the parser folds
  `WITHOUT TIME ZONE` away.

So the fix means a new persisted column type, a visible change for
current users. The question is in the item:

- Add the kind: a flag like `IntBytes`, 1114 on the wire, casts, AT
  TIME ZONE semantics, and the kind carried through expressions.
- Or move N-124 to Non-goals.

The recommendation is the flag.

### N-126 (`aad6e3d`)

- **New file `sql/encode.go`.** It ports `encode.c`:
  - `base64Encode` keeps PG's newline placement: one after each 76
    characters written inside the byte loop. A last line that only
    reaches 76 through `=` padding gets no newline.
  - `base64Decode` follows `pg_base64_decode` exactly:
    - Whitespace is skipped anywhere.
    - `=` is only valid in the third or fourth position of a group.
    - After padding, later groups yield the padded byte count, so
      `'aGVsbA==aGVs'` decodes to `\x68656c6c68`.
  - `hexDecode` skips whitespace only between pairs.
  - `escapeDecode` ports `esc_dec`.
  - Format names match case-insensitively. The helper is
    `binaryFormat`, because `encodingName` was already taken in
    `catfuncs.go`.
- **`to_hex`.** Two-variant typing in `funcExprTyped`:
  - `int4Shaped` picks the 32-bit form for an untyped literal in int32
    range, an `int`/`smallint` cast, or an integer/smallint column.
  - Anything else is 64-bit, since bytdb has no int4 expression type.
  - The internal name is `to_hex~int4`.
- **Error codes.** 22023 for the encoding, hex and base64 errors.
  Escape input errors use the existing 22P02.
- **Catalog.** pg_proc regenerated with 4 new rows.
- **Docs.** `docs/features.md` lists the functions. A gotchas row
  covers `to_hex`'s width for arithmetic.
- **Tests.**
  - `TestN126Functions`.
  - `TestN126EncodeRoundTrips`: 200 random lengths × 5 format
    spellings, with base64 checked against `encoding/base64` plus the
    wrap rule.
  - A corpus block with 5 coded errors.

### N-132 (`3f57e5a`)

- **Scalar subscripts.** `jsonbStep` (the walk) and `jsonbGet` (the
  decode path) now return a scalar for integer index 0 or -1. The path
  operators `#>`/`#>>` are unchanged, as in PG.
- **Functions.** `jsonb_array_element` and `jsonb_array_element_text`
  are added. pg_proc is regenerated with 2 new rows.
- **Tests.** `TestN132ScalarElement` runs with `jsonbWalk` both on and
  off.
- **Corpus.** The `@todo N-132` line is removed, so that statement is
  now checked, and a second line was added.

## Verification

- For each item, `go vet`, staticcheck, the sql and pgwire suites, and
  the PG17 difftest corpus all pass.
- `cmp.sh` comparisons against PG17 found no value differences. Two
  documented divergences remain:
  - `to_hex(i + 0)` is 64-bit here.
  - `to_hex(smallint)` is accepted here, where PG calls it ambiguous.
- For N-124, the scratch `bytdbd` on :55499 was started by me and
  stopped by its pid.

## Next

Closed: N-136, N-126, N-132. Declined: None. Raised: None. Deferred:
None. Promoted: None. Moved: None. Updated: N-124 (needs the user: a
second timestamp type or Non-goals). Full list: `ai_docs/todo/next-list.md`.

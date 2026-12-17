# Session: /work-next-list, batch 6 (final): N-139, N-137, N-150

- **Session ID:** `69bfbdb9-54a6-41b1-9708-6d92e1a0f60f`
- **Date:** 2026-12-16
- **Base:** `66edda3`
- **Commits:**
  - `d63e753` (N-139)
  - `ca8e771` (N-137)
  - `24e3288` (N-150)
  - then this doc

The run ended here at the user's request (usage limit).

## Summary

- **N-139:** text[] now orders element by element, as `array_cmp` does.
  - `sql/array_order.go` adds `textArrayKey`, an order-preserving key.
  - The typer wraps the operands of text[] `< <= > >=` in it, and a
    WHERE leaf becomes a `Cond`.
  - Sort keys carry an `arr` flag in every sort path, and `orderedScan`
    refuses a text[] key.
  - min/max and `greatest`/`least` follow the same order.
  - EXPLAIN shows the operand, not the internal function.
- **N-137:** `U&'…'` strings and `U&"…"` identifiers, with `UESCAPE`, in
  `sql/lex_unicode.go`. This ports `str_udeescape`, and every error is
  42601 with Postgres's hint.
- **N-150:** `SELECT FROM t` and `SELECT;` now parse as zero-column
  queries.
  - Lookahead keeps keyword-named columns working.
  - The item said the wire layer was ready, but it wasn't: it sent a
    bare CommandComplete. It now sends a zero-field RowDescription and
    empty DataRows, with `Stmt.ReturnsRows` telling a query from a
    command.

## Verification

- Each item passed `go vet`, staticcheck, the sql and pgwire suites, and
  the PG17 difftest.
- Probes against PG17 matched.
- psql over the wire was checked on scratch servers, each stopped by its
  pid.

## Next

Closed: N-139, N-137, N-150. Declined: None. Raised: None. Deferred:
None. Promoted: None. Moved: None. Updated: None. Full list:
`ai_docs/todo/next-list.md`.
